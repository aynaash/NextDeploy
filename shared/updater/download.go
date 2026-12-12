package updater

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aynaash/nextdeploy/v2/shared"
)

const (
	checksumsTimeout = 2 * time.Minute
	downloadTimeout  = 10 * time.Minute
	// checksumLineFields is "<sha256> <filename>" in a GoReleaser checksums.txt.
	checksumLineFields = 2
	progressInterval   = 100 * time.Millisecond
	percent            = 100
	bytesPerMiB        = 1 << 20

	// maxChecksumsSize caps checksums.txt. A real one is a few hundred bytes
	// per asset; 1 MiB is far above that and still bounds memory.
	maxChecksumsSize = 1 << 20
	// maxArchiveSize caps a release archive download. An archive holds one
	// compressed binary, so it can never legitimately exceed the extracted
	// binary limit.
	maxArchiveSize = maxBinarySize
)

// errDownloadTooLarge is a response body over its size cap. A retry would
// get the same body, so it is not retried.
var errDownloadTooLarge = errors.New("download exceeds size limit")

// detectArchiveName returns the correct archive name based on GoReleaser naming.
//
// GoReleaser's name_template uses {{ .Os }}, which is the lowercase runtime.GOOS
// (e.g. "linux", "darwin", "windows"). The name must match exactly: the download
// URL tolerates case differences, but the checksums.txt lookup is a literal
// string match, so a title-cased name silently skips integrity verification.
func detectArchiveName(version, binaryBase, goos, goarch string) string {
	// Windows uses zip, others use tar.gz.
	ext := ".tar.gz"
	if goos == goosWindows {
		ext = ".zip"
	}

	// Remove leading v from version for the GoReleaser asset.
	cleanVersion := stripV(version)

	// e.g. nextdeploy_0.12.1_linux_amd64.tar.gz.
	return fmt.Sprintf("%s_%s_%s_%s%s", binaryBase, cleanVersion, goos, goarch, ext)
}

// fetchChecksums downloads checksums.txt for tag. Every release publishes
// it (GoReleaser's checksum step), so a failure is an error: installing
// without it would install an archive nobody checked.
func (u *updater) fetchChecksums(ctx context.Context, tag string) (map[string]string, error) {
	checksums, err := downloadChecksums(ctx, u.downloadBase+"/"+tag+"/checksums.txt", u.maxChecksumsBytes)
	if err != nil {
		return nil, fmt.Errorf("%w for %s: %w", errChecksumsUnavailable, tag, err)
	}

	return checksums, nil
}

// downloadChecksums downloads and parses a checksums file, refusing a body
// over limit bytes.
func downloadChecksums(ctx context.Context, url string, limit int64) (map[string]string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, checksumsTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("build checksums request: %w", err)
	}

	client := &http.Client{Timeout: checksumsTimeout}

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch checksums: %w", err)
	}
	defer closeBestEffort(resp.Body)

	if resp.StatusCode != http.StatusOK {
		return nil, &statusError{code: resp.StatusCode}
	}

	body, err := readLimited(resp.Body, limit)
	if err != nil {
		return nil, fmt.Errorf("read checksums: %w", err)
	}

	return parseChecksums(string(body)), nil
}

// readLimited reads all of r, or fails with errDownloadTooLarge once it has
// seen more than limit bytes.
func readLimited(r io.Reader, limit int64) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}

	if int64(len(body)) > limit {
		return nil, fmt.Errorf("%w: more than %d bytes", errDownloadTooLarge, limit)
	}

	return body, nil
}

// parseChecksums parses "<sha256>  <filename>" lines into filename -> sum.
// Blank and malformed lines are skipped.
func parseChecksums(body string) map[string]string {
	checksums := make(map[string]string)

	for line := range strings.SplitSeq(body, "\n") {
		fields := strings.Fields(line)
		if len(fields) < checksumLineFields {
			continue
		}

		checksums[fields[1]] = fields[0]
	}

	return checksums
}

