package caddy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// recordedRequest is what the fake admin API saw.
type recordedRequest struct {
	method      string
	path        string
	contentType string
	body        string
}

// fakeAdmin is an httptest Caddy admin API that answers every request with
// status and body and records what it received.
type fakeAdmin struct {
	mu       sync.Mutex
	requests []recordedRequest
}

func newFakeAdmin(t *testing.T, status int, body string) (*Manager, *fakeAdmin) {
	t.Helper()

	admin := &fakeAdmin{mu: sync.Mutex{}, requests: nil}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		payload, err := io.ReadAll(req.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}

		admin.mu.Lock()
		admin.requests = append(admin.requests, recordedRequest{
			method: req.Method, path: req.URL.Path, contentType: req.Header.Get(headerContentType), body: string(payload),
		})
		admin.mu.Unlock()

		writer.WriteHeader(status)

		_, err = io.WriteString(writer, body)
		if err != nil {
			t.Errorf("write response: %v", err)
		}
	}))
	t.Cleanup(server.Close)

	return New(server.URL + "/"), admin
}

func (a *fakeAdmin) only(t *testing.T) recordedRequest {
	t.Helper()

	a.mu.Lock()
	defer a.mu.Unlock()

	if len(a.requests) != 1 {
		t.Fatalf("admin API got %d requests, want 1", len(a.requests))
	}

	return a.requests[0]
}

func TestNew_TrimsSlashAndSetsTimeout(t *testing.T) {
	t.Parallel()

	manager := New("http://localhost:2019/")
	if manager.adminAPI != "http://localhost:2019" || manager.client.Timeout != defaultAdminTimeout {
		t.Fatalf("New = %+v", manager)
	}
}

func TestGetConfig(t *testing.T) {
	t.Parallel()

	manager, admin := newFakeAdmin(t, http.StatusOK, `{"apps":{}}`)

	cfg, err := manager.GetConfig(context.Background())
	if err != nil {
		t.Fatalf("GetConfig: %v", err)
	}

	if cfg.Content != `{"apps":{}}` || cfg.Format != formatJSON {
		t.Fatalf("GetConfig = %+v", cfg)
	}

	if got := admin.only(t); got.method != http.MethodGet || got.path != "/config/" {
		t.Fatalf("request = %+v", got)
	}
}

func TestGetConfig_BadStatus(t *testing.T) {
	t.Parallel()

	manager, _ := newFakeAdmin(t, http.StatusServiceUnavailable, "down")

	_, err := manager.GetConfig(context.Background())
	if !errors.Is(err, errUnexpectedStatus) || err.Error() != "unexpected status code: 503" {
		t.Fatalf("err = %v", err)
	}
}

func TestApplyAndValidateRouting(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name            string
		call            func(manager *Manager, cfg *Config) error
		format          string
		wantMethod      string
		wantPath        string
		wantContentType string
	}{
		{"apply json", (*Manager).applyBg, formatJSON, http.MethodPut, "/config/", contentTypeJSON},
		{"apply caddyfile", (*Manager).applyBg, formatCaddyfile, http.MethodPut, "/load", contentTypeCaddyfile},
		{"validate json", (*Manager).validateBg, formatJSON, http.MethodPost, "/load", contentTypeJSON},
		{"validate caddyfile", (*Manager).validateBg, formatCaddyfile, http.MethodPost, "/adapt", contentTypeCaddyfile},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			manager, admin := newFakeAdmin(t, http.StatusOK, "")

			err := testCase.call(manager, &Config{Content: "site {}", Format: testCase.format})
			if err != nil {
				t.Fatalf("call: %v", err)
			}

			got := admin.only(t)
			if got.method != testCase.wantMethod || got.path != testCase.wantPath ||
				got.contentType != testCase.wantContentType || got.body != "site {}" {
				t.Fatalf("request = %+v", got)
			}
		})
	}
}

func (cm *Manager) applyBg(cfg *Config) error { return cm.ApplyConfig(context.Background(), cfg) }

func (cm *Manager) validateBg(cfg *Config) error { return cm.ValidateConfig(context.Background(), cfg) }

