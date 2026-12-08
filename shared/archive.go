package shared

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/aynaash/nextdeploy/v2/shared/sensitive"
)

const (
	// archiveDirPerm is the mode for directories created while extracting.
	archiveDirPerm fs.FileMode = 0o750
	// archiveDefaultFilePerm is used when a tar entry carries no permission bits.
	archiveDefaultFilePerm fs.FileMode = 0o600
)

var (
	errUnsafeEntryPath = errors.New("unsafe archive entry path")
	errEntryEscapes    = errors.New("archive entry escapes destination")
	errLinkEscapes     = errors.New("escapes destination")
	errNotDirectory    = errors.New("is not a directory")
	errThroughSymlink  = errors.New("archive entry path goes through a symlink")
)

// joinClose closes closer and folds a close failure into err. Use it in a
// defer for writers, where a failed Close can mean data never reached the
// disk:
//
//	defer func() { err = joinClose(err, file, path) }()
func joinClose(err error, closer io.Closer, what string) error {
	cerr := closer.Close()
	if cerr == nil {
		return err
	}

	return errors.Join(err, fmt.Errorf("close %s: %w", what, cerr))
}

// logClose closes a read-only resource and logs a failure. A failed Close on
// something we only read from cannot lose data, so it is not worth failing
// the whole operation over.
func logClose(closer io.Closer, what string) {
	cerr := closer.Close()
	if cerr != nil {
		SharedLogger.Warn("close %s: %v", what, cerr)
	}
}

// withinDir reports whether the cleaned path candidate is dest itself or lies
// beneath it. Used to reject archive entries (and symlink/hardlink targets)
// that would escape the extraction directory ("zip slip").
func withinDir(dest, candidate string) bool {
	dest = filepath.Clean(dest)

	candidate = filepath.Clean(candidate)
	if candidate == dest {
		return true
	}

	return strings.HasPrefix(candidate, dest+string(os.PathSeparator))
}

// joinWithin joins name onto root and reports whether the cleaned result is
// still inside root. Callers must reject the path when ok is false.
func joinWithin(root, name string) (string, bool) {
	joined := filepath.Join(root, name)

	return joined, withinDir(root, joined)
}

// ensureNoSymlinkBelow fails if any existing component of path below root is
// a symlink. The lexical checks (joinWithin, withinDir) assume the path on
// disk means what it says; a symlink an earlier entry created breaks that.
// For example "a -> ." then "a/q/evil -> ../.." looks inside root on paper,
// yet lands one level above it. Archives NextDeploy builds never put entries
// under a symlink (directory walkers don't descend into links).
func ensureNoSymlinkBelow(root, path string) error {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return fmt.Errorf("relate %s to %s: %w", path, root, err)
	}

	if rel == "." {
		return nil
	}

	// Never inspect anything above root: what is there is not the archive's.
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("%w: %s", errEntryEscapes, path)
	}

	current := root

	for part := range strings.SplitSeq(rel, string(filepath.Separator)) {
		current = filepath.Join(current, part)

		info, statErr := os.Lstat(current)
		if errors.Is(statErr, fs.ErrNotExist) {
			return nil
		}

		if statErr != nil {
			return fmt.Errorf("inspect %s: %w", current, statErr)
		}

		if info.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("%w: %s", errThroughSymlink, current)
		}
	}

	return nil
}

// isMacMetadata reports whether name is a macOS AppleDouble metadata file or a
// desktop services file. These binary metadata forks break esbuild when scanned
// in server/chunks, so extraction skips them.
func isMacMetadata(name string) bool {
	base := filepath.Base(name)

	return strings.HasPrefix(base, "._") || base == ".DS_Store"
}

