package daemon

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/daemon/internal/wire"
	"github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

// Shape of the prerendered build the sidecar benchmarks index and serve.
const (
	benchRoutes   = 500
	benchHTMLSize = 24 << 10
	benchRSCSize  = 8 << 10
	benchSecret   = "bench-secret-0123456789abcdef"
)

// writeBenchRelease writes a release whose app router prerendered
// benchRoutes blog posts (HTML + RSC payload) and returns its dir and the
// metadata that lists them.
func writeBenchRelease(b *testing.B) (string, *nextcore.NextCorePayload) {
	b.Helper()

	release := b.TempDir()
	blogDir := filepath.Join(release, ".next", "server", "app", "blog")

	err := os.MkdirAll(blogDir, 0o750)
	if err != nil {
		b.Fatal(err)
	}

	meta := new(nextcore.NextCorePayload)
	meta.DistDir = ".next"
	meta.GoSidecar = new(config.GoSidecarConfig)
	meta.GoSidecar.Enabled = true
	meta.RouteInfo.SSGRoutes = make(map[string]string, benchRoutes)

	for i := range benchRoutes {
		name := fmt.Sprintf("post-%d", i)
		html := benchBody(fmt.Sprintf("<p>post %d</p>", i), benchHTMLSize)
		rsc := benchBody(`0:["$","p",null,{}]`+"\n", benchRSCSize)

		writeBenchFile(b, filepath.Join(blogDir, name+".html"), html)
		writeBenchFile(b, filepath.Join(blogDir, name+".rsc"), rsc)

		meta.RouteInfo.SSGRoutes["/blog/"+name] = "blog/" + name + ".html"
	}

	return release, meta
}

// benchBody repeats unit to exactly size bytes.
func benchBody(unit string, size int) string {
	return strings.Repeat(unit, size/len(unit)+1)[:size]
}

func writeBenchFile(b *testing.B, path, body string) {
	b.Helper()

	err := os.WriteFile(path, []byte(body), 0o600)
	if err != nil {
		b.Fatal(err)
	}
}

// newBenchSidecar builds a handler over the bench release. Node is a stub
// that fails the benchmark if a request that should be a hit reaches it.
func newBenchSidecar(b *testing.B, release string, meta *nextcore.NextCorePayload) *SidecarHandler {
	b.Helper()

	node := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		b.Errorf("unexpected Node request for %s", req.URL.Path)
		writer.WriteHeader(http.StatusInternalServerError)
	}))
	b.Cleanup(node.Close)

	addr, ok := node.Listener.Addr().(*net.TCPAddr)
	if !ok {
		b.Fatalf("Node stub address %v is not TCP", node.Listener.Addr())
	}

	handler, err := NewSidecarHandler(release, "", filepath.Join(b.TempDir(), "cache"), addr.Port, meta)
	if err != nil {
		b.Fatal(err)
	}

	handler.logger = log.New(io.Discard, "", 0)
	b.Cleanup(handler.Close)

	return handler
}

// BenchmarkSidecarPrerenderedHit measures the Go sidecar answering a
// prerendered page from memory, the path every cached page view takes
// instead of reaching Node. MB/s is response body bytes served.
func BenchmarkSidecarPrerenderedHit(b *testing.B) {
	release, meta := writeBenchRelease(b)
	handler := newBenchSidecar(b, release, meta)

	cases := []struct {
		name string
		rsc  string
		size int64
	}{
		{name: "html", rsc: "", size: benchHTMLSize},
		{name: "rsc", rsc: "1", size: benchRSCSize},
	}

	for _, testCase := range cases {
		b.Run(testCase.name, func(b *testing.B) {
			req := httptest.NewRequestWithContext(b.Context(), http.MethodGet, "/blog/post-250", http.NoBody)
			if testCase.rsc != "" {
				req = benchRSCNavigation(b, "/blog/post-250")
			}

			b.SetBytes(testCase.size)
			b.ReportAllocs()

			for b.Loop() {
				recorder := httptest.NewRecorder()
				handler.ServeHTTP(recorder, req)

				if recorder.Header().Get("X-Nextdeploy-Cache") != "HIT" {
					b.Fatalf("status %d, cache %q: want a HIT", recorder.Code, recorder.Header().Get("X-Nextdeploy-Cache"))
				}
			}
		})
	}
}