func TestApplyAndValidate_Errors(t *testing.T) {
	t.Parallel()

	manager, _ := newFakeAdmin(t, http.StatusBadRequest, "bad directive")
	cfg := &Config{Content: "x", Format: formatCaddyfile}

	err := manager.ApplyConfig(context.Background(), cfg)
	if !errors.Is(err, errApplyFailed) || err.Error() != "failed to apply config (status 400): bad directive" {
		t.Fatalf("apply err = %v", err)
	}

	err = manager.ValidateConfig(context.Background(), cfg)
	if !errors.Is(err, errValidateFailed) || err.Error() != "config validation failed (status 400): bad directive" {
		t.Fatalf("validate err = %v", err)
	}

	unknown := &Config{Content: "x", Format: "yaml"}

	err = manager.ApplyConfig(context.Background(), unknown)
	if !errors.Is(err, errUnsupportedFormat) || err.Error() != "unsupported config format: yaml" {
		t.Fatalf("apply unknown err = %v", err)
	}

	err = manager.ValidateConfig(context.Background(), unknown)
	if !errors.Is(err, errUnsupportedFormat) {
		t.Fatalf("validate unknown err = %v", err)
	}
}

func TestPatchConfig(t *testing.T) {
	t.Parallel()

	manager, admin := newFakeAdmin(t, http.StatusOK, "")

	err := manager.PatchConfig(context.Background(), "/config/apps/http", map[string]int{"grace": 5})
	if err != nil {
		t.Fatalf("PatchConfig: %v", err)
	}

	got := admin.only(t)
	if got.method != http.MethodPatch || got.path != "/config/apps/http" || got.contentType != contentTypeJSON ||
		got.body != `{"grace":5}` {
		t.Fatalf("request = %+v", got)
	}
}

func TestPatchConfig_Errors(t *testing.T) {
	t.Parallel()

	manager, _ := newFakeAdmin(t, http.StatusInternalServerError, "boom")

	err := manager.PatchConfig(context.Background(), "/config/", map[string]int{})
	if !errors.Is(err, errPatchFailed) || err.Error() != "failed to patch config (status 500): boom" {
		t.Fatalf("err = %v", err)
	}

	err = manager.PatchConfig(context.Background(), "/config/", func() {})
	if err == nil || !strings.Contains(err.Error(), "failed to marshal config") {
		t.Fatalf("marshal err = %v", err)
	}
}

// A closed server makes every call fail at the transport, which must be
// reported with the operation's own prefix.
var errTransport = errors.New("connection refused")

// failingTransport fails every request before it reaches the network.
type failingTransport struct{}

func (failingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errTransport
}

func TestManager_TransportErrors(t *testing.T) {
	t.Parallel()

	// Fail in the transport, not by dialing a closed server's port: a parallel
	// test's server can be given that port and answer the call.
	manager := New("http://caddy.invalid")
	manager.client.Transport = failingTransport{}

	ctx := context.Background()
	cfg := &Config{Content: "x", Format: formatJSON}

	_, err := manager.GetConfig(ctx)
	if err == nil || !strings.HasPrefix(err.Error(), "failed to get config: ") {
		t.Errorf("GetConfig err = %v", err)
	}

	err = manager.ApplyConfig(ctx, cfg)
	if err == nil || !strings.HasPrefix(err.Error(), "failed to apply config: ") {
		t.Errorf("ApplyConfig err = %v", err)
	}

	err = manager.ValidateConfig(ctx, cfg)
	if err == nil || !strings.HasPrefix(err.Error(), "failed to validate config: ") {
		t.Errorf("ValidateConfig err = %v", err)
	}

	err = manager.PatchConfig(ctx, "/config/", cfg)
	if err == nil || !strings.HasPrefix(err.Error(), "failed to patch config: ") {
		t.Errorf("PatchConfig err = %v", err)
	}
}

func TestManager_BadAdminURL(t *testing.T) {
	t.Parallel()

	manager := New("http://bad host")
	ctx := context.Background()

	_, err := manager.GetConfig(ctx)
	if err == nil || !strings.Contains(err.Error(), "failed to create request") {
		t.Errorf("GetConfig err = %v", err)
	}

	err = manager.ApplyConfig(ctx, &Config{Content: "x", Format: formatJSON})
	if err == nil || !strings.Contains(err.Error(), "failed to create request") {
		t.Errorf("ApplyConfig err = %v", err)
	}
}

