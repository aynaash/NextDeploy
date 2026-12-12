package daemon

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestWaitForHealthyRefusesRedirectToLivePort: a broken candidate whose
// health path redirects to the live release's port must not pass on the live
// release's 200. The probe used to follow the redirect and activate it.
func TestWaitForHealthyRefusesRedirectToLivePort(t *testing.T) {
	t.Parallel()

	live := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(live.Close)

	candidate := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		http.Redirect(writer, req, live.URL+"/", http.StatusFound)
	}))
	t.Cleanup(candidate.Close)

	err := waitForHealthy(portOf(t, candidate), "/", 600*time.Millisecond)
	if err == nil {
		t.Fatal("a candidate redirecting to the live port was reported healthy")
	}
}

// TestWaitForHealthyRefusesRedirectToPublicURL: a redirect to the public URL
// (served by Caddy, so by the live release) is not healthy either.
func TestWaitForHealthyRefusesRedirectToPublicURL(t *testing.T) {
	t.Parallel()

	candidate := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		http.Redirect(writer, req, "https://example.invalid/", http.StatusMovedPermanently)
	}))
	t.Cleanup(candidate.Close)

	err := waitForHealthy(portOf(t, candidate), "/", 600*time.Millisecond)
	if err == nil {
		t.Fatal("a candidate redirecting off its own address was reported healthy")
	}
}

// TestWaitForHealthyFollowsRedirectOnCandidate: a redirect that stays on the
// candidate's own address (a locale redirect) is followed and judged.
func TestWaitForHealthyFollowsRedirectOnCandidate(t *testing.T) {
	t.Parallel()

	candidate := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/" {
			http.Redirect(writer, req, "/en", http.StatusTemporaryRedirect)
		}
	}))
	t.Cleanup(candidate.Close)

	err := waitForHealthy(portOf(t, candidate), "/", 2*time.Second)
	if err != nil {
		t.Fatalf("waitForHealthy = %v, want healthy after an on-candidate redirect", err)
	}
}
