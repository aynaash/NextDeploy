package main

// These tests pin the fixes for the SSRF holes in the imgopt Lambda that were
// documented for the "How one image URL can leak your cloud keys" episode
// (docs/content/ssrf-image-video.md). Each test used to fail and was the proof
// of a hole; now each one guards against it coming back:
//
//  1. A hostname on the allowlist that RESOLVES to a private address is
//     refused at dial time (dialPublic), before any connection is made.
//  2. Textual forms of private hosts (bracketed IPv6, trailing-dot and
//     *.localhost names, carrier-grade NAT metadata) are refused early.
//  3. A slow-drip upstream is cut off by the client timeout instead of
//     holding the Lambda until its own 30s timeout.

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"sync/atomic"
	"testing"
	"time"
)

// internalServer stands in for something that must never be reachable from an
// image URL, such as the cloud metadata service. It counts every request that
// reaches it and answers with a tiny valid PNG so the decode step succeeds.
// With drip > 0 it sends the PNG one byte at a time, drip apart.
func internalServer(t *testing.T, drip time.Duration) (*httptest.Server, *atomic.Int64) {
	t.Helper()

	var hits atomic.Int64

	pixel := pngBytes(t, 1, 1)

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		hits.Add(1)
		writer.Header().Set(headerContentType, mimePNG)

		if drip == 0 {
			_, writeErr := writer.Write(pixel)
			if writeErr != nil {
				t.Errorf("write pixel: %v", writeErr)
			}

			return
		}

		dripBytes(req.Context(), writer, pixel, drip)
	}))
	t.Cleanup(server.Close)

	return server, &hits
}

// dripBytes writes body one byte at a time, pausing between bytes, until the
// body is sent or the client goes away.
func dripBytes(ctx context.Context, writer http.ResponseWriter, body []byte, drip time.Duration) {
	flusher, canFlush := writer.(http.Flusher)

	for _, octet := range body {
		select {
		case <-ctx.Done():
			return
		case <-time.After(drip):
		}

		_, writeErr := writer.Write([]byte{octet})
		if writeErr != nil {
			return // The client gave up, which is what the slow-drip test wants.
		}

		if canFlush {
			flusher.Flush()
		}
	}
}

func pngBytes(t *testing.T, width, height int) []byte {
	t.Helper()

	var buf bytes.Buffer

	err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, width, height)))
	if err != nil {
		t.Fatal(err)
	}

	return buf.Bytes()
}

// testConfig returns a config that allows exactly the given domains.
func testConfig(domains ...string) ImageOptConfig {
	return ImageOptConfig{
		AllowedDomains:         domains,
		RemotePatterns:         nil,
		LocalPatterns:          nil,
		DeviceSizes:            defaultDeviceSizes(),
		ImageSizes:             defaultImageSizes(),
		Qualities:              []int{defaultQuality},
		Formats:                nil,
		DangerouslyAllowSVG:    false,
		ContentSecurityPolicy:  "",
		ContentDispositionType: "",
	}
}

// staticResolver answers every lookup with the same addresses.
type staticResolver struct {
	addrs []string
	err   error
}

func (r staticResolver) LookupIPAddr(_ context.Context, _ string) ([]net.IPAddr, error) {
	if r.err != nil {
		return nil, r.err
	}

	out := make([]net.IPAddr, 0, len(r.addrs))
	for _, raw := range r.addrs {
		out = append(out, net.IPAddr{IP: net.ParseIP(raw), Zone: ""})
	}

	return out, nil
}

// dialTo returns a dialFunc that ignores the requested address and connects to
// target, so a test can point a public-looking name at an httptest server.
func dialTo(target string) dialFunc {
	return func(ctx context.Context, network, _ string) (net.Conn, error) {
		var dialer net.Dialer

		return dialer.DialContext(ctx, network, target)
	}
}

// publicResolverDial checks resolved addresses with the production rules
// (dialPublicVia) but then lands on target, as a real public origin would.
func publicResolverDial(resolver ipResolver, target string) dialFunc {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		return dialPublicVia(ctx, resolver, dialTo(target), network, address)
	}
}

