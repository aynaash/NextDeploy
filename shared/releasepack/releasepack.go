// Package releasepack copies a build into a release directory and packs it
// into the tarball the CLI build flow ships.
package releasepack

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

const (
	maxInFlight        = 64
	largeFileThreshold = 4 * 1024 * 1024 // 4MB.
	// maxPending caps how many files may be read-ahead (and thus buffered in
	// the reorder buffer) ahead of the tar writer. It bounds CreateTarball's
	// peak memory to ~maxPending × largeFileThreshold instead of scaling with
	// the whole bundle. Must be ≥ maxWorkers to keep every worker busy.
	maxPending = 64

	// maxWorkers caps the number of file-reading goroutines.
	maxWorkers = 8
	// dirPerm is the mode used for directories created while copying.
	dirPerm = 0o750
	// copyBufferSize is the buffer used when streaming large files into the tar.
	copyBufferSize = 32 * 1024
	// tarBufferSize is the bufio buffer in front of the temp tarball file.
	tarBufferSize = 512 * 1024
	// bytesPerMB converts byte counts to megabytes for log lines.
	bytesPerMB = 1024 * 1024
	// percent scales a ratio to a percentage.
	percent = 100
	// progressInterval is the minimum gap between progress log lines.
	progressInterval = 2 * time.Second

	gitDir         = ".git"
	nextdeployDir  = ".nextdeploy"
	nodeModulesDir = "node_modules"

	targetVPS        = "vps"
	targetServerless = "serverless"

	// crossDeviceMsg is the Linux strerror text for EXDEV, kept as a fallback
	// match for errors that lost their errno.
	crossDeviceMsg = "invalid cross-device link"
)

// errNotRegularFile reports that CopyFile was asked to copy something that is
// not a regular file (a directory, socket, device, ...).
var errNotRegularFile = errors.New("not a regular file")

type logger interface {
	Info(msg string, args ...any)
	Warn(msg string, args ...any)
	Error(msg string, args ...any)
}

type fileJob struct {
	index   int
	path    string
	relPath string
	size    int64
}

type fileResult struct {
	job  fileJob
	info os.FileInfo
	data []byte
	err  error
}

// entryWriter writes one archive entry; runPipeline calls it in job order.
type entryWriter func(res *fileResult) error

// numWorkers is the number of concurrent file readers: one per CPU, capped.
func numWorkers() int {
	return min(runtime.NumCPU(), maxWorkers)
}

// isWebAllowedExt reports whether a file extension (lower-case, with dot) is
// on the allow-list used for default (non-standalone) output mode.
func isWebAllowedExt(ext string) bool {
	switch ext {
	case ".js", ".jsx", ".ts", ".tsx", ".mjs", ".cjs",
		".css", ".scss", ".sass", ".less",
		".html", ".htm", ".xml", ".json", ".yaml", ".yml", ".toml",
		".png", ".jpg", ".jpeg", ".gif", ".webp", ".avif",
		".svg", ".ico", ".bmp", ".tiff",
		".woff", ".woff2", ".ttf", ".otf", ".eot",
		".mp4", ".webm", ".ogg", ".ogv", ".mov",
		".mp3", ".wav", ".aac", ".opus",
		".pdf", ".txt", ".md", ".mdx",
		".csv", ".geojson",
		".webmanifest", ".map", ".wasm",
		"":
		return true
	default:
		return false
	}
}

func isTempTarball(name string) bool {
	return strings.HasSuffix(name, ".tar.gz") || strings.HasSuffix(name, ".tar")
}

func shouldExcludeDir(name string) bool {
	switch name {
	case nodeModulesDir, gitDir, nextdeployDir, "cypress", "__tests__", "coverage", ".turbo", ".vercel":
		return true
	default:
		return false
	}
}

func shouldExcludeFile(name, relPath string) (skip bool, reason string) {
	if isTempTarball(name) {
		return true, "tarball"
	}

	if strings.Contains(relPath, ".env.") {
		return true, ".env file"
	}

	// The extension allow-list is for the project's own files. A package in
	// node_modules needs every file it was installed with: sharp's .node
	// addon, libvips .so files, wasm, data files with any extension.
	if inNodeModules(relPath) {
		return false, ""
	}

	ext := strings.ToLower(filepath.Ext(name))
	if !isWebAllowedExt(ext) {
		return true, "ext '" + ext + "' not in whitelist"
	}

	return false, ""
}

