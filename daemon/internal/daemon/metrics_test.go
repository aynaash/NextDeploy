package daemon

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestMetricsServerRoutes(t *testing.T) {
	srv := newMetricsServer("127.0.0.1:0")
	if srv.ReadTimeout != metricsReadTimeout || srv.WriteTimeout != metricsWriteTimeout {
		t.Fatalf("timeouts = %v / %v", srv.ReadTimeout, srv.WriteTimeout)
	}

	vars := httptest.NewRecorder()
	srv.Handler.ServeHTTP(vars, newSidecarFixtureRequest(t, http.MethodGet, "/debug/vars"))

	var published map[string]json.RawMessage

	err := json.Unmarshal(vars.Body.Bytes(), &published)
	if err != nil {
		t.Fatalf("decode /debug/vars: %v", err)
	}

	for _, key := range []string{"commands_handled", "requests_total", "version", "started_at", "goroutines", "uptime_seconds"} {
		if _, ok := published[key]; !ok {
			t.Errorf("/debug/vars is missing %q", key)
		}
	}

	root := httptest.NewRecorder()
	srv.Handler.ServeHTTP(root, newSidecarFixtureRequest(t, http.MethodGet, "/"))

	if root.Code != http.StatusFound || root.Header().Get("Location") != "/debug/vars" {
		t.Fatalf("/ = %d -> %q", root.Code, root.Header().Get("Location"))
	}

	pprof := httptest.NewRecorder()
	srv.Handler.ServeHTTP(pprof, newSidecarFixtureRequest(t, http.MethodGet, "/debug/pprof/"))

	if pprof.Code != http.StatusOK {
		t.Fatalf("/debug/pprof/ = %d", pprof.Code)
	}
}

func TestRunMetricsServerReturnsOnListenFailureAndShutdown(t *testing.T) {
	// An invalid port fails immediately, in the foreground and in the
	// background wrapper alike.
	runMetricsServer(newMetricsServer("127.0.0.1:-1"))
	StartMetricsServer("127.0.0.1:-1")

	srv := newMetricsServer("127.0.0.1:0")
	done := make(chan struct{})

	go func() {
		defer close(done)

		runMetricsServer(srv)
	}()

	err := srv.Shutdown(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("metrics server did not stop after Shutdown")
	}
}