func newTestOptimizer(cfg *ImageOptConfig, dial dialFunc, timeout time.Duration) *optimizer {
	opt := newOptimizer(cfg, "", nil)
	opt.client = newRemoteClient(&opt.cfg, dial, timeout)

	return opt
}

// Hole 1: an allow-listed name whose DNS answer is a private address must be
// refused before connecting. The resolver here plays an attacker's DNS record
// pointing images.example.com at loopback; the real dialer would then reach
// the internal server if the dial-time check were missing.
func TestSSRF_AllowedHostnameResolvingToPrivateIPIsRefused(t *testing.T) {
	server, hits := internalServer(t, 0)
	port := mustURL(t, server.URL).Port()
	cfg := testConfig("images.example.com")

	var realDialer net.Dialer

	resolver := staticResolver{addrs: []string{"127.0.0.1"}, err: nil}
	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		return dialPublicVia(ctx, resolver, realDialer.DialContext, network, address)
	}
	opt := newTestOptimizer(&cfg, dial, time.Second)

	_, _, err := opt.fetchImage(context.Background(), "http://images.example.com:"+port+"/latest/meta-data/")

	if got := hits.Load(); got != 0 {
		t.Fatalf("internal server received %d request(s); want 0 (fetch err=%v)", got, err)
	}

	if !errors.Is(err, errNonPublicAddress) {
		t.Fatalf("fetch err = %v, want errNonPublicAddress", err)
	}
}

// The *.localhost form of hole 1 is refused even earlier, by the textual
// check, and the production optimizer never connects either.
func TestSSRF_LocalhostSubdomainIsRefused(t *testing.T) {
	server, hits := internalServer(t, 0)
	port := mustURL(t, server.URL).Port()
	cfg := testConfig("metadata.localhost")
	opt := newOptimizer(&cfg, "", nil)

	_, _, err := opt.fetchImage(context.Background(), "http://metadata.localhost:"+port+"/latest/meta-data/")

	if got := hits.Load(); got != 0 {
		t.Fatalf("internal server received %d request(s); want 0 (fetch err=%v)", got, err)
	}

	if !errors.Is(err, errDomainNotPermitted) {
		t.Fatalf("fetch err = %v, want errDomainNotPermitted", err)
	}
}

// Control for hole 1: the same path with a public DNS answer does connect, so
// the refusal above is about the address, not a broken client.
func TestSSRF_AllowedHostnameResolvingToPublicIPIsFetched(t *testing.T) {
	server, hits := internalServer(t, 0)
	port := mustURL(t, server.URL).Port()
	resolver := staticResolver{addrs: []string{"93.184.216.34"}, err: nil}
	cfg := testConfig("images.example.com")
	opt := newTestOptimizer(&cfg, publicResolverDial(resolver, server.Listener.Addr().String()),
		time.Second)

	img, format, err := opt.fetchImage(context.Background(), "http://images.example.com:"+port+"/pixel.png")
	if err != nil {
		t.Fatalf("fetchImage: %v", err)
	}

	if format != formatPNG || img.Bounds().Dx() != 1 || hits.Load() != 1 {
		t.Fatalf("got format %q, width %d, hits %d; want png, 1, 1", format, img.Bounds().Dx(), hits.Load())
	}
}

// Hole 2: textual forms of private addresses the old isPrivateOrLocal missed.
func TestSSRF_PrivateHostFormsAreRefused(t *testing.T) {
	t.Parallel()

	cases := []struct {
		host string
		why  string
	}{
		{"[::1]", "IPv6 loopback without a port: SplitHostPort fails, brackets must still be stripped"},
		{"[::ffff:169.254.169.254]", "IPv4-mapped metadata address without a port"},
		{"[fd00:ec2::254]", "AWS IMDS IPv6 address without a port"},
		{"localhost.", "trailing-dot localhost resolves to 127.0.0.1"},
		{"metadata.localhost", "every *.localhost name resolves to loopback"},
		{"100.100.100.200", "Alibaba Cloud metadata, in 100.64.0.0/10 which net.IP.IsPrivate does not cover"},
	}
	for _, testCase := range cases {
		t.Run(testCase.host, func(t *testing.T) {
			t.Parallel()

			if !isPrivateOrLocal(testCase.host) {
				t.Errorf("isPrivateOrLocal(%q) = false, want true: %s", testCase.host, testCase.why)
			}
		})
	}
}

