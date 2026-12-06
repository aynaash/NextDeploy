package cloudflare

import "fmt"

// cfListAutoPager is the part of a cloudflare-go auto-pager that the
// find-by-name helpers use. pagination.SinglePageAutoPager and
// pagination.V4PagePaginationArrayAutoPager both satisfy it, and tests can
// fake it without an HTTP server.
type cfListAutoPager[T any] interface {
	Next() bool
	Current() T
	Err() error
}

// findIDInCFListPager walks iter and returns the ID that match reports for the
// first matching item, or "" when nothing matches. A 404 from the list
// endpoint means "nothing exists yet", so it is not an error; every other
// transport or API failure is returned so callers never mistake an outage for
// "not found".
func findIDInCFListPager[T any](iter cfListAutoPager[T], match func(item T) (string, bool)) (string, error) {
	for iter.Next() {
		id, ok := match(iter.Current())
		if ok {
			return id, nil
		}
	}

	err := iter.Err()
	if err == nil || isCFNotFound(err) {
		return "", nil
	}

	return "", fmt.Errorf("page through results: %w", err)
}
