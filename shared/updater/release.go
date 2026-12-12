package updater

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/aynaash/nextdeploy/v2/shared"
)

const (
	apiTimeout          = 30 * time.Second
	tlsHandshakeTimeout = 10 * time.Second
	// maxRateLimitWait is the longest we will sleep for a GitHub rate-limit
	// reset before giving up with an error.
	maxRateLimitWait = 5 * time.Minute
	rateLimitHeader  = "X-Ratelimit-Reset"
)

// releaseAttempt is the outcome of one request to the releases API.
type releaseAttempt struct {
	release Release
	err     error         // why the attempt failed; nil on success or a rate-limit wait.
	wait    time.Duration // how long to wait before the next attempt.
	done    bool          // stop retrying and return release, err as-is.
}

// finishedAttempt ends the retry loop with release and err.
func finishedAttempt(release Release, err error) releaseAttempt {
	return releaseAttempt{release: release, err: err, wait: 0, done: true}
}

// retryAttempt asks the retry loop to try again after wait.
func retryAttempt(err error, wait time.Duration) releaseAttempt {
	return releaseAttempt{release: Release{TagName: "", HTMLURL: ""}, err: err, wait: wait, done: false}
}

// newAPIClient builds the client for the GitHub releases API. It honors
// HTTP(S)_PROXY like the download client does.
func newAPIClient() *http.Client {
	return &http.Client{
		Timeout: apiTimeout,
		Transport: &http.Transport{
			Proxy:               http.ProxyFromEnvironment,
			TLSHandshakeTimeout: tlsHandshakeTimeout,
		},
	}
}

// latestRelease fetches the latest release, retrying transient failures.
func (u *updater) latestRelease(ctx context.Context) (Release, error) {
	client := newAPIClient()

	var lastErr error

	for attempt := 1; attempt <= maxRetries; attempt++ {
		res := u.fetchReleaseOnce(ctx, client, attempt)
		if res.done {
			return res.release, res.err
		}

		if res.err != nil {
			lastErr = res.err
		}

		if res.wait > 0 {
			sleepErr := u.sleep(ctx, res.wait)
			if sleepErr != nil {
				lastErr = sleepErr

				break
			}
		}
	}

	return Release{}, newUpdateError(stageAPI, "failed to fetch latest release after retries", true, lastErr)
}

// backoff is the wait before retrying after a failed attempt; none after the last.
func (u *updater) backoff(attempt int) time.Duration {
	if attempt >= maxRetries {
		return 0
	}

	return u.retryDelay * time.Duration(attempt)
}

// fetchReleaseOnce performs one request to the releases API.
func (u *updater) fetchReleaseOnce(ctx context.Context, client *http.Client, attempt int) releaseAttempt {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.apiURL, http.NoBody)
	if err != nil {
		return retryAttempt(fmt.Errorf("failed to create request: %w", err), 0)
	}

	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "nextdeploy-updater/"+shared.Version)

	resp, err := client.Do(req)
	if err != nil {
		return retryAttempt(fmt.Errorf("request failed (attempt %d/%d): %w", attempt, maxRetries, err), u.backoff(attempt))
	}
	defer closeBestEffort(resp.Body)

	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
		return u.rateLimitAttempt(resp.Header.Get(rateLimitHeader), time.Now())
	}

	if resp.StatusCode != http.StatusOK {
		statusErr := &statusError{code: resp.StatusCode}

		return retryAttempt(fmt.Errorf("GitHub API (attempt %d/%d): %w", attempt, maxRetries, statusErr), u.backoff(attempt))
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return retryAttempt(fmt.Errorf("failed to read response: %w", err), 0)
	}

	release, err := parseReleaseBody(body)
	if err == nil {
		return finishedAttempt(release, nil)
	}

	// A missing tag is terminal — surface it instead of burning retries.
	if _, ok := errors.AsType[*UpdateError](err); ok {
		return finishedAttempt(Release{TagName: "", HTMLURL: ""}, err)
	}

	return retryAttempt(err, 0)
}