// Controls: forms imgopt refused before the fix too.
func TestSSRF_ControlsAlreadyRefused(t *testing.T) {
	t.Parallel()

	cfg := testConfig("allowed.com")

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
			t.Parallel()

			parsed := mustURL(t, raw)
			if cfg.allows(parsed.Host, parsed.Scheme) {
				t.Errorf("allows(%q) = true, want false", raw)
			}
		})
	}
}

// Hole 3: a slow-drip upstream is cut off by the client timeout. The upstream
// sends a ~70-byte PNG one byte every 50ms (about 3.5s); with a 300ms timeout
// the fetch must fail well inside a second.
func TestSSRF_SlowDripIsCutOffByClientTimeout(t *testing.T) {
	if testing.Short() {
		t.Skip("slow-drip test takes a few hundred milliseconds")
	}

	server, _ := internalServer(t, 50*time.Millisecond)
	port := mustURL(t, server.URL).Port()
	cfg := testConfig("slow.example.com")
	opt := newTestOptimizer(&cfg, dialTo(server.Listener.Addr().String()),
		300*time.Millisecond)

	start := time.Now()

	_, _, err := opt.fetchImage(context.Background(), "http://slow.example.com:"+port+"/drip.png")
	if err == nil {
		t.Fatal("fetchImage succeeded against a slow-drip body; want a timeout error")
	}

	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("fetchImage kept reading a slow-drip body for %s", elapsed.Round(100*time.Millisecond))
	}
}

// The production optimizer must carry the bounded timeout, not a zero one.
func TestNewOptimizer_UsesBoundedClient(t *testing.T) {
	t.Parallel()

	cfg := testConfig()
	opt := newOptimizer(&cfg, "bucket", nil)

	if opt.client.Timeout != remoteFetchTimeout {
		t.Fatalf("client timeout = %s, want %s", opt.client.Timeout, remoteFetchTimeout)
	}

	transport, ok := opt.client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport is %T, want *http.Transport", opt.client.Transport)
	}

	if transport.Proxy != nil {
		t.Fatal("remote client must not use an environment proxy: it would bypass the dial-time check")
	}
}

func TestDialPublicVia(t *testing.T) {
	t.Parallel()

	closed := closedAddress(t)

	cases := []struct {
		name     string
		address  string
		resolver staticResolver
		wantErr  error
	}{
		{"missing port", "example.com", staticResolver{addrs: nil, err: nil}, errInvalidAddress},
		{"lookup error", "example.com:80", staticResolver{addrs: nil, err: errFakeLookup}, errFakeLookup},
		{"no addresses", "example.com:80", staticResolver{addrs: nil, err: nil}, errNoAddresses},
		{
			"one private answer", "example.com:80",
			staticResolver{addrs: []string{"93.184.216.34", "10.0.0.1"}, err: nil},
			errNonPublicAddress,
		},
		{
			"metadata answer", "example.com:80",
			staticResolver{addrs: []string{"169.254.169.254"}, err: nil},
			errNonPublicAddress,
		},
		{"dial fails", "example.com:80", staticResolver{addrs: []string{"93.184.216.34"}, err: nil}, errConnectFailed},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			conn, err := dialPublicVia(context.Background(), testCase.resolver, dialTo(closed), "tcp", testCase.address)
			if conn != nil {
				t.Fatal("got a connection, want none")
			}

			if !errors.Is(err, testCase.wantErr) {
				t.Fatalf("err = %v, want %v", err, testCase.wantErr)
			}
		})
	}
}

func TestDialPublicVia_TriesEachCheckedAddress(t *testing.T) {
	t.Parallel()

	server, _ := internalServer(t, 0)

	var attempts []string

	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		attempts = append(attempts, address)
		if len(attempts) == 1 {
			return nil, errFakeDown
		}

		return dialTo(server.Listener.Addr().String())(ctx, network, address)
	}
	resolver := staticResolver{addrs: []string{"93.184.216.34", "2606:2800:220:1::"}, err: nil}

	conn, err := dialPublicVia(context.Background(), resolver, dial, "tcp", "example.com:443")
	if err != nil {
		t.Fatalf("dialPublicVia: %v", err)
	}

	closeErr := conn.Close()
	if closeErr != nil {
		t.Fatalf("close: %v", closeErr)
	}

	want := []string{"93.184.216.34:443", "[2606:2800:220:1::]:443"}
	if len(attempts) != len(want) || attempts[0] != want[0] || attempts[1] != want[1] {
		t.Fatalf("dialed %v, want %v", attempts, want)
	}
}

