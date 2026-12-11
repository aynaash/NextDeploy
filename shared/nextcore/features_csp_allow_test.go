package nextcore

import (
	"strings"
	"testing"
)

// TestBuildCSPAllowingAddsSources: app.csp.allow sources join their
// directive once, next to what detection found.
func TestBuildCSPAllowingAddsSources(t *testing.T) {
	t.Parallel()

	features := DetectFeatures(nil)
	features.HasStripe = true

	got := BuildCSPAllowing(features, map[string][]string{
		"script-src":  {"https://plausible.io", "https://js.stripe.com"},
		"connect-src": {"wss://realtime.example"},
	})

	for _, want := range []string{
		"script-src 'self' 'unsafe-inline' https://js.stripe.com https://plausible.io;",
		"connect-src 'self' https://api.stripe.com wss://realtime.example;",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("BuildCSPAllowing = %q, want it to contain %q", got, want)
		}
	}

	if BuildCSPAllowing(features, nil) != BuildCSP(features) {
		t.Error("no allow list must give the plain BuildCSP policy")
	}
}

// TestBuildCSPAllowingWithoutFeatures: allow sources apply when nothing was
// detected too.
func TestBuildCSPAllowingWithoutFeatures(t *testing.T) {
	t.Parallel()

	got := BuildCSPAllowing(nil, map[string][]string{"frame-src": {"https://player.vimeo.com"}})
	if !strings.Contains(got, "frame-src 'self' https://player.vimeo.com;") {
		t.Errorf("BuildCSPAllowing(nil) = %q, want the frame-src source", got)
	}
}
