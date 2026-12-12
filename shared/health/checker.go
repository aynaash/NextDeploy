// Package health polls an HTTP endpoint until it reports healthy.
package health

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"
)

const (
	// pollInterval is the wait before each health probe.
	pollInterval = 1 * time.Second
	// probeTimeout bounds a single probe, so one hung request cannot use up
	// the whole check window.
	probeTimeout = 5 * time.Second
)

// CheckWithTimeout polls url once a second until it answers 200 OK, and
// reports whether that happened within timeout. Redirects are followed only
// while they stay on url's own scheme and host (StayOnTarget).
func CheckWithTimeout(url string, timeout time.Duration) bool {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	return pollUntilHealthy(ctx, newProbeClient(), url, pollInterval)
}

// newProbeClient is the client CheckWithTimeout probes with.
func newProbeClient() *http.Client {
	return &http.Client{Timeout: probeTimeout, CheckRedirect: StayOnTarget}
}

// pollUntilHealthy probes url every interval until it answers 200 OK (true)
// or ctx ends (false).
func pollUntilHealthy(ctx context.Context, client *http.Client, url string, interval time.Duration) bool {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
			if probe(ctx, client, url) == nil {
				return true
			}
		}
	}
}

// errUnhealthy reports a probe that got an answer other than 200 OK.
var errUnhealthy = errors.New("health probe: unexpected status")

// probe sends one GET to url and returns nil only for 200 OK. The response
// body is always closed so repeated probes do not leak connections.
func probe(ctx context.Context, client *http.Client, url string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return fmt.Errorf("build health request %s: %w", url, err)
	}

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("health probe %s: %w", url, err)
	}

	closeErr := resp.Body.Close()

	// A 200 is healthy even if closing its body fails; the close error only
	// adds detail to an unhealthy answer.
	if resp.StatusCode != http.StatusOK {
		return errors.Join(fmt.Errorf("%w %d from %s", errUnhealthy, resp.StatusCode, url), closeErr)
	}

	return nil
}
