package traffic

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"testing"
	"time"
)

var errTestBoom = errors.New("boom")

func googleBot() *Bot { return IdentifyBot(googlebotUA) }

func TestDNSVerifierVerdicts(t *testing.T) {
	res := newFakeResolver(
		map[string][]string{
			"66.249.66.1": {"crawl-66-249-66-1.googlebot.com."},
			"66.249.66.2": {"unrelated.example.net.", "crawl-66-249-66-2.GOOGLEBOT.com."},
			"66.249.66.3": {"crawl-66-249-66-3.googlebot.com."},
			"66.249.66.4": {"crawl-66-249-66-4.googlebot.com."},
			"66.249.66.5": {"crawl-66-249-66-5.googlebot.com."},
			"66.249.66.6": {"evil.example.net."},
		},
		map[string][]string{
			"crawl-66-249-66-1.googlebot.com": {"66.249.66.1"},
			"crawl-66-249-66-2.googlebot.com": {"garbage", "::ffff:66.249.66.2"},
			"crawl-66-249-66-4.googlebot.com": {"10.0.0.1"},
		},
		map[string]bool{
			"198.51.100.7":                    true,
			"crawl-66-249-66-5.googlebot.com": true,
		},
	)
	verifier := newTestVerifier(res)

	cases := []struct {
		name string
		ip   string
		want Verdict
	}{
		{"forward confirmed", "66.249.66.1", VerdictVerified},
		{"second PTR name, upper-case, v4-mapped A record", "66.249.66.2", VerdictVerified},
		{"forward lookup NXDOMAIN", "66.249.66.3", VerdictFake},
		{"forward lookup points elsewhere", "66.249.66.4", VerdictFake},
		{"forward lookup times out", "66.249.66.5", VerdictUnknown},
		{"PTR outside the operator domain", "66.249.66.6", VerdictFake},
		{"no PTR record", "45.9.20.1", VerdictFake},
		{"PTR lookup times out", "198.51.100.7", VerdictUnknown},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got := verifier.Verify(context.Background(), netip.MustParseAddr(testCase.ip), googleBot())
			if got != testCase.want {
				t.Errorf("Verify(%s) = %d, want %d", testCase.ip, got, testCase.want)
			}
		})
	}
}

func TestDNSVerifierCachesPerIPAndOperator(t *testing.T) {
	res := newFakeResolver(nil, nil, nil)
	verifier := newTestVerifier(res)
	addr := netip.MustParseAddr("45.9.20.1")

	for range 3 {
		if got := verifier.Verify(context.Background(), addr, googleBot()); got != VerdictFake {
			t.Fatalf("Verify = %d, want fake", got)
		}
	}

	if calls := res.callCount(); calls != 1 {
		t.Errorf("PTR lookups = %d, want 1 (cached)", calls)
	}

	bing := IdentifyBot("bingbot/2.0")
	verifier.Verify(context.Background(), addr, bing)

	if calls := res.callCount(); calls != 2 {
		t.Errorf("PTR lookups = %d, want 2 (new operator)", calls)
	}
}

func TestDNSVerifierSkipsUnverifiable(t *testing.T) {
	res := newFakeResolver(nil, nil, nil)
	verifier := newTestVerifier(res)

	cases := []struct {
		name string
		addr netip.Addr
		bot  *Bot
	}{
		{"nil bot", netip.MustParseAddr("1.2.3.4"), nil},
		{"bot without DNS verification", netip.MustParseAddr("1.2.3.4"), IdentifyBot("GPTBot/1.0")},
		{"invalid ip", netip.Addr{}, googleBot()},
	}
	for _, testCase := range cases {
		if got := verifier.Verify(context.Background(), testCase.addr, testCase.bot); got != VerdictUnknown {
			t.Errorf("%s: Verify = %d, want unknown", testCase.name, got)
		}
	}

	if calls := res.callCount(); calls != 0 {
		t.Errorf("resolver called %d times for unverifiable claims", calls)
	}
}

func TestNewDNSVerifierDefaults(t *testing.T) {
	verifier := NewDNSVerifier()
	if verifier.Resolver == nil || verifier.Timeout != defaultLookupTimeout {
		t.Errorf("NewDNSVerifier = %+v", verifier)
	}

	if got := newTestVerifier(nil).lookupTimeout(); got != defaultLookupTimeout {
		t.Errorf("zero timeout -> %v, want default", got)
	}

	custom := newTestVerifier(nil)
	custom.Timeout = time.Second

	if got := custom.lookupTimeout(); got != time.Second {
		t.Errorf("custom timeout -> %v", got)
	}
}

func TestIsNotFound(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nxdomain", &net.DNSError{Err: "no such host", Name: "x", IsNotFound: true}, true},
		{"wrapped nxdomain", fmt.Errorf("lookup: %w", &net.DNSError{Err: "no such host", Name: "x", IsNotFound: true}), true},
		{"timeout", &net.DNSError{Err: "timeout", Name: "x", IsTimeout: true}, false},
		{"other", errTestBoom, false},
	}
	for _, testCase := range cases {
		if got := isNotFound(testCase.err); got != testCase.want {
			t.Errorf("%s: isNotFound = %v, want %v", testCase.name, got, testCase.want)
		}
	}
}
