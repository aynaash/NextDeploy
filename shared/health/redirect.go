package health

import (
	"errors"
	"fmt"
	"net/http"
)

// maxSameHostRedirects matches net/http's own default limit.
const maxSameHostRedirects = 10

var (
	// ErrRedirectLeavesTarget is returned by a probe whose answer redirects
	// away from the address being probed.
	ErrRedirectLeavesTarget = errors.New("health probe: redirect leaves the probed address")
	// errTooManyRedirects stops a redirect loop on the probed address.
	errTooManyRedirects = errors.New("health probe: too many redirects")
)

// StayOnTarget is an http.Client CheckRedirect that follows a redirect only
// while it stays on the scheme and host:port of the first request. Any other
// hop fails the request with ErrRedirectLeavesTarget.
//
// A health probe checks one process on one address. The default client
// follows every redirect: an app whose health path redirects to its public
// URL sent the probe through the proxy to whatever release was live, so the
// probe passed on the old release's answer.
func StayOnTarget(req *http.Request, via []*http.Request) error {
	if len(via) == 0 {
		return nil
	}

	origin := via[0].URL
	if req.URL.Scheme != origin.Scheme || req.URL.Host != origin.Host {
		return fmt.Errorf("%w: %s redirected to %s", ErrRedirectLeavesTarget, origin.Redacted(), req.URL.Redacted())
	}

	if len(via) >= maxSameHostRedirects {
		return fmt.Errorf("%w after %d hops from %s", errTooManyRedirects, len(via), origin.Redacted())
	}

	return nil
}