// ExtractTarGz extracts a gzipped tarball into dest using a pure-Go reader.
// Unlike a `tar -xzf` shell-out, every entry is validated so a malicious
// archive cannot write outside dest via "../" components, absolute paths, or
// symlink/hardlink targets that point outside the extraction root.
func ExtractTarGz(src, dest string) error {
	destAbs, err := filepath.Abs(dest)
	if err != nil {
		return fmt.Errorf("resolve dest %s: %w", dest, err)
	}

	err = os.MkdirAll(destAbs, archiveDirPerm)
	if err != nil {
		return fmt.Errorf("mkdir %s: %w", destAbs, err)
	}

	// Resolve dest once so every later check compares real paths: a dest
	// reached through a symlink (macOS /tmp, a "current" link) is judged by
	// the directory the entries really land in.
	destAbs, err = filepath.EvalSymlinks(destAbs)
	if err != nil {
		return fmt.Errorf("resolve dest %s: %w", dest, err)
	}

	// #nosec G304 — src is validated by the caller (must be within uploadsDir).
	file, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open archive %s: %w", src, err)
	}
	defer logClose(file, src)

	gzReader, err := gzip.NewReader(file)
	if err != nil {
		return fmt.Errorf("gzip reader: %w", err)
	}
	defer logClose(gzReader, "gzip reader for "+src)

	return extractTarEntries(tar.NewReader(gzReader), destAbs)
}

// extractTarEntries walks every entry of reader and materializes it under
// destAbs, stopping at the first error.
func extractTarEntries(reader *tar.Reader, destAbs string) error {
	for {
		hdr, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}

		if err != nil {
			return fmt.Errorf("read tar entry: %w", err)
		}

		err = extractTarEntry(reader, hdr, destAbs)
		if err != nil {
			return err
		}
	}
}

// tarEntryTarget validates hdr's name and returns where it extracts to under
// destAbs. skip is true for entries extraction ignores (macOS metadata).
func tarEntryTarget(hdr *tar.Header, destAbs string) (target string, skip bool, err error) {
	// Reject absolute paths. Do NOT do a naive strings.Contains(name, "..")
	// here: Next.js catch-all route directories like "[...slug]" legitimately
	// contain "..", and a substring check false-rejects them. Real traversal
	// is caught by joinWithin below, which joins+cleans the path (resolving any
	// genuine ".." segments) and verifies the result stays inside destAbs.
	if filepath.IsAbs(hdr.Name) {
		return "", false, fmt.Errorf("%w: %q", errUnsafeEntryPath, hdr.Name)
	}

	if isMacMetadata(hdr.Name) {
		return "", true, nil
	}

	target, ok := joinWithin(destAbs, hdr.Name)
	if !ok {
		return "", false, fmt.Errorf("%w: %q", errEntryEscapes, hdr.Name)
	}

	// The root entry ("./", which GNU tar writes first) is dest itself. dest
	// was resolved by ExtractTarGz; its parent is outside the archive's say
	// and may legitimately be a symlink.
	if target == destAbs {
		return target, false, nil
	}

	err = ensureNoSymlinkBelow(destAbs, filepath.Dir(target))
	if err != nil {
		return "", false, fmt.Errorf("entry %q: %w", hdr.Name, err)
	}

	return target, false, nil
}

// extractTarEntry writes one validated entry under destAbs.
// body is the reader positioned at the entry's content.
func extractTarEntry(body io.Reader, hdr *tar.Header, destAbs string) error {
	target, skip, err := tarEntryTarget(hdr, destAbs)
	if err != nil || skip {
		return err
	}

	switch hdr.Typeflag {
	case tar.TypeDir:
		err = os.MkdirAll(target, archiveDirPerm)
		if err != nil {
			return fmt.Errorf("mkdir %s: %w", target, err)
		}

		return nil
	case tar.TypeReg:
		return writeTarFile(body, hdr, target)
	case tar.TypeSymlink:
		return writeTarSymlink(hdr, destAbs, target)
	case tar.TypeLink:
		return writeTarHardlink(hdr, destAbs, target)
	default:
		// Skip char/block devices, FIFOs, etc. — not needed for app artifacts.
		return nil
	}
}

