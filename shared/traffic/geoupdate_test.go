package traffic

import (
	"bytes"
	"compress/gzip"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestUpdateGeoDBRejectsBadFileAndKeepsOld(t *testing.T) {
	var (
		mu  sync.Mutex
		got []string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()

		got = append(got, r.URL.Path)
		mu.Unlock()

		if strings.Contains(r.URL.Path, "2026-12") {
			http.NotFound(w, r) // new month not published yet.

			return
		}

		var z bytes.Buffer

		zw := gzip.NewWriter(&z)
		_, _ = zw.Write([]byte("definitely not an mmdb"))
		_ = zw.Close()
		_, _ = w.Write(z.Bytes())
	}))
	defer srv.Close()

	old := dbipURL

	dbipURL = srv.URL + "/free/dbip-country-lite-%s.mmdb.gz"
	defer func() { dbipURL = old }()

	path := filepath.Join(t.TempDir(), "geo.mmdb")
	if err := os.WriteFile(path, []byte("previous good db"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := UpdateGeoDB(context.Background(), srv.Client(), path, time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC))
	if err == nil || !strings.Contains(err.Error(), "not a valid mmdb") {
		t.Fatalf("err = %v, want invalid mmdb", err)
	}

	if b, _ := os.ReadFile(path); string(b) != "previous good db" {
		t.Errorf("existing database was clobbered by a bad download")
	}

	if len(got) != 2 || !strings.Contains(got[1], "2026-11") {
		t.Errorf("requests = %v, want current month then previous month", got)
	}

	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".geo-*")); len(left) != 0 {
		t.Errorf("temp files left behind: %v", left)
	}
}
