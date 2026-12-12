package traffic

import (
	"context"
	"fmt"
	"net/netip"
	"testing"
	"time"
)

// fakeClock is a settable time source for cache expiry tests.
type fakeClock struct{ at time.Time }

func (c *fakeClock) now() time.Time { return c.at }

func TestVerdictCacheNeverExceedsItsCap(t *testing.T) {
	clock := &fakeClock{at: time.Unix(1_700_000_000, 0)}
	res := newFakeResolver(nil, nil, nil)
	verifier := newTestVerifier(res)
	verifier.cache = newVerdictCache(3, time.Hour, clock.now)

	for i := range 50 {
		addr := netip.MustParseAddr(fmt.Sprintf("45.9.20.%d", i+1))
		verifier.Verify(context.Background(), addr, googleBot())

		if got := verifier.cache.len(); got > 3 {
			t.Fatalf("after %d distinct IPs the cache holds %d entries, cap is 3", i+1, got)
		}
	}

	if calls := res.callCount(); calls != 50 {
		t.Errorf("PTR lookups = %d, want 50 (one per distinct IP)", calls)
	}
}

func TestVerdictCacheEvictsLeastRecentlyUsed(t *testing.T) {
	clock := &fakeClock{at: time.Unix(1_700_000_000, 0)}
	cache := newVerdictCache(2, time.Hour, clock.now)

	cache.put("a", VerdictVerified)
	cache.put("b", VerdictFake)

	// Reading a makes it the most recently used, so b is evicted next.
	if _, ok := cache.get("a"); !ok {
		t.Fatal("a missing before eviction")
	}

	cache.put("c", VerdictFake)

	if _, ok := cache.get("b"); ok {
		t.Error("b survived; the least recently used entry should have been evicted")
	}

	if got, ok := cache.get("a"); !ok || got != VerdictVerified {
		t.Errorf("a = %d, %v; want verified, kept", got, ok)
	}

	// Overwriting a key updates it in place; the cache does not grow.
	cache.put("a", VerdictFake)

	if got, _ := cache.get("a"); got != VerdictFake || cache.len() != 2 {
		t.Errorf("after overwrite a = %d, len = %d; want fake, 2", got, cache.len())
	}
}

func TestVerdictCacheExpiredEntryIsReResolved(t *testing.T) {
	clock := &fakeClock{at: time.Unix(1_700_000_000, 0)}
	res := newFakeResolver(nil, nil, nil)
	verifier := newTestVerifier(res)
	verifier.cache = newVerdictCache(10, 10*time.Minute, clock.now)
	addr := netip.MustParseAddr("45.9.20.1")

	verifier.Verify(context.Background(), addr, googleBot())

	clock.at = clock.at.Add(9 * time.Minute)

	verifier.Verify(context.Background(), addr, googleBot())

	if calls := res.callCount(); calls != 1 {
		t.Fatalf("PTR lookups within the TTL = %d, want 1 (cached)", calls)
	}

	clock.at = clock.at.Add(time.Minute)

	verifier.Verify(context.Background(), addr, googleBot())

	if calls := res.callCount(); calls != 2 {
		t.Errorf("PTR lookups after the TTL = %d, want 2 (re-resolved)", calls)
	}
}

func TestDNSVerifierDefaultCacheIsBounded(t *testing.T) {
	verifier := newTestVerifier(newFakeResolver(nil, nil, nil))
	verifier.Verify(context.Background(), netip.MustParseAddr("45.9.20.1"), googleBot())

	if verifier.cache.maxEntries != defaultVerdictCacheSize || verifier.cache.ttl != defaultVerdictCacheTTL {
		t.Errorf("default cache = %d entries / %v, want %d / %v",
			verifier.cache.maxEntries, verifier.cache.ttl, defaultVerdictCacheSize, defaultVerdictCacheTTL)
	}
}