// tarFileMode returns the permission bits to create a regular file with,
// falling back to owner read/write when the archive recorded none.
func tarFileMode(hdr *tar.Header) fs.FileMode {
	mode := hdr.FileInfo().Mode().Perm()
	if mode == 0 {
		return archiveDefaultFilePerm
	}

	return mode
}

// writeTarFile copies a regular file entry from body to target, which must
// already be validated to sit inside the extraction root.
func writeTarFile(body io.Reader, hdr *tar.Header, target string) error {
	err := os.MkdirAll(filepath.Dir(target), archiveDirPerm)
	if err != nil {
		return fmt.Errorf("mkdir parent of %s: %w", target, err)
	}

	// A symlink already at target is replaced, never written through.
	info, err := os.Lstat(target)
	if err == nil && info.Mode()&fs.ModeSymlink != 0 {
		err = removeIfExists(target)
		if err != nil {
			return err
		}
	}
	// #nosec G304 — target is validated to be within destAbs by the caller.
	out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, tarFileMode(hdr))
	if err != nil {
		return fmt.Errorf("create %s: %w", target, err)
	}
	// #nosec G110 — decompression bomb is a DoS concern, out of scope here.
	_, err = io.Copy(out, body)
	if err != nil {
		return joinClose(fmt.Errorf("write %s: %w", target, err), out, target)
	}

	err = out.Close()
	if err != nil {
		return fmt.Errorf("close %s: %w", target, err)
	}

	return nil
}

// removeIfExists deletes path so a link can be created in its place. A path
// that is already absent is not an error.
func removeIfExists(path string) error {
	err := os.Remove(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove existing %s: %w", path, err)
	}

	return nil
}

// symlinkDestination resolves a symlink's link name the way the OS will:
// absolute names stand alone, relative names are relative to the directory
// that holds the link.
func symlinkDestination(target, linkname string) string {
	if filepath.IsAbs(linkname) {
		return filepath.Clean(linkname)
	}

	return filepath.Join(filepath.Dir(target), linkname)
}

// linkClimbsAfterName reports whether a symlink's link name has a ".." step
// after a named component ("a/../b"). The OS resolves "a" first, and when "a"
// is (or later becomes) a symlink, the ".." climbs from wherever "a" points,
// not from the directory the name suggests. The lexical check in
// writeTarSymlink cannot see that, so such names are refused outright.
// Leading ".." steps are fine: they climb from the link's own directory,
// which ensureNoSymlinkBelow keeps free of symlinks. Package managers write
// only leading ".." steps (pnpm: "../../.pnpm/react@19/node_modules/react").
func linkClimbsAfterName(linkname string) bool {
	named := false

	for part := range strings.SplitSeq(filepath.ToSlash(linkname), "/") {
		switch part {
		case "", ".":
		case "..":
			if named {
				return true
			}
		default:
			named = true
		}
	}

	return false
}

// writeTarSymlink creates a symlink at target after refusing any link name
// that would resolve outside destAbs. With no ".." after a named component,
// a link resolves to its own directory climbed by the leading ".." steps and
// then descends through names; each name is a real directory or a symlink
// that passed this same check, so the lexical result is the real one.
func writeTarSymlink(hdr *tar.Header, destAbs, target string) error {
	if linkClimbsAfterName(hdr.Linkname) || !withinDir(destAbs, symlinkDestination(target, hdr.Linkname)) {
		return fmt.Errorf("symlink %q -> %q %w", hdr.Name, hdr.Linkname, errLinkEscapes)
	}

	err := os.MkdirAll(filepath.Dir(target), archiveDirPerm)
	if err != nil {
		return fmt.Errorf("mkdir parent of symlink %s: %w", target, err)
	}

	err = removeIfExists(target)
	if err != nil {
		return err
	}

	err = os.Symlink(hdr.Linkname, target)
	if err != nil {
		return fmt.Errorf("symlink %s: %w", target, err)
	}

	return nil
}