// dialPublic with the real resolver refuses localhost, which always resolves
// to loopback without touching the network.
func TestDialPublic_RefusesLocalhost(t *testing.T) {
	t.Parallel()

	conn, err := dialPublic(context.Background(), "tcp", "localhost:1")
	if conn != nil {
		t.Fatal("got a connection to localhost")
	}

	if !errors.Is(err, errNonPublicAddress) {
		t.Fatalf("err = %v, want errNonPublicAddress", err)
	}
}

func TestIsPublicIP(t *testing.T) {
	t.Parallel()

	cases := []struct {
		addr string
		want bool
	}{
		{"93.184.216.34", true},
		{"8.8.8.8", true},
		{"2606:4700:4700::1111", true},
		{"::ffff:93.184.216.34", true},
		{"127.0.0.1", false},
		{"10.1.2.3", false},
		{"172.16.0.1", false},
		{"192.168.0.1", false},
		{"169.254.169.254", false},
		{"100.100.100.200", false},
		{"0.1.2.3", false},
		{"0.0.0.0", false},
		{"192.0.2.1", false},
		{"198.18.0.1", false},
		{"240.0.0.1", false},
		{"224.0.0.1", false},
		{"::1", false},
		{"::", false},
		{"fe80::1", false},
		{"fd00:ec2::254", false},
		{"::ffff:169.254.169.254", false},
		{"2001:db8::1", false},
		{"2002::1", false},
		{"3fff::1", false},
		{"ff02::1", false},
		{"64:ff9b::1", false},
	}
	for _, testCase := range cases {
		t.Run(testCase.addr, func(t *testing.T) {
			t.Parallel()

			if got := isPublicIP(netip.MustParseAddr(testCase.addr)); got != testCase.want {
				t.Errorf("isPublicIP(%s) = %v, want %v", testCase.addr, got, testCase.want)
			}
		})
	}

	if isPublicIP(netip.Addr{}) {
		t.Error("the zero netip.Addr must not be public")
	}
}

func TestIsPrivateOrLocal(t *testing.T) {
	t.Parallel()

	cases := []struct {
		host string
		want bool
	}{
		{"localhost", true},
		{"LOCALHOST:8080", true},
		{"a.b.localhost.", true},
		{"127.0.0.1:3000", true},
		{"[::1]:80", true},
		{"::1", true},
		{"10.0.0.1", true},
		{"example.com", false},
		{"example.com:443", false},
		{"notlocalhost", false},
		{"93.184.216.34", false},
		{"[2606:4700:4700::1111]", false},
	}
	for _, testCase := range cases {
		t.Run(testCase.host, func(t *testing.T) {
			t.Parallel()

			if got := isPrivateOrLocal(testCase.host); got != testCase.want {
				t.Errorf("isPrivateOrLocal(%q) = %v, want %v", testCase.host, got, testCase.want)
			}
		})
	}
}

func TestHostWithoutPort(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"a.com":      "a.com",
		"a.com:80":   "a.com",
		"[::1]:80":   "::1",
		"[::1]":      "::1",
		"::1":        "::1",
		"10.0.0.1:1": "10.0.0.1",
	}
	for in, want := range cases {
		if got := hostWithoutPort(in); got != want {
			t.Errorf("hostWithoutPort(%q) = %q, want %q", in, got, want)
		}
	}
}

// closedAddress returns a loopback address nothing listens on, so dialing it
// fails fast with "connection refused".
func closedAddress(t *testing.T) string {
	t.Helper()

	var listenConfig net.ListenConfig

	listener, err := listenConfig.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	addr := listener.Addr().String()

	err = listener.Close()
	if err != nil {
		t.Fatal(err)
	}

	return addr
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()

	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}

	return parsed
}