// rateLimitAttempt waits out a short rate limit, or fails for a long one.
func (u *updater) rateLimitAttempt(reset string, now time.Time) releaseAttempt {
	wait := rateLimitWait(reset, now)
	if wait > 0 {
		writef(u.errOut, "GitHub API rate limited. Waiting %v...\n", wait)

		return retryAttempt(nil, wait)
	}

	rateLimitErr := newUpdateError(stageAPI, "GitHub API rate limit exceeded", true, errRateLimited)

	return finishedAttempt(Release{TagName: "", HTMLURL: ""}, rateLimitErr)
}

// rateLimitWait returns how long until the X-RateLimit-Reset time in reset,
// or 0 when the header is missing, unparsable, past, or too far away.
func rateLimitWait(reset string, now time.Time) time.Duration {
	if reset == "" {
		return 0
	}

	resetAt, err := parseUnixTime(reset)
	if err != nil {
		return 0
	}

	wait := resetAt.Sub(now)
	if wait <= 0 || wait >= maxRateLimitWait {
		return 0
	}

	return wait
}

// parseReleaseBody turns a GitHub releases API response body into a Release.
// Split out of LatestRelease so the parse and the "no release tag" branch are
// testable without standing up the surrounding retry/HTTP loop.
//
// A malformed body returns a plain wrapped error (the caller retries); a
// well-formed body with no tag returns a non-recoverable *UpdateError, because
// retrying cannot conjure a tag that the API did not send.
func parseReleaseBody(body []byte) (Release, error) {
	var release Release

	err := json.Unmarshal(body, &release)
	if err != nil {
		return Release{}, fmt.Errorf("failed to parse GitHub response: %w", err)
	}

	if release.TagName == "" {
		return Release{}, newUpdateError(stageAPI, "no release tag found in GitHub response", false, nil)
	}

	return release, nil
}

// parseUnixTime parses GitHub's X-RateLimit-Reset header.
func parseUnixTime(s string) (time.Time, error) {
	var sec int64

	_, err := fmt.Sscanf(s, "%d", &sec)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse unix time %q: %w", s, err)
	}

	return time.Unix(sec, 0), nil
}

// checkTimeout bounds the background update check started by StartCheck.
const checkTimeout = 5 * time.Second

// Notice is an update check running in the background. The check never
// writes anything itself: its text is held until Print, so it cannot land in
// the middle of a command's output.
type Notice struct {
	result chan string
	cancel context.CancelFunc
}

// StartCheck starts checking GitHub for a release newer than current. Call
// Print on the result once the command's own output is done.
func StartCheck(current string) *Notice {
	return newUpdater().startCheck(context.Background(), current)
}

// startCheck runs updateNotice in a goroutine, bounded by checkTimeout. The
// copy it runs on discards the rate-limit message latestRelease would
// otherwise print to stderr mid-command.
func (u *updater) startCheck(ctx context.Context, current string) *Notice {
	checkCtx, cancel := context.WithTimeout(ctx, checkTimeout)
	notice := &Notice{result: make(chan string, 1), cancel: cancel}

	quiet := *u
	quiet.out = io.Discard
	quiet.errOut = io.Discard

	go func() { notice.result <- quiet.updateNotice(checkCtx, current) }()

	return notice
}

// Print waits up to wait for the check to finish, writes its notice to out if
// there is one, and stops the check. A check still running after wait is
// dropped. A nil Notice prints nothing.
func (n *Notice) Print(out io.Writer, wait time.Duration) {
	if n == nil {
		return
	}
	defer n.cancel()

	timer := time.NewTimer(wait)
	defer timer.Stop()

	select {
	case text := <-n.result:
		writef(out, "%s", text)
	case <-timer.C:
	}
}

// updateNotice returns the "update available" text when GitHub has a newer
// release than current, and "" otherwise. Errors are silent: this runs on
// every CLI start.
func (u *updater) updateNotice(ctx context.Context, current string) string {
	if current == "dev" || current == "" {
		return ""
	}

	latest, err := u.latestRelease(ctx)
	if err != nil || latest.TagName == "" || !isNewer(latest.TagName, current) {
		return ""
	}

	return fmt.Sprintf("\n  Update available: %s -> %s\n   Run: nextdeploy update\n   %s\n\n",
		current, latest.TagName, latest.HTMLURL)
}

// writef writes formatted output to w, ignoring terminal write errors.
func writef(w io.Writer, format string, args ...any) {
	_, err := fmt.Fprintf(w, format, args...)
	ignoreErr(err)
}
