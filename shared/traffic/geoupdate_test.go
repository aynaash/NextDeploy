package traffic

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// geoTestNow is early December, before that month's edition is published.
func geoTestNow() time.Time { return time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC) }

func gzipBytes(t *testing.T, data []byte) []byte {
	t.Helper()

	var buf bytes.Buffer

	writer := gzip.NewWriter(&buf)

	_, err := writer.Write(data)
	if err != nil {
		t.Fatal(err)
	}

	err = writer.Close()
	if err != nil {
		t.Fatal(err)
	}

	return buf.Bytes()
}

// geoServer serves body for every month except the ones listed as missing,
// and records the requested paths.
type geoServer struct {
	mu      sync.Mutex
	paths   []string
	agents  []string
	missing string
	body    []byte
}

func (g *geoServer) ServeHTTP(writer http.ResponseWriter, req *http.Request) {
	g.mu.Lock()
	g.paths = append(g.paths, req.URL.Path)
	g.agents = append(g.agents, req.UserAgent())
	g.mu.Unlock()

	if g.missing != "" && strings.Contains(req.URL.Path, g.missing) {
		http.NotFound(writer, req)

		return
	}

	_, err := writer.Write(g.body)
	if err != nil {
		return
	}
}

func (g *geoServer) requested() []string {
	g.mu.Lock()
	defer g.mu.Unlock()

	return append([]string(nil), g.paths...)
}

func (g *geoServer) userAgents() []string {
	g.mu.Lock()
	defer g.mu.Unlock()

	return append([]string(nil), g.agents...)
}

func geoTestAddr() netip.Addr { return netip.MustParseAddr("81.2.69.142") }

func startGeoServer(t *testing.T, missing string, body []byte) (*geoServer, *httptest.Server) {
	t.Helper()

	handler := &geoServer{mu: sync.Mutex{}, paths: nil, agents: nil, missing: missing, body: body}
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	return handler, srv
}

func assertNoTempFiles(t *testing.T, dir string) {
	t.Helper()

	left, err := filepath.Glob(filepath.Join(dir, ".geo-*"))
	if err != nil {
		t.Fatal(err)
	}

	if len(left) != 0 {
		t.Errorf("temp files left behind: %v", left)
	}
}

