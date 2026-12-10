package health

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestProbeRefusesRedirectOffTarget: a candidate whose health path redirects
// to another address (the live release behind the proxy) is not healthy,
// even though that address answers 200.
func TestProbeRefusesRedirectOffTarget(t *testing.T) {
	t.Parallel()

	live := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(live.Close)

	candidate := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		http.Redirect(writer, req, live.URL+"/", http.StatusFound)
	}))
	t.Cleanup(candidate.Close)

	err := probe(t.Context(), newProbeClient(), candidate.URL+"/")
	if !errors.Is(err, ErrRedirectLeavesTarget) {
		t.Fatalf("probe = %v, want ErrRedirectLeavesTarget", err)
	}
}

// TestProbeFollowsRedirectOnTarget: a redirect that stays on the probed
// address (a locale or trailing-slash redirect) is followed.
func TestProbeFollowsRedirectOnTarget(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/" {
			http.Redirect(writer, req, "/en", http.StatusTemporaryRedirect)
		}
	}))
	t.Cleanup(server.Close)

	err := probe(t.Context(), newProbeClient(), server.URL+"/")
	if err != nil {
		t.Fatalf("probe = %v, want nil", err)
	}
}

// TestStayOnTarget covers the scheme, port and hop-limit checks directly.
func TestStayOnTarget(t *testing.T) {
	t.Parallel()

	origin := mustRequest(t, "http://127.0.0.1:3000/")

	tests := []struct {
		name    string
		next    string
		hops    int
		wantErr bool
	}{
		{name: "same address", next: "http://127.0.0.1:3000/en", hops: 1, wantErr: false},
		{name: "other port", next: "http://127.0.0.1:3001/", hops: 1, wantErr: true},
		{name: "other scheme", next: "https://127.0.0.1:3000/", hops: 1, wantErr: true},
		{name: "public host", next: "https://example.invalid/", hops: 1, wantErr: true},
		{name: "loop", next: "http://127.0.0.1:3000/", hops: maxSameHostRedirects, wantErr: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			via := make([]*http.Request, test.hops)
			for i := range via {
				via[i] = origin
			}

			err := StayOnTarget(mustRequest(t, test.next), via)
			if (err != nil) != test.wantErr {
				t.Errorf("StayOnTarget(%s) = %v, wantErr %v", test.next, err, test.wantErr)
			}
		})
	}

	err := StayOnTarget(origin, nil)
	if err != nil {
		t.Errorf("StayOnTarget with no prior hop = %v", err)
	}
}

func mustRequest(t *testing.T, target string) *http.Request {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}

	return req
}
