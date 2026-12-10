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

// defaultLookupTimeout bounds each DNS lookup when DNSVerifier.Timeout is unset.
const defaultLookupTimeout = 2 * time.Second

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

	mu sync.Mutex
	// cache is a bounded LRU with a TTL, created on first use.
	cache *verdictCache
}

// NewDNSVerifier uses the system resolver with a 2s per-lookup timeout.
func NewDNSVerifier() *DNSVerifier {
	return &DNSVerifier{
		Resolver: net.DefaultResolver,
		Timeout:  defaultLookupTimeout,
		mu:       sync.Mutex{},
		cache:    nil,
	}
}

// Verify checks addr against bot's operator, caching the verdict per
// (IP, operator) pair for up to an hour, in a cache capped at 10,000 pairs.
func (v *DNSVerifier) Verify(ctx context.Context, addr netip.Addr, bot *Bot) Verdict {
	if !bot.Verifiable() || !addr.IsValid() {
		return VerdictUnknown
	}

	key := addr.String() + "|" + bot.Operator

	if got, ok := v.cached(key); ok {
		return got
	}

	verdict := v.forwardConfirmed(ctx, addr, bot)

	v.mu.Lock()
	v.cache.put(key, verdict)
	v.mu.Unlock()

	return verdict
}

// cached returns a previous verdict for key, creating the cache on first use.
func (v *DNSVerifier) cached(key string) (Verdict, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()

	if v.cache == nil {
		v.cache = newVerdictCache(defaultVerdictCacheSize, defaultVerdictCacheTTL, time.Now)
	}

	return v.cache.get(key)
}

func (v *DNSVerifier) lookupTimeout() time.Duration {
	if v.Timeout <= 0 {
		return defaultLookupTimeout
	}

	return v.Timeout
}

// forwardConfirmed runs the two-step PTR → A/AAAA check.
func (v *DNSVerifier) forwardConfirmed(ctx context.Context, addr netip.Addr, bot *Bot) Verdict {
	timeout := v.lookupTimeout()

	rctx, cancel := context.WithTimeout(ctx, timeout)
	names, err := v.Resolver.LookupAddr(rctx, addr.String())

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

		verdict := v.confirmHost(ctx, timeout, host, addr)
		if verdict == VerdictVerified {
			return VerdictVerified
		}

		if verdict == VerdictUnknown {
			sawTransientError = true
		}
	}

	if sawTransientError {
		return VerdictUnknown
	}

	return VerdictFake
}

// confirmHost resolves host forward: VerdictVerified if it maps back to
// addr, VerdictUnknown on a transient DNS error, VerdictFake otherwise.
func (v *DNSVerifier) confirmHost(ctx context.Context, timeout time.Duration, host string, addr netip.Addr) Verdict {
	fctx, cancel := context.WithTimeout(ctx, timeout)
	addrs, err := v.Resolver.LookupHost(fctx, host)

	cancel()

	if err != nil {
		if isNotFound(err) {
			return VerdictFake
		}

		return VerdictUnknown
	}

	for _, candidate := range addrs {
		parsed, perr := netip.ParseAddr(candidate)
		if perr == nil && parsed.Unmap() == addr {
			return VerdictVerified
		}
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