// benchRSCNavigation is the request the app router sends for a client-side
// navigation to target: the router headers, and ?_rsc= set to their hash,
// which the sidecar checks before it answers from its RSC cache (B-8). A
// bare `Rsc: 1` request, without _rsc, goes to Node as next start's would.
func benchRSCNavigation(b *testing.B, target string) *http.Request {
	b.Helper()

	header := http.Header{}
	header.Set(nextRSCHeader, "1")
	header.Set(nextRouterStateTreeHeader, rscTestStateTree)
	header.Set(nextURLHeader, "/")

	current, _, ok := expectedRSCUnionQuery(header)
	if !ok {
		b.Fatal("no expected _rsc for the bench headers")
	}

	req := httptest.NewRequestWithContext(b.Context(), http.MethodGet, target+"?_rsc="+current, http.NoBody)
	req.Header = header

	return req
}

// BenchmarkSidecarIndexPrerenderedRoutes measures building the prerender
// index on activation: every route's HTML, RSC payload and .meta is read
// into memory before the sidecar takes traffic.
func BenchmarkSidecarIndexPrerenderedRoutes(b *testing.B) {
	release, meta := writeBenchRelease(b)
	handler := newBenchSidecar(b, release, meta)

	b.SetBytes(int64(benchRoutes * (benchHTMLSize + benchRSCSize)))
	b.ReportAllocs()

	for b.Loop() {
		handler.routes = make(map[string]*cachedEntry, benchRoutes)
		handler.indexPrerenderedRoutes()

		if len(handler.routes) != benchRoutes {
			b.Fatalf("indexed %d routes, want %d", len(handler.routes), benchRoutes)
		}
	}
}

// benchSignedCommand is a signed ship-sized command on the wire, as the CLI
// sends it.
func benchSignedCommand(b *testing.B) []byte {
	b.Helper()

	cmd := wire.Command{
		Type: commandTypeStage,
		Args: map[string]any{
			"appName":   "shop-web",
			"releaseId": "1765000000-abc1234",
			"tarball":   "/home/deploy/.nextdeploy/uploads/shop-web-1765000000-abc1234.tar.gz",
			"metadata": map[string]any{
				"buildId":   "a1b2c3d4",
				"routes":    []any{"/", "/blog", "/blog/[slug]", "/api/health"},
				"distDir":   ".next",
				"port":      3000,
				"gosidecar": map[string]any{"enabled": true},
			},
		},
		Signature: "",
		Timestamp: 1765000000,
		Nonce:     "6f1c0f6e2b8a4d2e9c7b5a3f1e0d9c8b",
	}

	payload, err := commandSignaturePayload(cmd)
	if err != nil {
		b.Fatal(err)
	}

	mac := hmac.New(sha256.New, []byte(benchSecret))
	mac.Write(payload)
	cmd.Signature = hex.EncodeToString(mac.Sum(nil))

	raw, err := json.Marshal(cmd)
	if err != nil {
		b.Fatal(err)
	}

	return raw
}

// BenchmarkCommandWireRoundTrip measures what the daemon does with every
// CLI command before running it: decode the JSON envelope, rebuild the
// signed payload, check the HMAC, and encode the reply.
func BenchmarkCommandWireRoundTrip(b *testing.B) {
	raw := benchSignedCommand(b)

	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()

	var out bytes.Buffer

	for b.Loop() {
		var cmd wire.Command

		err := json.NewDecoder(bytes.NewReader(raw)).Decode(&cmd)
		if err != nil {
			b.Fatal(err)
		}

		payload, err := commandSignaturePayload(cmd)
		if err != nil || !VerifySignature(payload, cmd.Signature, benchSecret) {
			b.Fatalf("signature did not verify: %v", err)
		}

		out.Reset()

		err = json.NewEncoder(&out).Encode(wire.Response{Success: true, Message: "staged", Data: nil})
		if err != nil {
			b.Fatal(err)
		}
	}
}
