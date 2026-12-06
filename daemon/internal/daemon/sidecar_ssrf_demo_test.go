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

	"github.com/aynaash/nextdeploy/shared/nextcore"
)

func TestSSRFDemoServer(t *testing.T) {
	if os.Getenv("NEXTDEPLOY_SSRF_DEMO") != "1" {
		t.Skip("set NEXTDEPLOY_SSRF_DEMO=1 to run the filming server")
	}

	release := t.TempDir()
	if err := os.MkdirAll(filepath.Join(release, ".next"), 0o750); err != nil {
		t.Fatal(err)
	}
	// Stand-in for the Node.js server the sidecar falls back to.
	nodeListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	node := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "fallback: this request went to Node.js; Next.js's own image optimizer decides here", http.StatusNotImplemented)
	})}
	go func() { _ = node.Serve(nodeListener) }()

	defer node.Close()

	meta := sidecarTestMeta(".next")
	imageOptimization := true
	meta.GoSidecar.ImageOptimization = &imageOptimization
	meta.ImageConfig = &nextcore.ImageConfig{RemotePatterns: []nextcore.ImageRemotePattern{
		{Protocol: "https", Hostname: "images.example.com"},
		// Plays an allowed domain whose DNS record now points at a private
		// address. Go resolves every *.localhost name to 127.0.0.1.
		{Protocol: "http", Hostname: "metadata.localhost"},
	}}

	handler, err := NewSidecarHandler(release, "", filepath.Join(t.TempDir(), "cache"), nodeListener.Addr().(*net.TCPAddr).Port, meta)
	if err != nil {
		t.Fatal(err)
	}
	defer handler.Close()

	server := &http.Server{Addr: "127.0.0.1:8080", Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		err := server.ListenAndServe()
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintln(os.Stderr, err)
		}
	}()

	fmt.Println("real NextDeploy image sidecar on http://127.0.0.1:8080 (localhost only); Ctrl-C to stop")

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt)
	<-stop

	_ = server.Close()
}
