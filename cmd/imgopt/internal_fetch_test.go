package main

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"testing"
)

// setAppOrigin sets APP_ORIGIN the way main does.
func setAppOrigin(t *testing.T, opt *optimizer, raw string) {
	t.Helper()

	origin, err := parseAppOrigin(raw)
	if err != nil {
		t.Fatal(err)
	}

	opt.appOrigin = origin
}

// internalOptimizer points an optimizer at appServer and returns the
// requests the app saw.
func internalOptimizer(t *testing.T) (opt *optimizer, seen *[]*http.Request) {
	t.Helper()

	seen = &[]*http.Request{}
	opt = nextConfigOptimizer(t)
	setAppOrigin(t, opt, appServer(t, seen).URL)

	return opt, seen
}

// Regression (CodeQL go/request-forgery): the internal image URL was built by
// concatenating APP_ORIGIN with the local path, so the request's host came
// from a string the viewer partly controls. Paths that could change the
// authority are refused before any request is made.
func TestFetchInternal_RefusesPathsThatCouldLeaveTheOrigin(t *testing.T) {
	t.Parallel()

	for _, raw := range []string{
		"//evil.com/x",
		`/\evil.com`,
		"/%2F%2Fevil.com",
		"@evil.com/x.png",
		"evil.com/x.png",
	} {
		t.Run(raw, func(t *testing.T) {
			t.Parallel()

			opt, seen := internalOptimizer(t)

			local, err := url.Parse(raw)
			if err != nil {
				t.Fatal(err)
			}

			img, err := opt.fetchInternal(context.Background(), local)
			if !errors.Is(err, errLocalPath) || img != nil {
				t.Fatalf("fetchInternal(%q) = %v, %v; want errLocalPath", raw, img, err)
			}

			if len(*seen) != 0 {
				t.Errorf("fetchInternal(%q) sent %d request(s); want none", raw, len(*seen))
			}
		})
	}
}

// An @ inside the path is only a path segment: the request still goes to the
// app's own host.
func TestFetchInternal_AtSignStaysInThePath(t *testing.T) {
	t.Parallel()

	opt, seen := internalOptimizer(t)

	local, err := url.Parse("/@evil.com/pub.png")
	if err != nil {
		t.Fatal(err)
	}

	_, err = opt.fetchInternal(context.Background(), local)
	if !errors.Is(err, errInternalStatus) {
		t.Fatalf("fetchInternal(/@evil.com/pub.png) error = %v; want the app's 404", err)
	}

	if len(*seen) != 1 || (*seen)[0].URL.Path != "/@evil.com/pub.png" {
		t.Fatalf("app saw %v; want one request for /@evil.com/pub.png", *seen)
	}
}

func TestFetchInternal_KeepsPathAndQuery(t *testing.T) {
	t.Parallel()

	opt, seen := internalOptimizer(t)

	local, err := url.Parse("/pub.png?v=2&x=a%20b")
	if err != nil {
		t.Fatal(err)
	}

	img, err := opt.fetchInternal(context.Background(), local)
	if err != nil {
		t.Fatal(err)
	}

	if len(img.data) == 0 || img.contentType != mimePNG {
		t.Errorf("image = %d bytes %q; want the PNG", len(img.data), img.contentType)
	}

	got := (*seen)[0].URL
	if got.Path != "/pub.png" || got.RawQuery != "v=2&x=a%20b" {
		t.Errorf("app saw %s; want /pub.png?v=2&x=a%%20b", got)
	}
}

func TestParseAppOrigin(t *testing.T) {
	t.Parallel()

	for raw, want := range map[string]string{
		"https://abc.lambda-url.us-east-1.on.aws/": "https://abc.lambda-url.us-east-1.on.aws",
		"https://app.example.com":                  "https://app.example.com",
		"http://127.0.0.1:8080":                    "http://127.0.0.1:8080",
	} {
		origin, err := parseAppOrigin(raw)
		if err != nil || origin.String() != want {
			t.Errorf("parseAppOrigin(%q) = %v, %v; want %s", raw, origin, err, want)
		}
	}

	for _, raw := range []string{
		"", "app.example.com", "ftp://app.example.com", "https://", "https:///x",
		"https://user:pass@app.example.com", "https://app.example.com/base",
		"https://app.example.com?x=1", "https://app.example.com/?", "https://app.example.com#f",
		"javascript:alert(1)", "https://app.example.com:bad",
	} {
		origin, err := parseAppOrigin(raw)
		if !errors.Is(err, errBadAppOrigin) || origin != nil {
			t.Errorf("parseAppOrigin(%q) = %v, %v; want errBadAppOrigin", raw, origin, err)
		}
	}
}

func TestFetchInternal_NoOrigin(t *testing.T) {
	t.Parallel()

	opt := nextConfigOptimizer(t)

	_, err := opt.fetchInternal(context.Background(), &url.URL{Path: "/pub.png"})
	if !errors.Is(err, errNoAppOrigin) {
		t.Errorf("fetchInternal without APP_ORIGIN = %v; want errNoAppOrigin", err)
	}
}