// inNodeModules reports whether relPath has a node_modules directory segment.
func inNodeModules(relPath string) bool {
	return slices.Contains(strings.Split(filepath.ToSlash(relPath), "/"), nodeModulesDir)
}

// joinClose closes closer and joins any Close error onto err. For files that
// were written, Close can be the first place a failed write surfaces, so the
// error must reach the caller instead of being dropped. Use it in a defer
// with a named result: defer func() { err = joinClose(err, f, name) }().
func joinClose(err error, closer io.Closer, name string) error {
	closeErr := closer.Close()
	if closeErr != nil {
		return errors.Join(err, fmt.Errorf("close %s: %w", name, closeErr))
	}

	return err
}

// writeFileFrom creates (or truncates) dst and copies src into it. srcName is
// only used in error messages.
func writeFileFrom(dst string, src io.Reader, srcName string) (err error) {
	// #nosec G304
	destination, err := os.Create(dst)
	if err != nil {
		return fmt.Errorf("create %s: %w", dst, err)
	}
	defer func() { err = joinClose(err, destination, dst) }()

	_, err = io.Copy(destination, src)
	if err != nil {
		return fmt.Errorf("copy %s → %s: %w", srcName, dst, err)
	}

	return nil
}

// CopyFile copies the regular file src to dst, creating dst's parent
// directories. A missing src is not an error: it copies nothing.
func CopyFile(src, dst string) (err error) {
	info, err := os.Stat(src)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}

		return fmt.Errorf("stat %s: %w", src, err)
	}

	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is %w", src, errNotRegularFile)
	}
	// #nosec G304
	source, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open %s: %w", src, err)
	}
	defer func() { err = joinClose(err, source, src) }()

	dstDir := filepath.Dir(dst)

	err = os.MkdirAll(dstDir, dirPerm)
	if err != nil {
		return fmt.Errorf("mkdir %s: %w", dstDir, err)
	}

	return writeFileFrom(dst, source, src)
}

// CopyDir recursively copies the tree at src into dst. A missing src is not
// an error: it copies nothing.
func CopyDir(src, dst string) error {
	_, statErr := os.Stat(src)
	if os.IsNotExist(statErr) {
		return nil
	}

	err := filepath.WalkDir(src, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}

		relPath, err := filepath.Rel(src, path)
		if err != nil {
			return fmt.Errorf("rel path for %s: %w", path, err)
		}

		dstPath := filepath.Join(dst, relPath)
		if entry.IsDir() {
			mkErr := os.MkdirAll(dstPath, dirPerm)
			if mkErr != nil {
				return fmt.Errorf("mkdir %s: %w", dstPath, mkErr)
			}

			return nil
		}

		return CopyFile(path, dstPath)
	})
	if err != nil {
		return fmt.Errorf("copy dir %s → %s: %w", src, dst, err)
	}

	return nil
}

// symlinkTarget returns the link target when res is a symlink, else "".
func symlinkTarget(res *fileResult) (string, error) {
	if res.info.Mode()&os.ModeSymlink == 0 {
		return "", nil
	}

	target, err := os.Readlink(res.job.path)
	if err != nil {
		return "", fmt.Errorf("readlink %s: %w", res.job.path, err)
	}

	return target, nil
}

func writeTarEntry(tarWriter *tar.Writer, res *fileResult, log logger) error {
	if res.info == nil {
		log.Info("[tarball]   skip (vanished): %s", res.job.relPath)

		return nil
	}

	linkTarget, err := symlinkTarget(res)
	if err != nil {
		return err
	}

	header, err := tar.FileInfoHeader(res.info, linkTarget)
	if err != nil {
		return fmt.Errorf("file info header %s: %w", res.job.relPath, err)
	}

	header.Name = res.job.relPath

	err = tarWriter.WriteHeader(header)
	if err != nil {
		return fmt.Errorf("write header %s: %w", res.job.relPath, err)
	}

	if !res.info.Mode().IsRegular() {
		return nil
	}

	if res.data != nil {
		_, err = tarWriter.Write(res.data)
		if err != nil {
			return fmt.Errorf("write buffered %s: %w", res.job.relPath, err)
		}

		log.Info("[tarball]   file → %s (%d bytes, buffered)", header.Name, len(res.data))

		return nil
	}

	return streamFile(tarWriter, res.job.path, header.Name, log)
}