func TestUpdateGeoDBRejectsBadFileAndKeepsOld(t *testing.T) {
	handler, srv := startGeoServer(t, "2026-12", gzipBytes(t, []byte("definitely not an mmdb")))

	path := filepath.Join(t.TempDir(), "geo.mmdb")

	err := os.WriteFile(path, []byte("previous good db"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	template := srv.URL + "/free/dbip-country-lite-%s.mmdb.gz"

	_, err = downloadGeoDB(context.Background(), srv.Client(), template, path, geoTestNow())
	if err == nil || !strings.Contains(err.Error(), "not a valid mmdb") {
		t.Fatalf("err = %v, want invalid mmdb", err)
	}

	kept, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}

	if string(kept) != "previous good db" {
		t.Error("existing database was clobbered by a bad download")
	}

	got := handler.requested()
	if len(got) != 2 || !strings.Contains(got[1], "2026-11") {
		t.Errorf("requests = %v, want current month then previous month", got)
	}

	assertNoTempFiles(t, filepath.Dir(path))
}

func TestUpdateGeoDBInstallsValidDatabase(t *testing.T) {
	handler, srv := startGeoServer(t, "2026-12", gzipBytes(t, buildTestMMDB(t, "de")))

	dir := filepath.Join(t.TempDir(), "nested", "geo")
	path := filepath.Join(dir, "country.mmdb")
	template := srv.URL + "/free/dbip-country-lite-%s.mmdb.gz"

	url, err := downloadGeoDB(context.Background(), srv.Client(), template, path, geoTestNow())
	if err != nil {
		t.Fatalf("updateGeoDB: %v", err)
	}

	if !strings.HasSuffix(url, "dbip-country-lite-2026-11.mmdb.gz") {
		t.Errorf("url = %s, want last month's edition", url)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	if perm := info.Mode().Perm(); perm != geoFilePerm {
		t.Errorf("perm = %o, want %o", perm, geoFilePerm)
	}

	installed, err := OpenMMDB(path)
	if err != nil {
		t.Fatal(err)
	}

	defer func() {
		closeErr := installed.Close()
		if closeErr != nil {
			t.Error(closeErr)
		}
	}()

	if got := installed.Country(geoTestAddr()); got != "DE" {
		t.Errorf("installed db country = %q, want DE", got)
	}

	if agents := handler.userAgents(); len(agents) == 0 || agents[0] != geoUserAgent {
		t.Errorf("user agents = %v", agents)
	}

	assertNoTempFiles(t, dir)
}

func TestUpdateGeoDBHTTPError(t *testing.T) {
	_, srv := startGeoServer(t, "dbip", nil)

	path := filepath.Join(t.TempDir(), "geo.mmdb")
	template := srv.URL + "/dbip-%s.mmdb.gz"

	_, err := downloadGeoDB(context.Background(), srv.Client(), template, path, geoTestNow())
	if !errors.Is(err, errGeoHTTPStatus) {
		t.Fatalf("err = %v, want errGeoHTTPStatus", err)
	}

	assertNoTempFiles(t, filepath.Dir(path))
}

func TestUpdateGeoDBNotGzip(t *testing.T) {
	_, srv := startGeoServer(t, "", []byte("plain text, not gzip"))

	path := filepath.Join(t.TempDir(), "geo.mmdb")
	template := srv.URL + "/dbip-%s.mmdb.gz"

	_, err := downloadGeoDB(context.Background(), srv.Client(), template, path, geoTestNow())
	if err == nil || !strings.Contains(err.Error(), "decompress") {
		t.Fatalf("err = %v, want decompress error", err)
	}
}

func TestUpdateGeoDBTransportAndRequestErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "geo.mmdb")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, srv := startGeoServer(t, "", nil)

	_, err := downloadGeoDB(ctx, srv.Client(), srv.URL+"/%s", path, geoTestNow())
	if !errors.Is(err, context.Canceled) {
		t.Errorf("canceled ctx: err = %v, want context.Canceled", err)
	}

	_, err = downloadGeoDB(context.Background(), nil, "://bad url %s", path, geoTestNow())
	if err == nil || !strings.Contains(err.Error(), "build request") {
		t.Errorf("bad url: err = %v, want build request error", err)
	}
}

func TestUpdateGeoDBMkdirFails(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "file")

	err := os.WriteFile(blocker, nil, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	_, err = UpdateGeoDB(context.Background(), nil, filepath.Join(blocker, "sub", "geo.mmdb"), geoTestNow())
	if err == nil || !strings.Contains(err.Error(), "create geo database directory") {
		t.Fatalf("err = %v, want mkdir error", err)
	}
}

func TestWriteTempMMDBCreateFails(t *testing.T) {
	_, err := writeTempMMDB(filepath.Join(t.TempDir(), "missing"), strings.NewReader("x"))
	if err == nil {
		t.Fatal("writeTempMMDB into a missing dir = nil error")
	}
}

func TestInstallMMDBRenameFails(t *testing.T) {
	dir := t.TempDir()
	tmp := filepath.Join(dir, ".geo-test.mmdb")

	err := os.WriteFile(tmp, buildTestMMDB(t, "fr"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	// Renaming a file over a non-empty directory fails on every platform.
	target := filepath.Join(dir, "target")

	err = os.MkdirAll(filepath.Join(target, "child"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = installMMDB(tmp, target)
	if err == nil || !strings.Contains(err.Error(), "install geo database") {
		t.Fatalf("err = %v, want install error", err)
	}

	_, statErr := os.Stat(tmp)
	if !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("temp file not removed after failed install: %v", statErr)
	}
}

func TestRemoveTemp(t *testing.T) {
	dir := t.TempDir()

	err := removeTemp(filepath.Join(dir, "gone"))
	if err != nil {
		t.Errorf("missing file: %v", err)
	}

	present := filepath.Join(dir, "present")

	err = os.WriteFile(present, nil, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = removeTemp(present)
	if err != nil {
		t.Errorf("present file: %v", err)
	}

	// A non-empty directory cannot be removed with os.Remove.
	err = os.MkdirAll(filepath.Join(dir, "full", "child"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = removeTemp(filepath.Join(dir, "full"))
	if err == nil {
		t.Error("non-empty dir: want error")
	}
}
