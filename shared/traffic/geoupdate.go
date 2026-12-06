package traffic

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

// dbipURLTemplate is the DB-IP Lite country download, published monthly as
// dbip-country-lite-YYYY-MM.mmdb.gz.
const dbipURLTemplate = "https://download.db-ip.com/free/dbip-country-lite-%s.mmdb.gz"

const (
	// maxGeoDBBytes bounds the decompressed download (the real file is ~7 MB).
	maxGeoDBBytes = 128 << 20
	// geoDownloadTimeout applies when UpdateGeoDB is given no client.
	geoDownloadTimeout = 2 * time.Minute
	// geoDirPerm / geoFilePerm keep the database world-readable: it is public
	// CC BY 4.0 data, and `nextdeployd traffic` may run as a non-root user.
	geoDirPerm   = 0o755
	geoFilePerm  = 0o644
	geoUserAgent = "nextdeployd-geoip"
)

var (
	errGeoHTTPStatus = errors.New("unexpected HTTP status")
	errGeoDBTooLarge = errors.New("geo database exceeds size limit")
)

// UpdateGeoDB downloads the current DB-IP Lite country database to path,
// falling back to last month's edition early in a month before the new one is
// published. The file is validated by opening it before an atomic rename, so a
// bad download never replaces a working database.
func UpdateGeoDB(ctx context.Context, client *http.Client, path string, now time.Time) (string, error) {
	return downloadGeoDB(ctx, client, dbipURLTemplate, path, now)
}

// downloadGeoDB is UpdateGeoDB with the download URL template injectable, so
// tests can point it at an httptest server.
func downloadGeoDB(ctx context.Context, client *http.Client, urlTemplate, path string, now time.Time) (string, error) {
	if client == nil {
		client = &http.Client{Timeout: geoDownloadTimeout}
	}

	err := os.MkdirAll(filepath.Dir(path), geoDirPerm)
	if err != nil {
		return "", fmt.Errorf("create geo database directory: %w", err)
	}

	var lastErr error

	for _, month := range []time.Time{now, now.AddDate(0, -1, 0)} {
		url := fmt.Sprintf(urlTemplate, month.Format("2006-01"))

		dlErr := downloadMMDB(ctx, client, url, path)
		if dlErr != nil {
			lastErr = dlErr

			continue
		}

		return url, nil
	}

	return "", lastErr
}

// downloadMMDB fetches url into a temp file next to path, validates it and
// atomically replaces path with it.
func downloadMMDB(ctx context.Context, client *http.Client, url, path string) error {
	tmpName, err := fetchMMDB(ctx, client, url, filepath.Dir(path))
	if err != nil {
		return err
	}

	return installMMDB(tmpName, path)
}

// fetchMMDB downloads and decompresses url into a temp file in dir. On error
// no temp file is left behind.
func fetchMMDB(ctx context.Context, client *http.Client, url, dir string) (tmpName string, err error) {
	defer func() {
		if err != nil && tmpName != "" {
			err = errors.Join(err, removeTemp(tmpName))
			tmpName = ""
		}
	}()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return "", fmt.Errorf("build request for %s: %w", url, err)
	}

	req.Header.Set("User-Agent", geoUserAgent)

	resp, err := client.Do(req) // #nosec G107 — fixed DB-IP host
	if err != nil {
		return "", fmt.Errorf("GET %s: %w", url, err)
	}

	defer func() { err = joinClose(err, resp.Body, "close response body") }()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("GET %s: %w: %s", url, errGeoHTTPStatus, resp.Status)
	}

	gzReader, err := gzip.NewReader(resp.Body)
	if err != nil {
		return "", fmt.Errorf("decompress %s: %w", url, err)
	}

	defer func() { err = joinClose(err, gzReader, "close gzip stream") }()

	return writeTempMMDB(dir, gzReader)
}

// writeTempMMDB copies at most maxGeoDBBytes from src into a new temp file
// in dir and returns its name. On error the temp file is removed.
func writeTempMMDB(dir string, src io.Reader) (string, error) {
	tmp, err := os.CreateTemp(dir, ".geo-*.mmdb")
	if err != nil {
		return "", fmt.Errorf("create temp geo database: %w", err)
	}

	tmpName := tmp.Name()

	written, err := io.Copy(tmp, io.LimitReader(src, maxGeoDBBytes+1))
	if err != nil {
		err = fmt.Errorf("write %s: %w", tmpName, err)
	}

	closeErr := tmp.Close()
	if err == nil && closeErr != nil {
		err = fmt.Errorf("close %s: %w", tmpName, closeErr)
	}

	if err == nil && written > maxGeoDBBytes {
		err = fmt.Errorf("%w (%d bytes)", errGeoDBTooLarge, maxGeoDBBytes)
	}

	if err != nil {
		return "", errors.Join(err, removeTemp(tmpName))
	}

	return tmpName, nil
}

// installMMDB checks that tmpName opens as a MaxMind database, then renames
// it over path. On error tmpName is removed and path is untouched.
func installMMDB(tmpName, path string) (err error) {
	defer func() {
		if err != nil {
			err = errors.Join(err, removeTemp(tmpName))
		}
	}()

	db, err := OpenMMDB(tmpName)
	if err != nil {
		return fmt.Errorf("downloaded file is not a valid mmdb: %w", err)
	}

	err = db.Close()
	if err != nil {
		return err
	}

	err = os.Chmod(tmpName, geoFilePerm)
	if err != nil {
		return fmt.Errorf("chmod %s: %w", tmpName, err)
	}

	err = os.Rename(tmpName, path)
	if err != nil {
		return fmt.Errorf("install geo database at %s: %w", path, err)
	}

	return nil
}

// removeTemp deletes a temp file; one that is already gone is not an error.
func removeTemp(name string) error {
	err := os.Remove(name)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove temp file: %w", err)
	}

	return nil
}
