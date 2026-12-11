//go:build sim

package sim

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"time"
)

const (
	// OldCLIVersion is the last release before the Cloudflare lockdown: its
	// CLI never passes --behind-cloudflare.
	OldCLIVersion   = "2.1.1"
	downloadTimeout = 5 * time.Minute
	maxCLIBinary    = 512 << 20
)

var errNoCLIInArchive = errors.New("release archive has no nextdeploy binary")

// OldCLI returns the released nextdeploy CLI for this machine, downloaded
// once into the cache.
func (e *Env) OldCLI(ctx context.Context, version string) (cliPath string, err error) {
	bin := filepath.Join(e.Cache, "old-cli", version, "nextdeploy")

	_, err = os.Stat(bin)
	if err == nil {
		return bin, nil
	}

	archive := fmt.Sprintf("nextdeploy_%s_%s_%s.tar.gz", version, runtime.GOOS, runtime.GOARCH)
	url := fmt.Sprintf("https://github.com/aynaash/nextdeploy/releases/download/v%s/%s", version, archive)

	ctx, cancel := context.WithTimeout(ctx, downloadTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return "", fmt.Errorf("build request: %w", err)
	}

	client := &http.Client{Timeout: downloadTimeout}

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("download %s: %w", url, err)
	}

	defer func() { err = errors.Join(err, resp.Body.Close()) }()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download %s: %w: status %d", url, errNoCLIInArchive, resp.StatusCode)
	}

	err = extractBinary(resp.Body, "nextdeploy", bin)
	if err != nil {
		return "", err
	}

	return bin, nil
}

// extractBinary writes the archive member named name to dst.
func extractBinary(src io.Reader, name, dst string) error {
	gz, err := gzip.NewReader(src)
	if err != nil {
		return fmt.Errorf("gunzip: %w", err)
	}

	reader := tar.NewReader(gz)

	for {
		header, nextErr := reader.Next()
		if errors.Is(nextErr, io.EOF) {
			return errNoCLIInArchive
		}

		if nextErr != nil {
			return fmt.Errorf("read archive: %w", nextErr)
		}

		if path.Base(header.Name) != name || header.Typeflag != tar.TypeReg {
			continue
		}

		data, readErr := io.ReadAll(io.LimitReader(reader, maxCLIBinary))
		if readErr != nil {
			return fmt.Errorf("read %s: %w", name, readErr)
		}

		return writeFile(dst, data, execFilePerm)
	}
}
