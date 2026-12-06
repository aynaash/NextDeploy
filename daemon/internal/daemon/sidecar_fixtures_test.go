package daemon

import (
	"bytes"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

// sidecarFixtureClientTimeout bounds every real HTTP call a sidecar test makes.
const sidecarFixtureClientTimeout = 5 * time.Second

// sidecarTestMeta is the smallest metadata that enables the Go sidecar with
// the index page prerendered. It is shared with other test files.
func sidecarTestMeta(distDir string) *nextcore.NextCorePayload {
	meta := new(nextcore.NextCorePayload)
	meta.DistDir = distDir
	meta.GoSidecar = new(config.GoSidecarConfig)
	meta.GoSidecar.Enabled = true
	meta.RouteInfo.SSGRoutes = map[string]string{"/": "index.html"}

	return meta
}

// newSidecarFixtureImageConfig returns an image config with only the given
// output formats set.
func newSidecarFixtureImageConfig(formats ...string) *nextcore.ImageConfig {
	cfg := new(nextcore.ImageConfig)
	cfg.Formats = formats

	return cfg
}

// newSidecarFixtureRemotePattern returns a remote image pattern with only the
// protocol, hostname and pathname set.
func newSidecarFixtureRemotePattern(protocol, hostname, pathname string) nextcore.ImageRemotePattern {
	var pattern nextcore.ImageRemotePattern

	pattern.Protocol = protocol
	pattern.Hostname = hostname
	pattern.Pathname = pathname

	return pattern
}

// synchronizedBuffer is a goroutine-safe log sink for tests.
type synchronizedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *synchronizedBuffer) Write(data []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	written, err := b.buf.Write(data)
	if err != nil {
		return written, fmt.Errorf("synchronized buffer write: %w", err)
	}

	return written, nil
}

func (b *synchronizedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

// testHTTPPort is the TCP port an httptest server listens on.
func testHTTPPort(t *testing.T, server *httptest.Server) int {
	t.Helper()

	parsed, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}

	port, err := strconv.Atoi(parsed.Port())
	if err != nil {
		t.Fatal(err)
	}

	return port
}

func mustMkdirSidecarFixture(t *testing.T, dir string) {
	t.Helper()

	err := os.MkdirAll(dir, 0o750)
	if err != nil {
		t.Fatal(err)
	}
}

func mustWriteSidecarFixture(t *testing.T, path string, data []byte) {
	t.Helper()

	err := os.WriteFile(path, data, 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

func mustParseSidecarFixtureURL(t *testing.T, raw string) *url.URL {
	t.Helper()

	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}

	return parsed
}

// newSidecarFixtureRequest builds a server-side request bound to the test's
// context.
func newSidecarFixtureRequest(t *testing.T, method, target string) *http.Request {
	t.Helper()

	return httptest.NewRequestWithContext(t.Context(), method, target, http.NoBody)
}

// writeSidecarFixtureBody writes body from an httptest handler, reporting
// (not aborting on) a write failure because it runs off the test goroutine.
func writeSidecarFixtureBody(t *testing.T, writer http.ResponseWriter, body string) {
	t.Helper()

	_, err := writer.Write([]byte(body))
	if err != nil {
		t.Errorf("write fixture response: %v", err)
	}
}

// getSidecarFixture performs a GET with a bounded client.
func getSidecarFixture(t *testing.T, target string) (*http.Response, error) {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}

	client := &http.Client{Timeout: sidecarFixtureClientTimeout}

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GET %s: %w", target, err)
	}

	return resp, nil
}

func closeSidecarFixtureBody(t *testing.T, resp *http.Response) {
	t.Helper()

	err := resp.Body.Close()
	if err != nil {
		t.Errorf("close response body: %v", err)
	}
}

// freeSidecarFixturePort reserves and releases a loopback port.
func freeSidecarFixturePort(t *testing.T) int {
	t.Helper()

	var listenConfig net.ListenConfig

	listener, err := listenConfig.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	addr, ok := listener.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("listener address %v is not TCP", listener.Addr())
	}

	err = listener.Close()
	if err != nil {
		t.Fatal(err)
	}

	return addr.Port
}
