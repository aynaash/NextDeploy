package cloudflare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudflare/cloudflare-go/v6/workers"
	"github.com/gorilla/websocket"

	"github.com/aynaash/nextdeploy/v2/cli/internal/logs"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

func runFormatTailEventForTest(t *testing.T, out io.Writer, event *CFTailMessage, opts TailOptions) {
	t.Helper()

	err := formatTailEvent(out, event, opts)
	if err != nil {
		t.Fatalf("formatTailEvent: %v", err)
	}
}

// TestFormatTailEvent_Golden pins formatTailEvent byte for byte (colors on)
// against output captured before the lint refactor.
func TestFormatTailEvent_Golden(t *testing.T) {
	setTailColorEnv(t)

	goldens := tailFormatGoldens()

	for _, testCase := range tailFormatCases() {
		t.Run(testCase.name, func(t *testing.T) {
			want, ok := goldens[testCase.name]
			if !ok {
				t.Fatalf("no golden for %q", testCase.name)
			}

			text, ndjson := renderTailCase(t, &testCase)
			if text != want[0] {
				t.Errorf("text output changed:\n got %q\nwant %q", text, want[0])
			}

			if ndjson != want[1] {
				t.Errorf("ndjson output changed:\n got %q\nwant %q", ndjson, want[1])
			}
		})
	}
}

func TestFormatTailEvent_SimpleVsRawAndFilters(t *testing.T) {
	cases := tailFormatCases()
	event := cases[0].event

	var simpleBuf, ndjsonBuf bytes.Buffer

	opts := tailTestOptions()
	opts.QuietAssets = true
	opts.NDJSONOut = &ndjsonBuf
	runFormatTailEventForTest(t, &simpleBuf, event, opts)

	simpleOut := simpleBuf.String()
	for _, want := range []string{"[APP]", "Cause:", "Hint:", "Detail:", "externalRequire"} {
		if !strings.Contains(simpleOut, want) {
			t.Errorf("simple tail output missing %q:\n%s", want, simpleOut)
		}
	}

	if strings.Count(simpleOut, "Detail:") != 1 || strings.Count(simpleOut, "worker.mjs:3:12269") != 1 {
		t.Errorf("expected duplicate stack fragments to be collapsed into 1 Detail line in simple mode:\n%s", simpleOut)
	}

	var rec logs.ErrRecord

	err := json.Unmarshal(bytes.TrimSpace(ndjsonBuf.Bytes()), &rec)
	if err != nil {
		t.Fatalf("invalid NDJSON output: %v", err)
	}

	if rec.Owner != logs.OwnerApp || rec.Status != 500 || rec.SegmentPrefetch != "/_tree" {
		t.Errorf("unexpected NDJSON record: %+v", rec)
	}
}

// failingTailWriter fails every write.
type failingTailWriter struct{}

var errTailTestWrite = errors.New("disk full")

func (failingTailWriter) Write([]byte) (int, error) { return 0, errTailTestWrite }

func TestFormatTailEvent_ReportsWriteErrors(t *testing.T) {
	event := tailFormatCases()[0].event

	err := formatTailEvent(failingTailWriter{}, event, tailTestOptions())
	if !errors.Is(err, errTailTestWrite) {
		t.Fatalf("text write: got %v, want errTailTestWrite", err)
	}

	var text bytes.Buffer

	opts := tailTestOptions()
	opts.NDJSONOut = failingTailWriter{}

	err = formatTailEvent(&text, event, opts)
	if !errors.Is(err, errTailTestWrite) || text.Len() == 0 {
		t.Fatalf("ndjson write: got %v (text %d bytes), want text written and errTailTestWrite", err, text.Len())
	}
}

