package daemon

// SSRF checks for the Go image sidecar, written for the "How one image URL can
// leak your cloud keys" episode (docs/content/ssrf-image-video.md). All tests
// here pass. TestSidecarSSRFGap_ThisNetworkRange documented a hardening gap
// (0.0.0.0/8 counted as public) that isPublicImageIP now closes.

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

// The dialer resolves the hostname and refuses if any answer is not public.
// *.localhost always resolves to loopback in Go, so these stand in for an
// attacker's DNS record pointing an allowed-looking name at a private address.
func TestSidecarSSRFDialRefusesNamesAndFormsThatResolvePrivate(t *testing.T) {
	for _, address := range []string{
		"localhost:80",
		"localhost.:80",
		"metadata.localhost:80",
		"169.254.169.254:80",
		"[::ffff:169.254.169.254]:80", // IPv4-mapped: Unmap() turns it back into 169.254.169.254.
		"[fd00:ec2::254]:80",          // AWS IMDS over IPv6 (unique local).
		"[64:ff9b::a9fe:a9fe]:80",     // NAT64 form of 169.254.169.254: outside 2000::/3.
		"2852039166:80",               // decimal 169.254.169.254: macOS resolves it, Linux pure-Go says no such host; refused either way.
		"100.100.100.200:80",          // Alibaba Cloud metadata, inside 100.64.0.0/10.
	} {
		t.Run(address, func(t *testing.T) {
			conn, err := dialPublicImageHost(t.Context(), "tcp", address)
			if err == nil {
				closeErr := conn.Close()
				t.Fatalf("dialPublicImageHost(%q) connected; want refusal (close: %v)", address, closeErr)
			}

			t.Logf("refused: %v", err)
		})
	}
}

// 0.0.0.0/8 ("this network") is not unspecified (only 0.0.0.0 is), so it must
// be in the reserved list. Next.js's ipaddr.js check classes the whole /8 as
// "unspecified" too.
func TestSidecarSSRFGap_ThisNetworkRange(t *testing.T) {
	if isPublicImageIP(netip.MustParseAddr("0.1.2.3")) {
		t.Fatal("isPublicImageIP(0.1.2.3) = true; 0.0.0.0/8 is not a public range")
	}
}

// CheckRedirect refuses once len(via) reaches 5. via holds every request
// already made, so the client makes at most 5 requests: the original plus 4
// redirects.
func TestSidecarSSRFRedirectBudget(t *testing.T) {
	handler := ssrfTestHandler(t, "images.example.com", nil)

	next := newSidecarFixtureRequest(t, http.MethodGet, "https://images.example.com/a.jpg")

	via := func(n int) []*http.Request {
		reqs := make([]*http.Request, n)
		for i := range reqs {
			reqs[i] = next
		}

		return reqs
	}

	err := handler.imageClient.CheckRedirect(next, via(4))
	if err != nil {
		t.Fatalf("4th redirect refused: %v", err)
	}

	err = handler.imageClient.CheckRedirect(next, via(5))
	if err == nil {
		t.Fatal("5th redirect allowed; want refusal")
	}

	if handler.imageTransport.Proxy != nil {
		t.Fatal("image transport uses a proxy; the public-IP check would then inspect the proxy, not the image host")
	}
}

// End to end through ServeHTTP. The hostname is on the allowlist, so only the
// resolved-IP check stands between the request and loopback.
func TestSidecarSSRFAllowlistedHostResolvingToLoopbackIsRefused(t *testing.T) {
	var nodeHits atomic.Int64

	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		nodeHits.Add(1)
		w.WriteHeader(http.StatusTeapot)
	}))
	defer node.Close()

	handler := ssrfTestHandler(t, "metadata.localhost", node)

	target := "/_next/image?url=" + "http%3A%2F%2Fmetadata.localhost%2Flatest%2Fmeta-data%2F&w=640&q=75"

	jpegOnly := newSidecarFixtureRequest(t, http.MethodGet, target)
	jpegOnly.Header.Set("Accept", "image/jpeg")

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, jpegOnly)

	if rec.Code == http.StatusOK || !strings.Contains(rec.Body.String(), "non-public address") {
		t.Fatalf("Go path: status %d body %q; want refusal naming the non-public address", rec.Code, rec.Body.String())
	}

	if got := rec.Header().Get("X-Nextdeploy-Handler"); got != "go-image" {
		t.Fatalf("Go path handler = %q, want go-image", got)
	}

	// A browser-style Accept header (anything that accepts WebP) is handed to
	// Node before the URL is looked at. Next.js's own optimizer then decides.
	browser := newSidecarFixtureRequest(t, http.MethodGet, target)
	browser.Header.Set("Accept", "image/avif,image/webp,*/*")

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, browser)

	if got := rec.Header().Get("X-Nextdeploy-Fallback"); got != "image-format" || nodeHits.Load() != 1 {
		t.Fatalf("browser Accept: fallback %q, node hits %d; want image-format and 1", got, nodeHits.Load())
	}
}

func ssrfTestHandler(t *testing.T, allowedHost string, node *httptest.Server) *SidecarHandler {
	t.Helper()

	release := t.TempDir()
	mustMkdirSidecarFixture(t, filepath.Join(release, ".next"))

	if node == nil {
		node = httptest.NewServer(http.NotFoundHandler())
		t.Cleanup(node.Close)
	}

	meta := sidecarTestMeta(".next")
	imageOptimization := true
	meta.GoSidecar.ImageOptimization = &imageOptimization
	meta.ImageConfig = newSidecarFixtureImageConfig()
	meta.ImageConfig.RemotePatterns = []nextcore.ImageRemotePattern{
		newSidecarFixtureRemotePattern("", allowedHost, ""),
	}

	handler, err := NewSidecarHandler(release, "", filepath.Join(t.TempDir(), "cache"), testHTTPPort(t, node), meta)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(handler.Close)

	return handler
}

// Local branch: url=/... reads from public/. Each of these tries to read a
// file outside public/ and must be refused.
func TestSidecarSSRFLocalImagePathCannotEscapePublic(t *testing.T) {
	release := t.TempDir()

	public := filepath.Join(release, "public")
	mustMkdirSidecarFixture(t, public)

	secret := filepath.Join(release, "secret.env")
	mustWriteSidecarFixture(t, secret, []byte("AWS_SECRET_ACCESS_KEY=FAKE"))

	err := os.Symlink(secret, filepath.Join(public, "logo.png"))
	if err != nil {
		t.Fatal(err)
	}

	handler := new(SidecarHandler)
	handler.publicDir = public
	handler.meta = new(nextcore.NextCorePayload)

	for _, source := range []string{
		"/../secret.env",       // plain traversal: ".." segment check.
		"/%2e%2e/secret.env",   // percent-encoded dots: decoded before the check.
		"/..%2Fsecret.env",     // encoded slash: decoded before splitting.
		"/logo.png",            // symlink pointing outside public/: os.OpenRoot refuses to follow it.
		"//evil.example/x.png", // protocol-relative: not local, and no scheme so the remote branch refuses it
	} {
		t.Run(source, func(t *testing.T) {
			data, loadErr := handler.loadImageSource(t.Context(), source)
			if loadErr == nil {
				t.Fatalf("loadImageSource(%q) returned %d bytes; want refusal", source, len(data))
			}

			t.Logf("refused: %v", loadErr)
		})
	}
}