// streamFile copies a (large) file from disk into the archive without
// buffering it whole in memory.
func streamFile(out io.Writer, path, name string, log logger) (err error) {
	file, err := os.Open(filepath.Clean(path))
	if err != nil {
		return fmt.Errorf("open large file %s: %w", path, err)
	}
	defer func() { err = joinClose(err, file, path) }()

	written, err := io.CopyBuffer(out, file, make([]byte, copyBufferSize))
	if err != nil {
		return fmt.Errorf("stream %s: %w", path, err)
	}

	log.Info("[tarball]   file → %s (%.1f MB, streamed)", name, float64(written)/bytesPerMB)

	return nil
}

// fileCopyAndRemove moves src to dst by copying and deleting, for renames that
// cross filesystems. A failure to delete src is logged, not returned: dst is
// already complete at that point.
func fileCopyAndRemove(src, dst string, log logger) (err error) {
	// #nosec G304, G703
	source, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open %s: %w", src, err)
	}
	defer func() { err = joinClose(err, source, src) }()

	err = writeFileFrom(dst, source, src)
	if err != nil {
		return err
	}
	// #nosec G703
	removeErr := os.Remove(src)
	if removeErr != nil {
		log.Warn("[tarball] remove %s after copy: %v", src, removeErr)
	}

	return nil
}

// readWhole reads exactly size bytes from path.
func readWhole(path string, size int64) (data []byte, err error) {
	file, err := os.Open(filepath.Clean(path))
	if err != nil {
		return nil, fmt.Errorf("open: %w", err)
	}
	defer func() { err = joinClose(err, file, path) }()

	data = make([]byte, size)

	_, err = io.ReadFull(file, data)
	if err != nil {
		return nil, fmt.Errorf("read: %w", err)
	}

	return data, nil
}

func readFile(job fileJob, workerID int, log logger) fileResult {
	info, err := os.Lstat(job.path)
	if err != nil {
		if os.IsNotExist(err) {
			log.Info("[tarball] worker-%d file vanished: %s", workerID, job.relPath)

			return fileResult{job: job, info: nil, data: nil, err: nil}
		}

		return fileResult{job: job, info: nil, data: nil, err: fmt.Errorf("lstat: %w", err)}
	}

	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fileResult{job: job, info: info, data: nil, err: nil}
	}

	if job.size > largeFileThreshold {
		log.Info("[tarball] worker-%d deferred (large): %s (%.1f MB)",
			workerID, job.relPath, float64(job.size)/bytesPerMB)

		return fileResult{job: job, info: info, data: nil, err: nil}
	}

	data, err := readWhole(job.path, info.Size())
	if err != nil {
		return fileResult{job: job, info: nil, data: nil, err: err}
	}

	log.Info("[tarball] worker-%d read: %s (%d bytes)", workerID, job.relPath, len(data))

	return fileResult{job: job, info: info, data: data, err: nil}
}

// tarWalker collects the directory headers and file jobs for an archive.
type tarWalker struct {
	sourceDir  string
	targetType string
	payload    *nextcore.NextCorePayload
	log        logger
	jobs       []fileJob
	dirHeaders []tar.Header
}

func newTarWalker(sourceDir, targetType string, payload *nextcore.NextCorePayload, log logger) *tarWalker {
	return &tarWalker{
		sourceDir:  sourceDir,
		targetType: targetType,
		payload:    payload,
		log:        log,
		jobs:       nil,
		dirHeaders: nil,
	}
}

func (w *tarWalker) visit(path string, entry fs.DirEntry, walkErr error) error {
	if walkErr != nil {
		if os.IsPermission(walkErr) {
			w.log.Info("[tarball] Skip (permission denied): %s", path)

			return nil
		}

		return walkErr
	}

	if isTempTarball(filepath.Base(path)) {
		if entry.IsDir() {
			return filepath.SkipDir
		}

		return nil
	}

	relPath, err := filepath.Rel(w.sourceDir, path)
	if err != nil {
		return fmt.Errorf("rel path for %s: %w", path, err)
	}

	if relPath == "." {
		return nil
	}

	if entry.IsDir() {
		return w.visitDir(entry, relPath)
	}

	w.visitFile(path, entry, relPath)

	return nil
}