func TestTailWebSocketURL(t *testing.T) {
	cases := map[string]string{
		"https://tail.example/abc": "wss://tail.example/abc",
		"http://127.0.0.1:9/abc":   "ws://127.0.0.1:9/abc",
		"wss://already":            "wss://already",
	}
	for in, want := range cases {
		if got := tailWebSocketURL(in); got != want {
			t.Errorf("tailWebSocketURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTailDialHeader(t *testing.T) {
	if got := tailDialHeader("").Get("Authorization"); got != "" {
		t.Errorf("no token: Authorization = %q", got)
	}

	if got := tailDialHeader("tok").Get("Authorization"); got != "Bearer tok" {
		t.Errorf("Authorization = %q", got)
	}
}

func TestTailLogMessageTextAndHelpers(t *testing.T) {
	if got := tailLogMessageText([]any{"a", 1, nil}); got != "a 1 <nil>" {
		t.Errorf("array message = %q", got)
	}

	if got := tailLogMessageText(nil); got != "" {
		t.Errorf("nil message = %q", got)
	}

	if got := tailLogMessageText(map[string]int{"n": 1}); got != "map[n:1]" {
		t.Errorf("map message = %q", got)
	}

	for path, want := range map[string]bool{
		"/_next/static/x.js": true, "/_next/image?url=a": true, "/robots.txt": true,
		"/favicon.ico?v=1": true, "/api/x": false, "/": false,
	} {
		if got := isQuietAssetPath(path); got != want {
			t.Errorf("isQuietAssetPath(%q) = %v", path, got)
		}
	}

	headers := map[string]string{"CF-Ray": "ray-1", "exact": "e"}
	if tailHeaderLookup(headers, "exact") != "e" || tailHeaderLookup(headers, "cf-ray") != "ray-1" ||
		tailHeaderLookup(headers, "missing") != "" || tailHeaderLookup(nil, "cf-ray") != "" {
		t.Error("tailHeaderLookup must match exactly first, then case-insensitively")
	}

	if tailLogLevelColor("WARN") != tailPlainLogColor {
		t.Error("level colors are case-sensitive")
	}
}

func TestTailContextDone(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	if tailContextDone(ctx) {
		t.Fatal("live context reported done")
	}

	cancel()

	if !tailContextDone(ctx) {
		t.Fatal("canceled context not reported done")
	}
}

// recordingTailConn records shutdown calls.
type recordingTailConn struct {
	mu     sync.Mutex
	writes int
	closes int
}

func (c *recordingTailConn) WriteMessage(int, []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.writes++

	return nil
}

func (c *recordingTailConn) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.closes++

	return errTailTestWrite
}

// TestCloseTailConnOnCancel_ExitsWhenSessionEnds is the regression test for
// the per-reconnect goroutine leak: the closer used to wait on ctx alone, so
// every dropped session left one goroutine parked until Ctrl+C.
func TestCloseTailConnOnCancel_ExitsWhenSessionEnds(t *testing.T) {
	prov := newOfflineCFTestProvider()
	conn := &recordingTailConn{mu: sync.Mutex{}, writes: 0, closes: 0}

	sessionDone := make(chan struct{})
	close(sessionDone)

	finished := make(chan struct{})

	go func() {
		prov.closeTailConnOnCancel(context.Background(), sessionDone, conn)
		close(finished)
	}()

	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("closer goroutine did not exit after the session ended")
	}

	if conn.writes != 0 || conn.closes != 0 {
		t.Errorf("ended session must not be touched: writes=%d closes=%d", conn.writes, conn.closes)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	prov.closeTailConnOnCancel(ctx, make(chan struct{}), conn)

	if conn.writes != 1 || conn.closes != 1 {
		t.Errorf("cancel must send a close frame and close: writes=%d closes=%d", conn.writes, conn.closes)
	}

	prov.closeTailConn(conn) // close error is only logged.
}

// fakeTailFrames is the sequence each fake WebSocket session sends.
func fakeTailFrames(t *testing.T) [][]byte {
	t.Helper()

	event := tailTestEvent("GET", "https://app.example/boom", 503, "ok")

	encoded, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}

	return [][]byte{[]byte("not json"), encoded}
}

// tailFakeServers runs a Cloudflare API stand-in for tail create/delete and a
// WebSocket endpoint that streams frames and then hangs up. onConnect runs for
// every WebSocket connection with its 1-based number.
type tailFakeServers struct {
	api      *fakeCFAPI
	created  atomic.Int32
	deleted  atomic.Int32
	authSeen atomic.Value
}

func newTailFakeServers(t *testing.T, onConnect func(n int32)) *tailFakeServers {
	t.Helper()

	servers := &tailFakeServers{api: newFakeCFAPI(t), created: atomic.Int32{}, deleted: atomic.Int32{}, authSeen: atomic.Value{}}

	var connections atomic.Int32

	upgrader := websocket.Upgrader{Subprotocols: []string{tailSubprotocol}}
	wsServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		servers.authSeen.Store(req.Header.Get("Authorization"))

		conn, err := upgrader.Upgrade(writer, req, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)

			return
		}

		defer func() {
			closeErr := conn.Close()
			if closeErr != nil && !errors.Is(closeErr, websocket.ErrCloseSent) {
				t.Logf("server close: %v", closeErr)
			}
		}()

		for _, frame := range fakeTailFrames(t) {
			writeErr := conn.WriteMessage(websocket.TextMessage, frame)
			if writeErr != nil {
				return
			}
		}

		onConnect(connections.Add(1))
	}))
	t.Cleanup(wsServer.Close)

	servers.api.on(http.MethodPost, "/workers/scripts/app-worker/tails", func(writer http.ResponseWriter, _ *http.Request) {
		servers.created.Add(1)
		writeFakeCFResult(t, writer, map[string]any{"id": "tail-1", "url": wsServer.URL, "expires_at": "2030-01-01T00:00:00Z"})
	})
	servers.api.on(http.MethodDelete, "/workers/scripts/app-worker/tails/tail-1", func(writer http.ResponseWriter, _ *http.Request) {
		servers.deleted.Add(1)
		writeFakeCFResult(t, writer, map[string]any{})
	})

	return servers
}