// downloadVerified downloads a release asset and checks it against the
// release's checksums.txt. Self-update and `upgrade-daemon` both use it. It
// fails closed: when checksums.txt cannot be fetched, has no entry for the
// asset, or the sum does not match, it returns a verification error and the
// caller installs nothing. The daemon's auto-update logs it and tries again
// at its next check.
func (u *updater) downloadVerified(ctx context.Context, tag, assetName, destPath string, opts *UpdateOptions) error {
	checksums, err := u.fetchChecksums(ctx, tag)
	if err != nil {
		return newUpdateError(stageVerification, unverifiedReleaseMessage, true, err)
	}

	err = u.downloadBinary(ctx, tag, assetName, destPath, opts)
	if err != nil {
		return err
	}

	err = verifyBinaryIntegrity(destPath, assetName, checksums)
	if err != nil {
		return newUpdateError(stageVerification, unverifiedReleaseMessage, true, err)
	}

	u.printf(" Archive integrity verified\n")

	return nil
}

// verifyBinaryIntegrity checks the file at binPath against binaryName's
// entry in checksums (or binaryName.exe's, for Windows). A missing entry is
// an error, like a mismatch: there is nothing to check the file against.
func verifyBinaryIntegrity(binPath, binaryName string, checksums map[string]string) error {
	expectedChecksum, ok := checksums[binaryName]
	if !ok {
		expectedChecksum, ok = checksums[binaryName+".exe"]
		if !ok {
			return fmt.Errorf("%w %s", errNoChecksumEntry, binaryName)
		}
	}

	actualChecksum, err := sha256File(binPath)
	if err != nil {
		return err
	}

	if actualChecksum != expectedChecksum {
		return fmt.Errorf("%w: expected %s, got %s", errChecksumMismatch, expectedChecksum, actualChecksum)
	}

	return nil
}

// sha256File returns the hex SHA-256 of the file at path.
func sha256File(path string) (string, error) {
	file, err := os.Open(filepath.Clean(path))
	if err != nil {
		return "", fmt.Errorf("open %s: %w", path, err)
	}
	defer closeBestEffort(file)

	hash := sha256.New()

	_, err = io.Copy(hash, file)
	if err != nil {
		return "", fmt.Errorf("hash %s: %w", path, err)
	}

	return hex.EncodeToString(hash.Sum(nil)), nil
}

// downloadBinary downloads a release asset with progress and retries.
func (u *updater) downloadBinary(ctx context.Context, version, binaryName, destPath string, opts *UpdateOptions) error {
	if opts == nil {
		opts = DefaultUpdateOptions()
	}

	downloadURL := u.downloadBase + "/" + version + "/" + binaryName

	u.printf(" Downloading: %s\n", binaryName)

	var lastErr error

	for attempt := 1; attempt <= maxRetries; attempt++ {
		err := u.attemptDownload(ctx, downloadURL, destPath, opts)
		if err == nil {
			return nil
		}

		if errors.Is(err, errBadDownloadURL) || errors.Is(err, errDownloadTooLarge) {
			return newUpdateError(stageDownload, "cannot download "+binaryName, false, err)
		}

		lastErr = err
		u.printf("⚠️  Download failed (attempt %d/%d): %v\n", attempt, maxRetries, err)

		wait := u.backoff(attempt)
		if wait == 0 {
			continue
		}

		sleepErr := u.sleep(ctx, wait)
		if sleepErr != nil {
			lastErr = sleepErr

			break
		}
	}

	return newUpdateError(stageDownload, fmt.Sprintf("failed to download after %d attempts", maxRetries), true, lastErr)
}

// newDownloadClient returns the HTTP client for release assets.
//
// Secure by default: the standard client verifies TLS. We only build an
// insecure transport when the caller has explicitly opted out (e.g. an
// air-gapped mirror with a self-signed cert), and we say so loudly.
func (u *updater) newDownloadClient(opts *UpdateOptions) *http.Client {
	client := &http.Client{Timeout: downloadTimeout}

	if !opts.VerifySSL {
		u.printf("⚠️  TLS certificate verification is DISABLED for this download (VerifySSL=false).\n")

		client.Transport = &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, // #nosec G402 -- explicit, opt-in only
		}
	}

	return client
}