func (w *tarWalker) visitDir(entry fs.DirEntry, relPath string) error {
	if w.skipDir(entry.Name(), relPath) {
		return filepath.SkipDir
	}

	info, err := entry.Info()
	if err != nil {
		w.log.Info("[tarball] Skip dir (stat failed): %s: %v", relPath, err)

		return nil
	}

	hdr, err := tar.FileInfoHeader(info, "")
	if err != nil {
		w.log.Info("[tarball] Skip dir (header failed): %s: %v", relPath, err)

		return nil
	}

	hdr.Name = filepath.ToSlash(relPath) + "/"
	w.dirHeaders = append(w.dirHeaders, *hdr)

	return nil
}

// skipDir decides whether a directory is left out of the archive, logging why.
func (w *tarWalker) skipDir(name, relPath string) bool {
	switch {
	case name == gitDir || name == nextdeployDir:
		w.log.Info("[tarball] Skip dir (excluded): %s", relPath)

		return true
	case w.isBuildOutputDir(name):
		w.log.Info("[tarball] Skip build/export dir: %s", relPath)

		return true
	case name == nodeModulesDir:
		return !w.includeNodeModules(relPath)
	case shouldExcludeDir(name):
		w.log.Info("[tarball] Skip dir (excluded): %s", relPath)

		return true
	default:
		return false
	}
}

// isBuildOutputDir reports whether name is the Next dist/export dir while
// archiving the project root.
func (w *tarWalker) isBuildOutputDir(name string) bool {
	if name != w.payload.DistDir && name != w.payload.ExportDir {
		return false
	}

	return w.sourceDir == "." || w.sourceDir == "./"
}

// includeNodeModules reports whether node_modules ships for this target and
// output mode, logging the decision.
func (w *tarWalker) includeNodeModules(relPath string) bool {
	mode := w.payload.OutputMode

	switch {
	case w.targetType == targetVPS && (mode == nextcore.OutputModeStandalone || mode == nextcore.OutputModeDefault):
		w.log.Info("[tarball] VPS: Including node_modules (mode=%s): %s", mode, relPath)

		return true
	case w.targetType == targetServerless && mode == nextcore.OutputModeStandalone:
		w.log.Info("[tarball] Serverless: Including standalone node_modules: %s", relPath)

		return true
	default:
		w.log.Info("[tarball] Skip dir (excluded): %s", relPath)

		return false
	}
}

func (w *tarWalker) visitFile(path string, entry fs.DirEntry, relPath string) {
	if w.payload.OutputMode == nextcore.OutputModeDefault {
		skip, reason := shouldExcludeFile(entry.Name(), relPath)
		if skip {
			w.log.Info("[tarball] Skip file (%s): %s", reason, relPath)

			return
		}
	}

	info, err := entry.Info()
	if err != nil {
		w.log.Info("[tarball] Skip file (stat failed): %s: %v", relPath, err)

		return
	}

	w.jobs = append(w.jobs, fileJob{
		index:   len(w.jobs),
		path:    path,
		relPath: filepath.ToSlash(relPath),
		size:    info.Size(),
	})
}

func writeDirHeaders(tarWriter *tar.Writer, headers []tar.Header, log logger) error {
	for i := range headers {
		hdr := &headers[i]

		err := tarWriter.WriteHeader(hdr)
		if err != nil {
			return fmt.Errorf("write dir header %s: %w", hdr.Name, err)
		}

		log.Info("[tarball]   dir → %s", hdr.Name)
	}

	return nil
}

// readWorker reads jobs until in is closed or done is closed.
func readWorker(workerID int, in <-chan fileJob, out chan<- fileResult, done <-chan struct{}, log logger) {
	for {
		select {
		case <-done:
			return
		case job, ok := <-in:
			if !ok {
				return
			}

			res := readFile(job, workerID, log)

			select {
			case out <- res:
			case <-done:
				return
			}
		}
	}
}

// dispatchJobs feeds jobs to the workers, taking a pending slot per job so it
// never runs more than maxPending files ahead of the writer.
func dispatchJobs(jobs []fileJob, out chan<- fileJob, pending chan<- struct{}, done <-chan struct{}) {
	defer close(out)

	for _, job := range jobs {
		select {
		case pending <- struct{}{}:
		case <-done:
			return
		}

		select {
		case out <- job:
		case <-done:
			return
		}
	}
}

