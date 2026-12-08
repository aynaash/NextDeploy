package daemon

// Filming harness for the SSRF episode (demo/ssrf/README.md). It runs the REAL
// SidecarHandler on 127.0.0.1:8080 so `curl` can show refusals on camera.
// Skipped unless NEXTDEPLOY_SSRF_DEMO=1. Test-only: never part of a binary.

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

func TestSSRFDemoServer(t *testing.T) {
	if os.Getenv("NEXTDEPLOY_SSRF_DEMO") != "1" {
		t.Skip("set NEXTDEPLOY_SSRF_DEMO=1 to run the filming server")
	}

	release := t.TempDir()

	err := os.MkdirAll(filepath.Join(release, ".next"), 0o750)
	if err != nil {
		t.Fatal(err)
	}
	// Stand-in for the Node.js server the sidecar falls back to.
	var listenConfig net.ListenConfig

	nodeListener, err := listenConfig.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	nodeAddr, isTCP := nodeListener.Addr().(*net.TCPAddr)
	if !isTCP {
		t.Fatalf("node listener address %v is not TCP", nodeListener.Addr())
	}

	node := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "fallback: this request went to Node.js; Next.js's own image optimizer decides here", http.StatusNotImplemented)
	})}

	go serveSSRFDemo(func() error { return node.Serve(nodeListener) })

	defer closeSSRFDemoServer(t, node)

	meta := sidecarTestMeta(".next")
	imageOptimization := true
	meta.GoSidecar.ImageOptimization = &imageOptimization
	meta.ImageConfig = new(nextcore.ImageConfig)
	meta.ImageConfig.RemotePatterns = []nextcore.ImageRemotePattern{
		ssrfDemoPattern("https", "images.example.com"),
		// Plays an allowed domain whose DNS record now points at a private
		// address. Go resolves every *.localhost name to 127.0.0.1.
		ssrfDemoPattern("http", "metadata.localhost"),
	}

	handler, err := NewSidecarHandler(release, "", filepath.Join(t.TempDir(), "cache"), nodeAddr.Port, meta)
	if err != nil {
		t.Fatal(err)
	}
	defer handler.Close()

	server := &http.Server{Addr: "127.0.0.1:8080", Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	go serveSSRFDemo(server.ListenAndServe)

	fmt.Println("real NextDeploy image sidecar on http://127.0.0.1:8080 (localhost only); Ctrl-C to stop")

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt)
	<-stop

	closeSSRFDemoServer(t, server)
}

// ssrfDemoPattern is a remote image pattern matching any port, path and query.
func ssrfDemoPattern(protocol, hostname string) nextcore.ImageRemotePattern {
	return nextcore.ImageRemotePattern{
		Protocol:         protocol,
		Hostname:         hostname,
		Port:             "",
		PortConfigured:   false,
		Pathname:         "",
		Search:           "",
		SearchConfigured: false,
	}
}

// serveSSRFDemo runs a blocking serve call and reports any error other than
// the one a deliberate Close produces.
func serveSSRFDemo(serve func() error) {
	err := serve()
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintln(os.Stderr, err)
	}
}

// closeSSRFDemoServer closes a demo server, logging rather than failing on error.
func closeSSRFDemoServer(t *testing.T, server *http.Server) {
	t.Helper()

	err := server.Close()
	if err != nil {
		t.Logf("close demo server %s: %v", server.Addr, err)
	}
}
