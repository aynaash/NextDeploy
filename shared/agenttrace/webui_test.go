package agenttrace

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

var errTestWrite = errors.New("client went away")

// TestDashboardHTMLUnchanged pins the embedded dashboard's bytes, so an edit
// to it is always deliberate (last: event fields written with textContent).
func TestDashboardHTMLUnchanged(t *testing.T) {
	const (
		wantSHA256 = "c3c01ad84d5bee41ed6087b214e4db0d5073aac8ca37431259b95c4c2524c353"
		wantLen    = 10468
	)

	sum := sha256.Sum256([]byte(dashboardHTML))
	if got := hex.EncodeToString(sum[:]); got != wantSHA256 || len(dashboardHTML) != wantLen {
		t.Errorf("dashboard.html changed: sha256 %s, %d bytes", got, len(dashboardHTML))
	}
}

func get(t *testing.T, url string) (status int, contentType, body string) {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, http.NoBody)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}

	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}

	defer func() {
		closeErr := resp.Body.Close()
		if closeErr != nil {
			t.Errorf("close body: %v", closeErr)
		}
	}()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}

	return resp.StatusCode, resp.Header.Get(headerContentType), string(data)
}

func TestTraceMuxRoutes(t *testing.T) {
	server := httptest.NewServer(newTraceMux(t.TempDir()))
	t.Cleanup(server.Close)

	tests := []struct {
		path       string
		wantStatus int
		wantType   string
		wantBody   string
	}{
		{path: "/", wantStatus: http.StatusOK, wantType: "text/html; charset=utf-8", wantBody: "Agent Trace Dashboard"},
		{path: "/missing", wantStatus: http.StatusNotFound, wantType: "text/plain; charset=utf-8", wantBody: "404"},
		{path: "/api/status", wantStatus: http.StatusOK, wantType: "application/json", wantBody: `"branch":"main"`},
		{
			path:       "/api/diff",
			wantStatus: http.StatusInternalServerError,
			wantType:   "text/plain; charset=utf-8",
			wantBody:   "Failed to get git diff",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.path, func(t *testing.T) {
			status, contentType, body := get(t, server.URL+testCase.path)
			if status != testCase.wantStatus || contentType != testCase.wantType || !strings.Contains(body, testCase.wantBody) {
				t.Errorf("GET %s = %d %q %q", testCase.path, status, contentType, body)
			}
		})
	}
}

func TestStatusPayload(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, NextDeployTraceDir)
	mkdirAll(t, dir)

	checkpoint := sampleCheckpoint()
	writeCheckpoint(t, dir, &checkpoint)

	err := RecordEvent(root, shipEventPtr("https://live.dev"))
	if err != nil {
		t.Fatalf("RecordEvent: %v", err)
	}

	server := httptest.NewServer(newTraceMux(root))
	t.Cleanup(server.Close)

	_, _, body := get(t, server.URL+"/api/status")

	var payload struct {
		Checkpoint    *HandoffCheckpoint `json:"checkpoint"`
		Events        []HandoffEvent     `json:"events"`
		ModifiedFiles []string           `json:"modified_files"`
		Branch        string             `json:"branch"`
		TraceDir      string             `json:"trace_dir"`
	}

	err = json.Unmarshal([]byte(body), &payload)
	if err != nil {
		t.Fatalf("decode %q: %v", body, err)
	}

	if payload.Checkpoint == nil || payload.Checkpoint.SessionID != "sess-123" {
		t.Errorf("checkpoint = %+v", payload.Checkpoint)
	}

	if len(payload.Events) != 1 || payload.Events[0].LiveURL != "https://live.dev" {
		t.Errorf("events = %+v", payload.Events)
	}

	if payload.ModifiedFiles != nil || payload.Branch != defaultBranch || payload.TraceDir != dir {
		t.Errorf("payload = %+v", payload)
	}
}

func TestDiffHandlerInRepo(t *testing.T) {
	repo := newGitRepo(t)
	writeFile(t, filepath.Join(repo, "draft.md"), "x")

	server := httptest.NewServer(newTraceMux(repo))
	t.Cleanup(server.Close)

	status, _, body := get(t, server.URL+"/api/diff")
	if status != http.StatusOK || !strings.Contains(body, "?? draft.md") {
		t.Errorf("GET /api/diff = %d %q", status, body)
	}
}

// failingWriter is a ResponseWriter whose body writes always fail.
type failingWriter struct {
	header http.Header
}

func (f *failingWriter) Header() http.Header { return f.header }

func (*failingWriter) Write([]byte) (int, error) { return 0, errTestWrite }

func (*failingWriter) WriteHeader(int) {}

func TestHandlersSurviveWriteErrors(t *testing.T) {
	root := t.TempDir()
	handlers := map[string]http.HandlerFunc{
		"/":           serveDashboard,
		"/api/status": statusHandler(root),
	}

	for path, handler := range handlers {
		t.Run(path, func(t *testing.T) {
			writer := &failingWriter{header: http.Header{}}
			handler(writer, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, http.NoBody))

			if writer.header.Get(headerContentType) == "" {
				t.Error("content type not set")
			}
		})
	}
}

func TestStartTraceUIPortInUse(t *testing.T) {
	var listenConfig net.ListenConfig

	listener, err := listenConfig.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	t.Cleanup(func() {
		closeErr := listener.Close()
		if closeErr != nil {
			t.Errorf("close listener: %v", closeErr)
		}
	})

	addr, ok := listener.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("unexpected addr type %T", listener.Addr())
	}

	projectDir := t.TempDir()
	done := make(chan error, 1)

	go func() { done <- StartTraceUI(projectDir, addr.Port) }()

	select {
	case err = <-done:
		if err == nil || !strings.Contains(err.Error(), "serve trace UI on 127.0.0.1:") {
			t.Errorf("StartTraceUI err = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("StartTraceUI did not fail on a busy port")
	}
}

// The dashboard shows events.json fields (deploy error text, targets, URLs).
// Writing them with innerHTML ran any markup they held, and an href built
// from live_url accepted javascript: URLs. Only literal markup may go
// through innerHTML, and links must be checked for an http(s) scheme.
func TestDashboardDoesNotInjectEventFields(t *testing.T) {
	assignments := regexp.MustCompile(`\.innerHTML\s*=\s*([^;]*);`).FindAllStringSubmatch(dashboardHTML, -1)
	for _, assignment := range assignments {
		if value := strings.TrimSpace(assignment[1]); value != "''" {
			t.Errorf("innerHTML assigned a non-empty value: %s", assignment[0])
		}
	}

	if strings.Contains(dashboardHTML, "href=\"' +") {
		t.Error("dashboard builds an href by string concatenation")
	}

	if !strings.Contains(dashboardHTML, "safeHTTPURL(") {
		t.Error("dashboard does not check the live URL scheme")
	}
}
