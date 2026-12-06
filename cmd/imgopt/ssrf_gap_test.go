package main

// These tests document SSRF gaps in the imgopt Lambda's URL checks. They are
// EXPECTED TO FAIL until the gaps are fixed: each failure is the proof. They
// were written for the "How one image URL can leak your cloud keys" episode
// (docs/content/ssrf-image-video.md). Do not commit them as-is: they will turn
// CI red.

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"
)

// internalServer stands in for something that must never be reachable from an
// image URL, such as the cloud metadata service. It counts every request that
// reaches it and answers with a tiny valid PNG so the decode step succeeds.
func internalServer(t *testing.T, drip time.Duration) (*httptest.Server, *atomic.Int64) {
	t.Helper()

	var (
		hits  atomic.Int64
		pixel bytes.Buffer
	)
	err := png.Encode(&pixel, image.NewRGBA(image.Rect(0, 0, 1, 1)))
	if err != nil {
		t.Fatal(err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "image/png")

		if drip == 0 {
			_, _ = w.Write(pixel.Bytes())

			return
		}

		flusher, _ := w.(http.Flusher)

		for _, b := range pixel.Bytes() {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(drip):
			}

			_, _ = w.Write([]byte{b})

			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	t.Cleanup(server.Close)

	return server, &hits
}

func useImageConfig(t *testing.T, cfg ImageOptConfig) {
	t.Helper()

	previous := imageConfig
	imageConfig = cfg

	t.Cleanup(func() { imageConfig = previous })
}

// Gap 1: isPrivateOrLocal only looks at the text of the host. A hostname that
// is on the allowlist but RESOLVES to a private address is fetched. Go
// resolves every *.localhost name to loopback (RFC 6761), so
// metadata.localhost plays the part of a DNS record an attacker points at
// 169.254.169.254. Loopback stands in for link-local because a test cannot
// bind 169.254.169.254 without root; the code path is identical.
func TestSSRFGap_AllowedHostnameResolvingToPrivateIPIsFetched(t *testing.T) {
	server, hits := internalServer(t, 0)
	port := mustURL(t, server.URL).Port()
	useImageConfig(t, ImageOptConfig{AllowedDomains: []string{"metadata.localhost"}})

	_, _, err := fetchImage(context.Background(), "http://metadata.localhost:"+port+"/latest/meta-data/iam/security-credentials/demo")

	if got := hits.Load(); got != 0 {
		t.Fatalf("internal server received %d request(s); a hostname resolving to a private IP must be refused before connecting (fetch err=%v)", got, err)
	}
}

// Gap 2: textual forms of private addresses that isPrivateOrLocal misses.
func TestSSRFGap_PrivateHostFormsMissedByIsPrivateOrLocal(t *testing.T) {
	cases := []struct {
		host string
		why  string
	}{
		{"[::1]", "IPv6 loopback without a port: SplitHostPort fails, brackets stay, ParseIP returns nil"},
		{"[::ffff:169.254.169.254]", "IPv4-mapped metadata address without a port, same bracket bug"},
		{"[fd00:ec2::254]", "AWS IMDS IPv6 address without a port, same bracket bug"},
		{"localhost.", "trailing-dot localhost resolves to 127.0.0.1 but is not equal to \"localhost\""},
		{"metadata.localhost", "every *.localhost name resolves to loopback"},
		{"100.100.100.200", "Alibaba Cloud metadata, in 100.64.0.0/10 which net.IP.IsPrivate does not cover"},
	}
	for _, tc := range cases {
		t.Run(tc.host, func(t *testing.T) {
			if !isPrivateOrLocal(tc.host) {
				t.Errorf("isPrivateOrLocal(%q) = false, want true: %s", tc.host, tc.why)
			}
		})
	}
}

// Controls: forms imgopt already refuses. These pass today and show where the
// literal-IP check does work.
func TestSSRFGap_ControlsAlreadyRefused(t *testing.T) {
	useImageConfig(t, ImageOptConfig{AllowedDomains: []string{"allowed.com"}})

	for _, raw := range []string{
		"http://169.254.169.254/latest/meta-data/",
		"http://127.0.0.1:80/",
		"http://[::1]:80/",
		"http://LOCALHOST/",
		"http://allowed.com@169.254.169.254/", // userinfo trick: url.Parse puts the real host after @.
		"http://allowed.com.evil.example/",
		"http://2852039166/", // decimal 169.254.169.254: not on the allowlist, so refused.
		"file:///etc/passwd",
	} {
		t.Run(raw, func(t *testing.T) {
			parsed := mustURL(t, raw)
			if isAllowedDomain(parsed.Host, parsed.Scheme) {
				t.Errorf("isAllowedDomain allowed %q", raw)
			}
		})
	}
}

// Gap 3: fetchImage builds an http.Client with no Timeout and reads the body
// with no size limit, so a slow-drip upstream holds the Lambda until the
// Lambda's own 30s timeout. The upstream here sends a ~70-byte PNG one byte
// every 50ms (about 3.5s); a bounded fetch would give up well before that.
func TestSSRFGap_SlowDripIsOnlyBoundedByLambdaTimeout(t *testing.T) {
	if testing.Short() {
		t.Skip("slow-drip test takes a few seconds")
	}

	server, _ := internalServer(t, 50*time.Millisecond)
	port := mustURL(t, server.URL).Port()
	// Reuses gap 1 to reach the test server; the missing timeout is separate.
	useImageConfig(t, ImageOptConfig{AllowedDomains: []string{"slow.localhost"}})

	start := time.Now()
	_, _, _ = fetchImage(context.Background(), "http://slow.localhost:"+port+"/drip.png")

	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("fetchImage kept reading a slow-drip body for %s; it has no client timeout of its own", elapsed.Round(100*time.Millisecond))
	}
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()

	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}

	return parsed
}