// writeTarHardlink creates a hard link at target. Hardlink names in a tar are
// relative to the archive root (destAbs), and must stay inside it.
func writeTarHardlink(hdr *tar.Header, destAbs, target string) error {
	linkTarget, ok := joinWithin(destAbs, hdr.Linkname)
	if !ok {
		return fmt.Errorf("hardlink %q -> %q %w", hdr.Name, hdr.Linkname, errLinkEscapes)
	}

	err := ensureNoSymlinkBelow(destAbs, linkTarget)
	if err != nil {
		return fmt.Errorf("hardlink %q -> %q: %w", hdr.Name, hdr.Linkname, err)
	}

	err = os.MkdirAll(filepath.Dir(target), archiveDirPerm)
	if err != nil {
		return fmt.Errorf("mkdir parent of hardlink %s: %w", target, err)
	}

	err = removeIfExists(target)
	if err != nil {
		return err
	}

	err = os.Link(linkTarget, target)
	if err != nil {
		return fmt.Errorf("hardlink %s: %w", target, err)
	}

	return nil
}

// CreateTarGz packs srcDir into a gzipped tar at targetTar. Entries are
// relative to srcDir (no leading dir component). Uses system `tar` when
// available so behavior matches `ExtractTarGz`; no pure-Go fallback yet
// because every supported dev/CI host ships tar.
func CreateTarGz(srcDir, targetTar string) error {
	return CreateTarGzContext(context.Background(), srcDir, targetTar)
}

// CreateTarGzContext is CreateTarGz with a context that bounds the `tar`
// subprocess: canceling ctx kills it.
func CreateTarGzContext(ctx context.Context, srcDir, targetTar string) error {
	absTarget, err := filepath.Abs(targetTar)
	if err != nil {
		return fmt.Errorf("resolve tar target %s: %w", targetTar, err)
	}

	absSrc, err := filepath.Abs(srcDir)
	if err != nil {
		return fmt.Errorf("resolve tar source %s: %w", srcDir, err)
	}

	info, err := os.Stat(absSrc)
	if err != nil {
		return fmt.Errorf("tar source %s: %w", absSrc, err)
	}

	if !info.IsDir() {
		return fmt.Errorf("tar source %s %w", absSrc, errNotDirectory)
	}

	err = os.MkdirAll(filepath.Dir(absTarget), archiveDirPerm)
	if err != nil {
		return fmt.Errorf("mkdir for tar target: %w", err)
	}

	tarPath, err := exec.LookPath("tar")
	if err != nil {
		return fmt.Errorf("tar utility not found in PATH: %w", err)
	}

	// -C srcDir, then pack '.' so entries are stored without a leading
	// directory — symmetric with ExtractTarGz.
	// #nosec G204 -- tarPath comes from LookPath and the paths are passed as
	// separate argv entries, never through a shell.
	cmd := exec.CommandContext(ctx, tarPath, "-czf", absTarget, "-C", absSrc, ".")

	cmd.Env = append(os.Environ(), "COPYFILE_DISABLE=1")

	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("tar creation failed: %w - %s", err, string(out))
	}

	return nil
}

// CreateZip packs srcDir into a zip at targetZip. It prefers the system `zip`
// binary and falls back to a pure-Go writer when zip is missing or fails.
func CreateZip(srcDir, targetZip string) error {
	return CreateZipContext(context.Background(), srcDir, targetZip)
}

// CreateZipContext is CreateZip with a context that bounds the `zip`
// subprocess.
func CreateZipContext(ctx context.Context, srcDir, targetZip string) error {
	absTarget, err := filepath.Abs(targetZip)
	if err != nil {
		return fmt.Errorf("resolve zip target %s: %w", targetZip, err)
	}

	absSrc, err := filepath.Abs(srcDir)
	if err != nil {
		return fmt.Errorf("resolve zip source %s: %w", srcDir, err)
	}

	zipPath, err := exec.LookPath("zip")
	if err == nil {
		out, cmdErr := runSystemZip(ctx, zipPath, absSrc, absTarget)
		if cmdErr == nil {
			return nil
		}
		// Best-effort warning on stdout; the pure-Go fallback below runs
		// whether or not the warning could be printed.
		_, printErr := sensitive.Printf("System zip failed, falling back: %v - %s\n", cmdErr, string(out))
		if printErr != nil {
			SharedLogger.Debug("print zip fallback warning: %v", printErr)
		}
	}

	return writeZipFile(srcDir, targetZip, absTarget)
}

