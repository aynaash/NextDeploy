package traffic

import (
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

// dbipURL is the DB-IP Lite country download; a var so tests can point it at
// an httptest server. Published monthly as dbip-country-lite-YYYY-MM.mmdb.gz.
var dbipURL = "https://download.db-ip.com/free/dbip-country-lite-%s.mmdb.gz"

// maxGeoDBBytes bounds the decompressed download (the real file is ~7 MB).
const maxGeoDBBytes = 128 << 20

// UpdateGeoDB downloads the current DB-IP Lite country database to path,
// falling back to last month's edition early in a month before the new one is
// published. The file is validated by opening it before an atomic rename, so a
// bad download never replaces a working database.
func UpdateGeoDB(ctx context.Context, client *http.Client, path string, now time.Time) (string, error) {
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Minute}
	}

	err := os.MkdirAll(filepath.Dir(path), 0o755)
	if err != nil {
		return "", err
	}

	var lastErr error

	for _, month := range []time.Time{now, now.AddDate(0, -1, 0)} {
		url := fmt.Sprintf(dbipURL, month.Format("2006-01"))
		err := downloadMMDB(ctx, client, url, path)
		if err != nil {
			lastErr = err

			continue
		}

		return url, nil
	}

	return "", lastErr
}

func downloadMMDB(ctx context.Context, client *http.Client, url, path string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return err
	}

	req.Header.Set("User-Agent", "nextdeployd-geoip")

	resp, err := client.Do(req) // #nosec G107 — fixed DB-IP host
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %s", url, resp.Status)
	}

	gz, err := gzip.NewReader(resp.Body)
	if err != nil {
		return fmt.Errorf("decompress %s: %w", url, err)
	}
	defer gz.Close()

	tmp, err := os.CreateTemp(filepath.Dir(path), ".geo-*.mmdb")
	if err != nil {
		return err
	}

	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op after a successful rename.

	n, err := io.Copy(tmp, io.LimitReader(gz, maxGeoDBBytes+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}

	if err != nil {
		return err
	}

	if n > maxGeoDBBytes {
		return fmt.Errorf("geo database exceeds %d bytes", maxGeoDBBytes)
	}

	db, err := OpenMMDB(tmpName)
	if err != nil {
		return fmt.Errorf("downloaded file is not a valid mmdb: %w", err)
	}

	_ = db.Close()

	if err := os.Chmod(tmpName, 0o644); err != nil {
		return err
	}

	return os.Rename(tmpName, path)
}
