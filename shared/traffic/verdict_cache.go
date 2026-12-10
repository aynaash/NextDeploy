package traffic

import "time"

// Defaults for DNSVerifier's verdict cache. `nextdeployd traffic --follow`
// runs for days, and every distinct client IP that claims to be a crawler
// adds an entry, so the cache needs both a cap and an expiry: the cap
// bounds memory, the TTL lets a verdict change when the operator's DNS does.
const (
	defaultVerdictCacheSize = 10_000
	defaultVerdictCacheTTL  = time.Hour
)

// verdictCache is a fixed-size LRU of verdicts whose entries expire after
// ttl. It is not safe for concurrent use; DNSVerifier guards it with mu.
//
// The recency list is intrusive and circular around a sentinel: head.next is
// the most recently used entry and head.prev the least.
type verdictCache struct {
	maxEntries int
	ttl        time.Duration
	now        func() time.Time
	head       verdictEntry
	items      map[string]*verdictEntry
}

type verdictEntry struct {
	key        string
	verdict    Verdict
	expires    time.Time
	prev, next *verdictEntry
}

func newVerdictCache(maxEntries int, ttl time.Duration, now func() time.Time) *verdictCache {
	cache := &verdictCache{
		maxEntries: maxEntries,
		ttl:        ttl,
		now:        now,
		head:       verdictEntry{key: "", verdict: VerdictUnknown, expires: time.Time{}, prev: nil, next: nil},
		items:      make(map[string]*verdictEntry),
	}
	cache.head.prev = &cache.head
	cache.head.next = &cache.head

	return cache
}

// get returns the live verdict for key. An expired entry is dropped and
// reported as a miss, so the caller re-resolves it.
func (c *verdictCache) get(key string) (Verdict, bool) {
	entry, ok := c.items[key]
	if !ok {
		return VerdictUnknown, false
	}

	if !c.now().Before(entry.expires) {
		c.remove(entry)

		return VerdictUnknown, false
	}

	c.unlink(entry)
	c.pushFront(entry)

	return entry.verdict, true
}

// put stores verdict for key and evicts the least recently used entry once
// the cache holds more than maxEntries.
func (c *verdictCache) put(key string, verdict Verdict) {
	expires := c.now().Add(c.ttl)

	if entry, ok := c.items[key]; ok {
		entry.verdict = verdict
		entry.expires = expires

		c.unlink(entry)
		c.pushFront(entry)

		return
	}

	entry := &verdictEntry{key: key, verdict: verdict, expires: expires, prev: nil, next: nil}
	c.items[key] = entry
	c.pushFront(entry)

	for len(c.items) > c.maxEntries {
		c.remove(c.head.prev)
	}
}

func (c *verdictCache) pushFront(entry *verdictEntry) {
	entry.prev = &c.head
	entry.next = c.head.next
	c.head.next.prev = entry
	c.head.next = entry
}

func (*verdictCache) unlink(entry *verdictEntry) {
	entry.prev.next = entry.next
	entry.next.prev = entry.prev
	entry.prev, entry.next = nil, nil
}

func (c *verdictCache) remove(entry *verdictEntry) {
	c.unlink(entry)
	delete(c.items, entry.key)
}

func (c *verdictCache) len() int { return len(c.items) }
