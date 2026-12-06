package daemon

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var errSocketEdgeAccept = errors.New("accept failed for good")

func TestSidecarManagerUpsertCannotStart(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(t *testing.T, release string)
		wantErr string
	}{
		{
			name: "release state directory is a file",
			setup: func(t *testing.T, release string) {
				t.Helper()
				mustWriteSidecarFixture(t, filepath.Join(release, nextdeployDir), []byte("x"))
			},
			wantErr: "create release sidecar state directory",
		},
		{
			name: "persisted port is taken",
			setup: func(t *testing.T, release string) {
				t.Helper()

				listener, port := listen(t)
				t.Cleanup(func() {
					closeErr := listener.Close()
					if closeErr != nil {
						t.Error(closeErr)
					}
				})

				mustMkdirSidecarFixture(t, filepath.Join(release, nextdeployDir))
				mustWriteSidecarFixture(t, filepath.Join(release, nextdeployDir, sidecarPortFile),
					[]byte(strconv.Itoa(port)+"\n"))
			},
			wantErr: "bind sidecar listener",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			manager := newSidecarManagerForTest(t)
			release := t.TempDir()
			mustMkdirSidecarFixture(t, filepath.Join(release, ".next"))

			test.setup(t, release)

			_, err := manager.Upsert("blocked", release, "", sidecarManagerTestNodePort, sidecarManagerTestMeta())
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("Upsert() = %v, want %q", err, test.wantErr)
			}

			if len(manager.instances) != 0 {
				t.Errorf("a sidecar that failed to start was recorded: %v", manager.instances)
			}
		})
	}
}

func TestManagedSidecarServeHTTPWithoutRouteTable(t *testing.T) {
	t.Parallel()

	instance := newManagedSidecar("app", "/release", 0, nil)

	recorder := httptest.NewRecorder()
	instance.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/page", http.NoBody))

	if recorder.Code != http.StatusServiceUnavailable || !strings.Contains(recorder.Body.String(), "sidecar initializing") {
		t.Errorf("no route table: %d %q", recorder.Code, recorder.Body.String())
	}

	recorder = httptest.NewRecorder()
	instance.ServeHTTP(recorder,
		httptest.NewRequestWithContext(t.Context(), http.MethodGet, sidecarHealthURI, http.NoBody))

	if recorder.Code != http.StatusOK {
		t.Errorf("health probe = %d, want 200 even before a route table exists", recorder.Code)
	}
}

// flakyListener fails Accept with a temporary net.Error, then with an error
// that is not a net.Error.
type flakyListener struct {
	net.Listener

	accepts atomic.Int32
}

func (l *flakyListener) Accept() (net.Conn, error) {
	if l.accepts.Add(1) == 1 {
		return nil, &net.OpError{Op: "accept", Net: "tcp", Source: nil, Addr: nil, Err: errSocketEdgeAccept}
	}

	return nil, errSocketEdgeAccept
}

func TestAcceptOnListenerRetriesNetErrorsOnly(t *testing.T) {
	t.Parallel()

	listener := new(flakyListener)
	server := NewSocketServer(newSocketFixtureConfig(""), newSocketFixtureHandler())
	done := make(chan struct{})

	go func() {
		defer close(done)

		server.acceptOnListener(listener, TransportTCP)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("accept loop kept running after a permanent error")
	}

	if got := listener.accepts.Load(); got != 2 {
		t.Errorf("Accept calls = %d, want a retry after the net.Error and a stop after the other error", got)
	}
}

// A host name is resolved and every address checked before any dial: a name
// that resolves to loopback is refused like a loopback literal.
func TestDialPublicImageHostRefusesNameResolvingToLoopback(t *testing.T) {
	t.Parallel()

	conn, err := dialPublicImageHost(t.Context(), "tcp", "localhost:80")
	if conn != nil || !errors.Is(err, errImageHostNonPublic) {
		t.Fatalf("dialPublicImageHost(localhost) = (%v, %v), want errImageHostNonPublic", conn, err)
	}
}