// attemptDownload performs a single download attempt.
func (u *updater) attemptDownload(ctx context.Context, url, destPath string, opts *UpdateOptions) error {
	reqCtx, cancel := context.WithTimeout(ctx, downloadTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return fmt.Errorf("build download request: %w: %w", errBadDownloadURL, err)
	}

	req.Header.Set("Accept", "application/octet-stream")
	req.Header.Set("User-Agent", "nextdeploy-updater/"+shared.Version)

	resp, err := u.newDownloadClient(opts).Do(req)
	if err != nil {
		return fmt.Errorf("download: %w", err)
	}
	defer closeBestEffort(resp.Body)

	err = checkDownloadStatus(resp.StatusCode)
	if err != nil {
		return err
	}

	if resp.ContentLength > u.maxArchiveBytes {
		return fmt.Errorf("%w: server reports %d bytes, limit is %d", errDownloadTooLarge,
			resp.ContentLength, u.maxArchiveBytes)
	}

	if resp.ContentLength > 0 {
		u.printf("   Size: %s\n", formatBytes(resp.ContentLength))
	}

	written, err := writeDownload(destPath, newProgressReader(resp.Body, resp.ContentLength, u.out), u.maxArchiveBytes)
	if err != nil {
		return err
	}

	// Verify download completed.
	if resp.ContentLength > 0 && written != resp.ContentLength {
		return fmt.Errorf("%w: %d of %d bytes", errIncompleteDownload, written, resp.ContentLength)
	}

	u.printf("\n") // New line after progress.

	return nil
}

// checkDownloadStatus maps a download response status to an error.
func checkDownloadStatus(code int) error {
	switch code {
	case http.StatusOK:
		return nil
	case http.StatusNotFound:
		return errBinaryNotPublished
	default:
		return &statusError{code: code}
	}
}

// writeDownload streams src into destPath and syncs it to disk. More than
// limit bytes fails with errDownloadTooLarge, so a bad mirror cannot fill
// the disk before the checksum check runs.
//
// O_TRUNC, not O_EXCL: a previous attempt that failed mid-download (e.g. a
// network timeout) leaves a partial file in the temp dir. O_EXCL would make
// every subsequent retry fail with "file exists", defeating the retry loop —
// truncate and re-download instead.
func writeDownload(destPath string, src io.Reader, limit int64) (written int64, err error) {
	file, err := openExecutable(destPath, os.O_RDWR|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		return 0, err
	}
	defer func() { err = joinClose(err, file) }()

	written, err = io.Copy(file, io.LimitReader(src, limit+1))
	if err != nil {
		return written, fmt.Errorf("write %s: %w", destPath, err)
	}

	if written > limit {
		return written, fmt.Errorf("%w: %s is over %d bytes", errDownloadTooLarge, destPath, limit)
	}

	err = file.Sync()
	if err != nil {
		return written, fmt.Errorf("sync %s: %w", destPath, err)
	}

	return written, nil
}

// openExecutable opens path with flag and mode 0755.
func openExecutable(path string, flag int) (*os.File, error) {
	file, err := os.OpenFile(filepath.Clean(path), flag, execPerm)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}

	return file, nil
}

// formatBytes converts bytes to human readable format.
func formatBytes(bytes int64) string {
	const unit = 1024
	if bytes < unit {
		return fmt.Sprintf("%d B", bytes)
	}

	div, exp := int64(unit), 0
	for n := bytes / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}

	return fmt.Sprintf("%.1f %cB", float64(bytes)/float64(div), "KMGTPE"[exp])
}

// progressReader wraps a download body and prints progress as it is read.
type progressReader struct {
	reader    io.Reader
	out       io.Writer
	total     int64
	current   int64
	lastPrint time.Time
}

func newProgressReader(reader io.Reader, total int64, out io.Writer) *progressReader {
	return &progressReader{reader: reader, out: out, total: total, current: 0, lastPrint: time.Time{}}
}

func (p *progressReader) Read(buf []byte) (int, error) {
	count, err := p.reader.Read(buf)
	p.current += int64(count)

	if p.total > 0 && time.Since(p.lastPrint) > progressInterval {
		p.report()
	}

	// io.Reader contract: io.EOF must come back unwrapped or io.Copy treats
	// the end of the body as a failure.
	return count, err //nolint:wrapcheck // see above: wrapping io.EOF breaks io.Copy.
}

// report prints the current percentage and speed.
func (p *progressReader) report() {
	percentage := float64(p.current) / float64(p.total) * percent
	speed := float64(p.current) / time.Since(p.lastPrint).Seconds()
	writef(p.out, "\r   Downloading... %.1f%% (%.1f MB/s)", percentage, speed/bytesPerMiB)

	p.lastPrint = time.Now()

	if p.current == p.total {
		writef(p.out, "\r   Download complete!                    \n")
	}
}
