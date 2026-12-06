package serverless

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

const (
	defaultSmokeAttempts = 3
	defaultSmokeDelay    = 5 * time.Second
	defaultSmokeTimeout  = 10 * time.Second

	// maxSmokeStaticRoutes caps how many static routes are probed besides
	// the root, so the check stays fast and does not hammer the deployment.
	maxSmokeStaticRoutes = 3

	smokeUserAgent = "nextdeploy-smoke/1.0"
)

var errSmokeVerifyFailed = errors.New("smoke verify failed")

// SmokeOpts tunes the post-deploy smoke check. Defaults are correct for
// typical deploys; tighten via the caller when fronting a CI workflow.
type SmokeOpts struct {
	// MaxAttempts per URL. DNS + CF cache propagation can take a few
	// seconds; 3 attempts spaced by Delay covers cold paths.
	MaxAttempts int
	// Delay between attempts for a single URL.
	Delay time.Duration
	// Timeout per individual HTTP request.
	Timeout time.Duration
	// FailOnError makes the smoke check fail the deploy on any non-2xx.
	// Default false (warn-only) — deploys sometimes race with CF caching.
	FailOnError bool
	// BaseURL overrides cfg.App.Domain.Name (e.g. a resolved preview
	// *.workers.dev URL for non-production deploys).
	BaseURL string
}

func defaultSmokeOpts() SmokeOpts {
	return SmokeOpts{
		MaxAttempts: defaultSmokeAttempts,
		Delay:       defaultSmokeDelay,
		Timeout:     defaultSmokeTimeout,
		FailOnError: false,
		BaseURL:     "",
	}
}

// withSmokeDefaults fills in attempts, delay and timeout when the caller left
// MaxAttempts unset. An explicit MaxAttempts keeps Delay/Timeout as given.
func withSmokeDefaults(opts SmokeOpts) SmokeOpts {
	if opts.MaxAttempts != 0 {
		return opts
	}

	defaults := defaultSmokeOpts()

	opts.MaxAttempts = defaults.MaxAttempts
	if opts.Delay == 0 {
		opts.Delay = defaults.Delay
	}

	if opts.Timeout == 0 {
		opts.Timeout = defaults.Timeout
	}

	return opts
}

// SmokeResult is the summary a caller logs or surfaces in CI output.
type SmokeResult struct {
	Probed []ProbeOutcome
	Passed int
	Failed int
}

type ProbeOutcome struct {
	URL        string
	StatusCode int
	Duration   time.Duration
	Attempts   int
	Err        string
}

// SmokeVerify probes a set of URLs derived from the app config + route
// manifest after a deploy completes. It's load-bearing for "did the
// deploy actually work" — the rest of the pipeline only proves the
// upload succeeded, not that the Worker responds.
//
// Non-fatal by default. Operators opting into FailOnError make the
// deploy gate on this check; the returned error then wraps
// errSmokeVerifyFailed.
func SmokeVerify(
	ctx context.Context,
	log *shared.Logger,
	cfg *config.NextDeployConfig,
	meta *nextcore.NextCorePayload,
	opts SmokeOpts,
) (*SmokeResult, error) {
	opts = withSmokeDefaults(opts)
	result := &SmokeResult{Probed: nil, Passed: 0, Failed: 0}

	urls := smokeTargetsWithBase(cfg, meta, opts.BaseURL)
	if len(urls) == 0 {
		log.Info("Smoke verify skipped — no domain configured and no routes to probe.")

		return result, nil
	}

	prober := &smokeProber{client: &http.Client{Timeout: opts.Timeout}, opts: opts, log: log}

	log.Info("Smoke verify: probing %d URL(s)...", len(urls))

	for _, target := range urls {
		outcome := prober.probe(ctx, target)

		result.Probed = append(result.Probed, outcome)
		if isHealthyStatus(outcome.StatusCode) {
			result.Passed++
		} else {
			result.Failed++
		}

		logProbeOutcome(log, &outcome)
	}

	log.Info("Smoke verify: %d passed, %d failed", result.Passed, result.Failed)

	if opts.FailOnError && result.Failed > 0 {
		return nil, fmt.Errorf("%w: %d of %d probes did not return healthy status",
			errSmokeVerifyFailed, result.Failed, len(urls))
	}

	return result, nil
}

// logProbeOutcome prints one ✓/✗ line for a probed URL.
func logProbeOutcome(log *shared.Logger, outcome *ProbeOutcome) {
	switch {
	case isHealthyStatus(outcome.StatusCode):
		log.Info("  ✓ %s → %d (%s, %d attempt(s))", outcome.URL, outcome.StatusCode,
			outcome.Duration.Round(time.Millisecond), outcome.Attempts)
	case outcome.Err != "":
		log.Warn("  ✗ %s failed after %d attempt(s): %s", outcome.URL, outcome.Attempts, outcome.Err)
	default:
		log.Warn("  ✗ %s → %d (non-2xx/3xx after %d attempt(s))", outcome.URL, outcome.StatusCode, outcome.Attempts)
	}
}