// logProgress logs at most once per progressInterval and returns the time of
// the last progress line.
func logProgress(written, total int, last time.Time, log logger) time.Time {
	if time.Since(last) <= progressInterval {
		return last
	}

	pct := float64(written) / float64(total) * percent
	log.Info("[tarball] Progress: %d/%d files (%.1f%%)", written, total, pct)

	return time.Now()
}

// drainResults reorders worker results back into job order and writes them.
// It returns the number of entries written.
func drainResults(
	total int, results <-chan fileResult, pending <-chan struct{}, write entryWriter, log logger,
) (int, error) {
	reorder := make(map[int]fileResult, maxPending)
	next := 0
	lastProgressLog := time.Now()

	for {
		res, ok := <-results
		if !ok {
			return next, nil
		}

		if res.err != nil {
			return next, fmt.Errorf("worker error for %s: %w", res.job.relPath, res.err)
		}

		reorder[res.job.index] = res

		for {
			ready, found := reorder[next]
			if !found {
				break
			}

			delete(reorder, next)

			err := write(&ready)
			if err != nil {
				return next, err
			}
			// Release the look-ahead slot now this entry is on disk, letting
			// the dispatcher submit one more file.
			<-pending

			next++
			lastProgressLog = logProgress(next, total, lastProgressLog, log)
		}
	}
}

// runPipeline reads jobs concurrently and hands them to write strictly in job
// order. It returns the number of entries written.
//
// Look-ahead is bounded so the reorder buffer can't accumulate the whole
// bundle in RAM. Workers read each file < largeFileThreshold fully into
// memory; the writer consumes them strictly in archive order, so any file
// whose turn hasn't come yet stays buffered. Without a cap, a single slow
// early-indexed file lets every later (already-read) file pile up — for a
// Next standalone with node_modules that's 100s of MB to GBs.
//
// `pending` gates the dispatcher: it may run at most maxPending files ahead of
// the write cursor (acquired before dispatch, released after the entry is
// written). This caps simultaneously-buffered content to maxPending ×
// largeFileThreshold regardless of bundle size, while still keeping every
// worker fed. The head-of-line file is always among the dispatched set, so the
// writer can always make progress — no deadlock.
//
// On error, closing `done` unblocks the dispatcher and workers so no
// goroutine is leaked.
func runPipeline(jobs []fileJob, write entryWriter, log logger) (int, error) {
	fileChan := make(chan fileJob, maxInFlight)
	resultChan := make(chan fileResult, maxInFlight)
	pending := make(chan struct{}, maxPending)
	done := make(chan struct{})

	defer close(done)

	var workers sync.WaitGroup
	for workerID := range numWorkers() {
		workers.Go(func() { readWorker(workerID, fileChan, resultChan, done, log) })
	}

	go func() {
		workers.Wait()
		close(resultChan)
	}()

	go dispatchJobs(jobs, fileChan, pending, done)

	return drainResults(len(jobs), resultChan, pending, write, log)
}

// finishArchive closes the tar and gzip streams and flushes the buffer, in
// that order.
func finishArchive(tarWriter *tar.Writer, gzw *gzip.Writer, bufWriter *bufio.Writer) error {
	err := tarWriter.Close()
	if err != nil {
		return fmt.Errorf("close tar: %w", err)
	}

	err = gzw.Close()
	if err != nil {
		return fmt.Errorf("close gzip: %w", err)
	}

	err = bufWriter.Flush()
	if err != nil {
		return fmt.Errorf("flush buffer: %w", err)
	}

	return nil
}

