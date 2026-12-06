package traffic

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// Verdict is the outcome of checking a crawler's claimed identity.
type Verdict int

const (
	VerdictUnknown  Verdict = iota // DNS failed/timed out — never treated as fake.
	VerdictVerified                // forward-confirmed reverse DNS matches the operator.
	VerdictFake                    // IP provably does not belong to the claimed operator.
)

// Verifier checks whether ip really belongs to bot's operator.
type Verifier interface {
	Verify(ctx context.Context, ip netip.Addr, bot *Bot) Verdict
}

// Resolver is the subset of *net.Resolver the DNS verifier uses.
type Resolver interface {
	LookupAddr(ctx context.Context, addr string) ([]string, error)
	LookupHost(ctx context.Context, host string) ([]string, error)
}

// DNSVerifier implements forward-confirmed reverse DNS, the verification
// method Google, Bing and Apple document for their crawlers:
//
//  1. reverse-resolve the IP (PTR) and require a name under the operator's
//     domain (e.g. crawl-66-249-66-1.googlebot.com);
//  2. resolve that name forward and require it to map back to the same IP.
//
// Step 2 matters: anyone can set a PTR record on their own IP block that
// claims to be googlebot.com, but they can't make googlebot.com resolve to it.
type DNSVerifier struct {
	Resolver Resolver
	Timeout  time.Duration

	mu    sync.Mutex
	cache map[string]Verdict
}

// NewDNSVerifier uses the system resolver with a 2s per-lookup timeout.
func NewDNSVerifier() *DNSVerifier {
	return &DNSVerifier{Resolver: net.DefaultResolver, Timeout: 2 * time.Second}
}

func (v *DNSVerifier) Verify(ctx context.Context, ip netip.Addr, bot *Bot) Verdict {
	if !bot.Verifiable() || !ip.IsValid() {
		return VerdictUnknown
	}

	key := ip.String() + "|" + bot.Operator

	v.mu.Lock()
	if v.cache == nil {
		v.cache = make(map[string]Verdict)
	}

	if got, ok := v.cache[key]; ok {
		v.mu.Unlock()

		return got
	}
	v.mu.Unlock()

	verdict := v.verify(ctx, ip, bot)

	v.mu.Lock()
	v.cache[key] = verdict
	v.mu.Unlock()

	return verdict
}

func (v *DNSVerifier) verify(ctx context.Context, ip netip.Addr, bot *Bot) Verdict {
	timeout := v.Timeout
	if timeout <= 0 {
		timeout = 2 * time.Second
	}

	rctx, cancel := context.WithTimeout(ctx, timeout)
	names, err := v.Resolver.LookupAddr(rctx, ip.String())

	cancel()

	if err != nil {
		if isNotFound(err) {
			// Real Google/Bing/Apple crawler IPs always have PTR records.
			return VerdictFake
		}

		return VerdictUnknown
	}

	sawTransientError := false

	for _, name := range names {
		host := strings.TrimSuffix(strings.ToLower(name), ".")
		if !hasAnySuffix(host, bot.RDNSSuffixes) {
			continue
		}

		fctx, fcancel := context.WithTimeout(ctx, timeout)
		addrs, ferr := v.Resolver.LookupHost(fctx, host)

		fcancel()

		if ferr != nil {
			if !isNotFound(ferr) {
				sawTransientError = true
			}

			continue
		}

		for _, a := range addrs {
			if pa, perr := netip.ParseAddr(a); perr == nil && pa.Unmap() == ip {
				return VerdictVerified
			}
		}
	}

	if sawTransientError {
		return VerdictUnknown
	}

	return VerdictFake
}

func hasAnySuffix(host string, suffixes []string) bool {
	for _, s := range suffixes {
		if strings.HasSuffix(host, s) {
			return true
		}
	}

	return false
}

func isNotFound(err error) bool {
	var dnsErr *net.DNSError

	return errors.As(err, &dnsErr) && dnsErr.IsNotFound
}