// A body that ends early (Content-Length larger than what is sent) must be
// reported as a read failure, not silently truncated.
func TestAdminCall_ShortBody(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Length", "100")
		writer.WriteHeader(http.StatusOK)

		_, err := io.WriteString(writer, "short")
		if err != nil {
			t.Errorf("write: %v", err)
		}
	}))
	t.Cleanup(server.Close)

	_, err := New(server.URL).GetConfig(context.Background())
	if err == nil || !strings.Contains(err.Error(), "failed to read response body") {
		t.Fatalf("err = %v, want a read error", err)
	}
}

func TestLoadAndSaveConfig(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	manager := New("http://localhost:2019")

	for name, wantFormat := range map[string]string{"Caddyfile": formatCaddyfile, "caddy.json": formatJSON} {
		path := filepath.Join(dir, name)

		err := manager.SaveConfig(&Config{Content: "content of " + name, Format: wantFormat}, path)
		if err != nil {
			t.Fatalf("SaveConfig %s: %v", name, err)
		}

		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != configFilePerm {
			t.Fatalf("saved %s: info=%v err=%v", name, info, err)
		}

		loaded, err := manager.LoadConfig(path)
		if err != nil {
			t.Fatalf("LoadConfig %s: %v", name, err)
		}

		if loaded.Content != "content of "+name || loaded.Format != wantFormat {
			t.Fatalf("LoadConfig %s = %+v", name, loaded)
		}
	}

	_, statErr := os.Stat(filepath.Join(dir, "Caddyfile.tmp"))
	if !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("temp file left behind: %v", statErr)
	}
}

func TestLoadAndSaveConfig_Errors(t *testing.T) {
	t.Parallel()

	manager := New("http://localhost:2019")
	dir := t.TempDir()

	_, err := manager.LoadConfig(filepath.Join(dir, "missing"))
	if err == nil || !strings.Contains(err.Error(), "failed to read config file") {
		t.Fatalf("load err = %v", err)
	}

	err = manager.SaveConfig(&Config{Content: "x", Format: formatJSON}, filepath.Join(dir, "no-such-dir", "Caddyfile"))
	if err == nil || !strings.Contains(err.Error(), "write config") {
		t.Fatalf("save write err = %v", err)
	}

	target := filepath.Join(dir, "target")

	err = os.MkdirAll(filepath.Join(target, "child"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = manager.SaveConfig(&Config{Content: "x", Format: formatJSON}, target)
	if err == nil || !strings.Contains(err.Error(), "move config into place") {
		t.Fatalf("save rename err = %v", err)
	}
}

func TestSiteAddresses(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"":                     "localhost",
		"example.com":          "example.com, www.example.com",
		"https://example.com/": "example.com, www.example.com",
		"http://www.a.io":      "www.a.io, a.io",
		"localhost:8080":       "localhost:8080",
		"127.0.0.1":            "127.0.0.1",
		"[::1]":                "[::1]",
	}
	for domain, want := range cases {
		if got := siteAddresses(domain); got != want {
			t.Errorf("siteAddresses(%q) = %q, want %q", domain, got, want)
		}
	}
}

func TestUpstreamOpen(t *testing.T) {
	t.Parallel()

	if got := upstreamOpen(3000, 0); got != "reverse_proxy 127.0.0.1:3000 {" {
		t.Errorf("zero sidecar = %q", got)
	}

	if got := upstreamOpen(3000, -1); got != "reverse_proxy 127.0.0.1:3000 {" {
		t.Errorf("negative sidecar = %q", got)
	}

	got := upstreamOpen(3000, 4000)
	if !strings.HasPrefix(got, "reverse_proxy 127.0.0.1:4000 127.0.0.1:3000 {\n") ||
		!strings.HasSuffix(got, "unhealthy_status 5xx") {
		t.Errorf("sidecar = %q", got)
	}
}