// writeArchive walks sourceDir and writes a gzipped tar of it to out. It
// returns the number of file entries written.
func writeArchive(
	out io.Writer, sourceDir, targetType string, payload *nextcore.NextCorePayload, log logger,
) (int, error) {
	bufWriter := bufio.NewWriterSize(out, tarBufferSize)

	gzw, err := gzip.NewWriterLevel(bufWriter, gzip.BestSpeed)
	if err != nil {
		return 0, fmt.Errorf("create gzip writer: %w", err)
	}

	tarWriter := tar.NewWriter(gzw)

	log.Info("[tarball] Phase 1: Walking %s...", sourceDir)

	walkStart := time.Now()
	walker := newTarWalker(sourceDir, targetType, payload, log)

	err = filepath.WalkDir(sourceDir, walker.visit)
	if err != nil {
		return 0, fmt.Errorf("walk failed: %w", err)
	}

	log.Info("[tarball] Walk done in %s — %d dirs, %d files to archive",
		time.Since(walkStart).Round(time.Millisecond), len(walker.dirHeaders), len(walker.jobs))
	log.Info("[tarball] Phase 2: Writing %d directory entries...", len(walker.dirHeaders))

	err = writeDirHeaders(tarWriter, walker.dirHeaders, log)
	if err != nil {
		return 0, err
	}

	log.Info("[tarball] Phase 3: Reading %d files (%d workers)...", len(walker.jobs), numWorkers())

	pipelineStart := time.Now()

	written, err := runPipeline(walker.jobs, func(res *fileResult) error {
		return writeTarEntry(tarWriter, res, log)
	}, log)
	if err != nil {
		return 0, err
	}

	log.Info("[tarball] Pipeline done in %s — %d files written",
		time.Since(pipelineStart).Round(time.Millisecond), written)

	return written, finishArchive(tarWriter, gzw, bufWriter)
}

// isCrossDevice reports whether a rename failed because source and target are
// on different filesystems.
func isCrossDevice(err error) bool {
	return errors.Is(err, syscall.EXDEV) || strings.Contains(err.Error(), crossDeviceMsg)
}

// moveIntoPlace renames tempName to targetTar, falling back to copy+remove
// when they are on different filesystems.
func moveIntoPlace(tempName, targetTar string, log logger) error {
	log.Info("[tarball] Renaming %s → %s", tempName, targetTar)
	// #nosec G703
	err := os.Rename(tempName, targetTar)
	if err == nil {
		return nil
	}

	if !isCrossDevice(err) {
		return fmt.Errorf("rename: %w", err)
	}

	log.Info("[tarball] Cross-device rename detected, falling back to copy...")

	err = fileCopyAndRemove(tempName, targetTar, log)
	if err != nil {
		return fmt.Errorf("cross-device copy: %w", err)
	}

	return nil
}

// closeTemp closes the temp tarball. Close may report os.ErrClosed when
// CreateTarball already closed the file on the success path; that is fine.
func closeTemp(file *os.File, log logger) {
	closeErr := file.Close()
	if closeErr != nil && !errors.Is(closeErr, os.ErrClosed) {
		log.Warn("[tarball] close temp file %s: %v", file.Name(), closeErr)
	}
}

// removeTemp deletes the temp tarball after a failed run.
func removeTemp(name string, log logger) {
	log.Info("[tarball] Removing temp file after error: %s", name)

	removeErr := os.Remove(name)
	if removeErr != nil && !errors.Is(removeErr, fs.ErrNotExist) {
		log.Warn("[tarball] remove temp file %s: %v", name, removeErr)
	}
}

func logArchiveSize(targetTar string, files int, log logger) {
	info, err := os.Stat(targetTar)
	if err != nil {
		return
	}

	log.Info("[tarball] Done — %d files, %.2f MB", files, float64(info.Size())/bytesPerMB)
}

// CreateTarball writes a gzipped tar of sourceDir to targetTar. It writes to
// a temp file in the target's directory first and renames it into place, so
// a failed run never leaves a partial tarball at targetTar.
func CreateTarball(sourceDir, targetTar, targetType string, payload *nextcore.NextCorePayload, log logger) error {
	log.Info("[tarball] Starting — source=%s target=%s mode=%s workers=%d",
		sourceDir, targetTar, payload.OutputMode, numWorkers())

	tarfile, err := os.CreateTemp(filepath.Dir(targetTar), "next-deploy-*.tar.gz")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}

	tempName := tarfile.Name()
	log.Info("[tarball] Temp file: %s", tempName)

	success := false

	defer func() {
		closeTemp(tarfile, log)

		if !success {
			removeTemp(tempName, log)
		}
	}()

	written, err := writeArchive(tarfile, sourceDir, targetType, payload, log)
	if err != nil {
		return err
	}

	err = tarfile.Close()
	if err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}

	err = moveIntoPlace(tempName, targetTar, log)
	if err != nil {
		return err
	}

	success = true

	logArchiveSize(targetTar, written, log)

	return nil
}