// runSystemZip runs `zip -rq9 absTarget .` inside absSrc and returns its
// combined output.
func runSystemZip(ctx context.Context, zipPath, absSrc, absTarget string) ([]byte, error) {
	// #nosec G204 -- zipPath comes from LookPath and arguments are passed as
	// separate argv entries, never through a shell.
	cmd := exec.CommandContext(ctx, zipPath, "-rq9", absTarget, ".")
	cmd.Dir = absSrc

	out, err := cmd.CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("run %s: %w", zipPath, err)
	}

	return out, nil
}

// writeZipFile creates targetZip and fills it with the contents of srcDir.
// absTarget is skipped during the walk so the archive never contains itself.
func writeZipFile(srcDir, targetZip, absTarget string) (err error) {
	zipFile, err := os.Create(filepath.Clean(targetZip))
	if err != nil {
		return fmt.Errorf("create zip %s: %w", targetZip, err)
	}
	defer func() { err = joinClose(err, zipFile, targetZip) }()

	return writeZipArchive(zipFile, srcDir, absTarget)
}

// writeZipArchive writes a zip of srcDir to out. The zip writer's Close error
// is returned because that is where the central directory gets flushed: a
// failure there means the archive is corrupt.
func writeZipArchive(out io.Writer, srcDir, absTarget string) (err error) {
	archive := zip.NewWriter(out)
	defer func() { err = joinClose(err, archive, "zip writer") }()

	walkErr := filepath.WalkDir(srcDir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}

		return addZipEntry(archive, srcDir, absTarget, path, entry)
	})
	if walkErr != nil {
		return fmt.Errorf("walk %s: %w", srcDir, walkErr)
	}

	return nil
}

// addZipEntry writes one walked path into archive, naming it relative to
// srcDir. The root itself and the output archive (absTarget) are skipped.
func addZipEntry(archive *zip.Writer, srcDir, absTarget, path string, entry fs.DirEntry) error {
	absPath, err := filepath.Abs(path)
	if err == nil && absPath == absTarget {
		return nil
	}

	relPath, err := filepath.Rel(srcDir, path)
	if err != nil {
		return fmt.Errorf("relative path of %s: %w", path, err)
	}

	if relPath == "." {
		return nil
	}

	header, err := zipHeaderFor(entry, relPath)
	if err != nil {
		return err
	}

	writer, err := archive.CreateHeader(header)
	if err != nil {
		return fmt.Errorf("zip header %s: %w", header.Name, err)
	}

	if entry.IsDir() {
		return nil
	}

	return copyFileTo(writer, path)
}

// zipHeaderFor builds the zip header for entry stored under relPath:
// directories get a trailing slash and are stored, files are deflated.
func zipHeaderFor(entry fs.DirEntry, relPath string) (*zip.FileHeader, error) {
	info, err := entry.Info()
	if err != nil {
		return nil, fmt.Errorf("stat %s: %w", relPath, err)
	}

	header, err := zip.FileInfoHeader(info)
	if err != nil {
		return nil, fmt.Errorf("zip header for %s: %w", relPath, err)
	}

	header.Name = filepath.ToSlash(relPath)
	if entry.IsDir() {
		header.Name += "/"
		header.Method = zip.Store
	} else {
		header.Method = zip.Deflate
	}

	return header, nil
}

// copyFileTo streams the file at path into writer.
func copyFileTo(writer io.Writer, path string) error {
	// WalkDir paths are already clean; Clean documents that for gosec.
	file, err := os.Open(filepath.Clean(path))
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer logClose(file, path)

	_, err = io.Copy(writer, file)
	if err != nil {
		return fmt.Errorf("copy %s: %w", path, err)
	}

	return nil
}