// isHealthyStatus defines status codes indicating the application is live.
// 2xx and 3xx are healthy. 401 (Unauthorized) and 403 (Forbidden) also confirm
// that the Worker and edge auth middleware are active and protecting routes.
func isHealthyStatus(code int) bool {
	return (code >= http.StatusOK && code < http.StatusBadRequest) ||
		code == http.StatusUnauthorized || code == http.StatusForbidden
}

// smokeTargets builds the probe list. Prefers cfg.App.Domain.Name (root)
// plus up to 3 declared static routes. Kept small so we don't hammer
// the deployment or wait minutes for the check to complete.
func smokeTargets(cfg *config.NextDeployConfig, meta *nextcore.NextCorePayload) []string {
	return smokeTargetsWithBase(cfg, meta, "")
}

func smokeTargetsWithBase(cfg *config.NextDeployConfig, meta *nextcore.NextCorePayload, baseOverride string) []string {
	base := smokeBaseURL(cfg, baseOverride)
	if base == "" {
		return nil
	}

	urls := []string{base + "/"}
	for _, path := range smokeStaticPaths(meta) {
		urls = append(urls, base+path)
	}

	return urls
}

// isProductionEnv reports whether env names the production environment
// (an empty environment defaults to production).
func isProductionEnv(env string) bool {
	switch strings.ToLower(strings.TrimSpace(env)) {
	case "", defaultEnvironment, "prod":
		return true
	default:
		return false
	}
}

// smokeBaseURL resolves the URL to probe, without a trailing slash: the
// override when given, else app.domain — but only for production, so a
// preview deploy never probes the production domain. "" means nothing to probe.
func smokeBaseURL(cfg *config.NextDeployConfig, baseOverride string) string {
	domain := strings.TrimSpace(baseOverride)
	if domain == "" && isProductionEnv(cfg.App.Environment) {
		domain = strings.TrimSpace(cfg.App.Domain.Name)
	}

	if domain == "" {
		return ""
	}

	scheme := "https://"
	if strings.HasPrefix(domain, "http://") || strings.HasPrefix(domain, "https://") {
		scheme = ""
	}

	return strings.TrimSuffix(scheme+domain, "/")
}

// smokeStaticPaths picks up to maxSmokeStaticRoutes probe-worthy static routes.
func smokeStaticPaths(meta *nextcore.NextCorePayload) []string {
	if meta == nil {
		return nil
	}

	var paths []string

	for _, path := range meta.RouteInfo.StaticRoutes {
		if len(paths) >= maxSmokeStaticRoutes {
			break
		}

		if isSkippableSmokeRoute(path) {
			continue
		}

		paths = append(paths, path)
	}

	return paths
}

// isSkippableSmokeRoute excludes root (already probed first) and Next.js
// internal/error routes (/_not-found, /_global-error, /_error, /404, /500)
// whose expected status codes are 404/500 rather than 2xx.
func isSkippableSmokeRoute(path string) bool {
	if path == "" || path == "/" {
		return true
	}

	if strings.HasPrefix(path, "/_") {
		return true
	}

	switch path {
	case "/404", "/500":
		return true
	default:
		return false
	}
}

// smokeProber sends the smoke-check GETs.
type smokeProber struct {
	client *http.Client
	opts   SmokeOpts
	log    *shared.Logger
}

// probe does up to MaxAttempts GETs against url. Returns on first healthy
// status; exhausts attempts on persistent failure. If ctx is canceled while
// waiting between attempts it returns early with the last attempt's duration.
func (p *smokeProber) probe(ctx context.Context, url string) ProbeOutcome {
	out := ProbeOutcome{URL: url, StatusCode: 0, Duration: 0, Attempts: 0, Err: ""}
	start := time.Now()

	for attempt := 1; attempt <= p.opts.MaxAttempts; attempt++ {
		out.Attempts = attempt
		attemptStart := time.Now()

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
		if err != nil {
			out.Err = err.Error()

			break
		}

		req.Header.Set("User-Agent", smokeUserAgent)

		healthy := p.send(req, &out)
		out.Duration = time.Since(attemptStart)

		if healthy || attempt == p.opts.MaxAttempts {
			break
		}

		if !waitOrDone(ctx, p.opts.Delay) {
			return out
		}
	}

	out.Duration = time.Since(start)

	return out
}

// send performs one request and records its status (or transport error) in
// out. It reports whether the response status counts as healthy.
func (p *smokeProber) send(req *http.Request, out *ProbeOutcome) bool {
	resp, err := p.client.Do(req)
	if err != nil {
		out.Err = err.Error()

		return false
	}

	// The body is never read; a failed close only leaks the connection, so
	// it is logged rather than failing a probe that already has a status.
	closeErr := resp.Body.Close()
	if closeErr != nil {
		p.log.Warn("smoke probe %s: closing response body: %v", out.URL, closeErr)
	}

	out.StatusCode = resp.StatusCode
	out.Err = ""

	return isHealthyStatus(resp.StatusCode)
}

// waitOrDone sleeps for delay and reports true, or reports false as soon as
// ctx is done.
func waitOrDone(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