func TestRunTailSession_StreamsUntilServerHangsUp(t *testing.T) {
	servers := newTailFakeServers(t, func(int32) {})
	prov := servers.api.provider()
	prov.apiToken = "test-token"

	var out bytes.Buffer

	err := prov.runTailSession(context.Background(), "app-worker", tailTestOptions(), &out)
	if err == nil || !strings.Contains(err.Error(), "read error") {
		t.Fatalf("got %v, want read error after the server hangs up", err)
	}

	if !strings.Contains(out.String(), "/boom") || !strings.Contains(out.String(), "503") {
		t.Errorf("event not printed:\n%s", out.String())
	}

	if servers.authSeen.Load() != "Bearer test-token" {
		t.Errorf("Authorization = %v", servers.authSeen.Load())
	}

	if servers.created.Load() != 1 || servers.deleted.Load() != 1 {
		t.Errorf("created=%d deleted=%d, want the session created and cleaned up", servers.created.Load(), servers.deleted.Load())
	}
}

func TestRunTailSession_Errors(t *testing.T) {
	t.Run("create fails", func(t *testing.T) {
		err := newFakeCFAPI(t).provider().runTailSession(context.Background(), "app-worker", tailTestOptions(), io.Discard)
		if err == nil || !strings.Contains(err.Error(), "failed to create tail session") {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("handshake rejected", func(t *testing.T) {
		notWS := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			http.Error(writer, "nope", http.StatusForbidden)
		}))
		t.Cleanup(notWS.Close)

		api := newFakeCFAPI(t)
		api.on(http.MethodPost, "/tails", func(writer http.ResponseWriter, _ *http.Request) {
			writeFakeCFResult(t, writer, map[string]any{"id": "tail-1", "url": notWS.URL})
		})

		err := api.provider().runTailSession(context.Background(), "app-worker", tailTestOptions(), io.Discard)
		if err == nil || !strings.Contains(err.Error(), "websocket handshake failed (403") {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("unreachable", func(t *testing.T) {
		api := newFakeCFAPI(t)
		api.on(http.MethodPost, "/tails", func(writer http.ResponseWriter, _ *http.Request) {
			writeFakeCFResult(t, writer, map[string]any{"id": "tail-1", "url": "http://127.0.0.1:1/ws"})
		})

		err := api.provider().runTailSession(context.Background(), "app-worker", tailTestOptions(), io.Discard)
		if err == nil || !strings.Contains(err.Error(), "failed to connect to tail websocket") {
			t.Fatalf("got %v", err)
		}
	})
}

func TestTailWithReconnect_ReconnectsThenStopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	servers := newTailFakeServers(t, func(n int32) {
		if n == 2 {
			cancel()
		}
	})
	prov := servers.api.provider()

	err := prov.tailWithReconnect(ctx, "app-worker", tailTestOptions(), io.Discard, 10*time.Millisecond)
	if err != nil {
		t.Fatalf("cancellation must be a clean stop, got %v", err)
	}

	if servers.created.Load() < 2 {
		t.Errorf("created=%d, want a reconnect after the first session dropped", servers.created.Load())
	}
}

func TestTailLogs_CancelledContextReturnsImmediately(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	cfg := new(config.NextDeployConfig)
	cfg.App.Name = "app"

	err := newOfflineCFTestProvider().TailLogs(ctx, cfg, "", io.Discard)
	if err != nil {
		t.Fatalf("TailLogs: %v", err)
	}
}

func TestTailWithReconnect_FirstAttemptFailureIsReturned(t *testing.T) {
	api := newFakeCFAPI(t) // tail create always fails.

	err := api.provider().tailWithReconnect(t.Context(), "app-worker", tailTestOptions(), io.Discard, time.Minute)
	if !errors.Is(err, errTailNotConnected) || !strings.Contains(err.Error(), "failed to create tail session") {
		t.Fatalf("got %v, want the first attempt's errTailNotConnected so logs can fall back to wrangler", err)
	}
}

func TestTailWithReconnect_CancelDuringBackoffAfterConnecting(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	t.Cleanup(cancel)

	servers := newTailFakeServers(t, func(int32) {})

	err := servers.api.provider().tailWithReconnect(ctx, "app-worker", tailTestOptions(), io.Discard, time.Minute)
	if err != nil {
		t.Fatalf("got %v, want nil once the context expires during backoff", err)
	}

	if got := servers.created.Load(); got != 1 {
		t.Errorf("created=%d, want 1: the dropped session must wait out the backoff", got)
	}
}

func TestTelemetryEventToExportEntry(t *testing.T) {
	event := workers.ObservabilityTelemetryQueryResponseEventsEvent{
		Timestamp: 1795699996836,
		Dataset:   "cloudflare-workers",
		Source: map[string]any{
			"level":   "error",
			"message": "TypeError: boom",
		},
		Metadata: workers.ObservabilityTelemetryQueryResponseEventsEventsMetadata{
			ID:        "evt-1",
			RequestID: "req-1",
			Level:     "error",
			Error:     "TypeError: boom",
		},
		Workers: workers.ObservabilityTelemetryQueryResponseEventsEventsWorkers{
			ScriptName: "nextdeploy-frontend-production",
			Outcome:    "exception",
			WallTimeMs: 42.5,
			CPUTimeMs:  8.2,
			Event: map[string]any{
				"request": map[string]any{
					"method": "GET",
					"url":    "https://nextdeploy.org/api/boom",
					"cf": map[string]any{
						"colo":    "OTP",
						"country": "KE",
						"asn":     33771,
					},
				},
				"response": map[string]any{
					"status": 500,
				},
			},
		},
	}

	entry := telemetryEventToExportEntry(&event)
	if entry.Metadata.RequestID != "req-1" || entry.Source.Level != "error" || entry.Source.MessageString() != "TypeError: boom" {
		t.Fatalf("unexpected mapped entry metadata/source: %+v", entry)
	}

	if entry.Workers.Event.Response.Status != 500 || entry.Workers.Event.Request.CF.Country != "KE" {
		t.Fatalf("unexpected mapped worker event: %+v", entry.Workers)
	}
}
