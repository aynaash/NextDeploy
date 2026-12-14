package serverless

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aynaash/nextdeploy/v3/shared"
	"github.com/aynaash/nextdeploy/v3/shared/config"
	"github.com/aynaash/nextdeploy/v3/shared/nextcore"
)

const (
	defaultSmokeAttempts = 3
	defaultSmokeDelay    = 5 * time.Second
	defaultSmokeTimeout  = 10 * time.Second

	// maxSmokeStaticRoutes caps how many static routes are probed besides
	// the root, so the check stays fast and does not hammer the deployment.
	maxSmokeStaticRoutes = 3

	// maxSmokeExtraRoutes caps the provider-supplied routes probed on top.
	maxSmokeExtraRoutes = 5

	smokeUserAgent = "nextdeploy-smoke/1.0"
)

var (
	errSmokeVerifyFailed = errors.New("smoke verify failed")
	// errSmokeServerErrors fails a deploy whatever FailOnError says: a probe
	// that still answers 5xx after its retries means the new version is live
	// and broken.
	errSmokeServerErrors = errors.New("the deployed app answers with server errors")
)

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
	// FailOnError makes the smoke check fail the deploy on any unhealthy
	// probe. Default false: a 4xx or a network error only warns (deploys
	// sometimes race with CF caching and DNS). A 5xx that outlasts the
	// retries fails the deploy either way.
	FailOnError bool
	// BaseURL overrides cfg.App.Domain.Name (e.g. a resolved preview
	// *.workers.dev URL for non-production deploys).
	BaseURL string
	// ExtraPaths are more routes to GET after the static ones, up to
	// maxSmokeExtraRoutes: on Cloudflare, pages without dynamic segments
	// whose server code loads a stubbed Node built-in. They are probed
	// like every other route.
	ExtraPaths []string
}

func defaultSmokeOpts() SmokeOpts {
	return SmokeOpts{
		MaxAttempts: defaultSmokeAttempts,
		Delay:       defaultSmokeDelay,
		Timeout:     defaultSmokeTimeout,
		FailOnError: false,
		BaseURL:     "",
		ExtraPaths:  nil,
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
// A probe still answering 5xx after its retries fails it with an error
// wrapping errSmokeServerErrors, which names the rollback command. Anything
// else unhealthy only warns, unless the operator opts into FailOnError; the
// returned error then wraps errSmokeVerifyFailed.
func SmokeVerify(
	ctx context.Context,
	log *shared.Logger,
	cfg *config.NextDeployConfig,
	meta *nextcore.NextCorePayload,
	opts SmokeOpts,
) (*SmokeResult, error) {
	opts = withSmokeDefaults(opts)
	result := &SmokeResult{Probed: nil, Passed: 0, Failed: 0}

	urls := smokeTargetsWithBase(cfg, meta, opts.BaseURL, opts.ExtraPaths)
	if len(urls) == 0 {
		log.Info("Smoke verify skipped — no domain configured and no routes to probe.")

		return result, nil
	}

	guard := newSmokeGuard(cfg)
	prober := &smokeProber{client: &http.Client{Timeout: opts.Timeout}, opts: opts, log: log}

	log.Info("Smoke verify: probing %d URL(s)...", len(urls))

	var serverErrors []string

	for _, target := range urls {
		healthy := func(code int) bool { return guard.healthy(code, target) }
		outcome := prober.probe(ctx, target, healthy)

		result.Probed = append(result.Probed, outcome)
		if healthy(outcome.StatusCode) {
			result.Passed++
		} else {
			result.Failed++
		}

		if outcome.StatusCode >= http.StatusInternalServerError {
			serverErrors = append(serverErrors, fmt.Sprintf("%s → %d", outcome.URL, outcome.StatusCode))
		}

		logProbeOutcome(log, &outcome, healthy(outcome.StatusCode))
	}

	log.Info("Smoke verify: %d passed, %d failed", result.Passed, result.Failed)

	if len(serverErrors) > 0 {
		return nil, fmt.Errorf("%w: %w: %d of %d probes still answered 5xx after %d attempt(s) each (%s). "+
			"The new version is live and failing; check `nextdeploy logs`, and roll back with `%s`",
			errSmokeVerifyFailed, errSmokeServerErrors, len(serverErrors), len(urls), opts.MaxAttempts,
			strings.Join(serverErrors, ", "), rollbackCommand(cfg))
	}

	if opts.FailOnError && result.Failed > 0 {
		return nil, fmt.Errorf("%w: %d of %d probes did not return healthy status",
			errSmokeVerifyFailed, result.Failed, len(urls))
	}

	return result, nil
}

// rollbackCommand is the command that rolls this environment back one step.
func rollbackCommand(cfg *config.NextDeployConfig) string {
	if isProductionEnv(cfg.App.Environment) {
		return "nextdeploy rollback"
	}

	return "nextdeploy rollback --environment " + strings.TrimSpace(cfg.App.Environment)
}

// smokeFailsDeploy reports whether a SmokeVerify error must fail the deploy:
// always for server errors, otherwise only under --verify.
func smokeFailsDeploy(err error, verify bool) bool {
	return err != nil && (verify || errors.Is(err, errSmokeServerErrors))
}

// logProbeOutcome prints one ✓/✗ line for a probed URL.
func logProbeOutcome(log *shared.Logger, outcome *ProbeOutcome, healthy bool) {
	switch {
	case healthy:
		log.Info("  ✓ %s → %d (%s, %d attempt(s))", outcome.URL, outcome.StatusCode,
			outcome.Duration.Round(time.Millisecond), outcome.Attempts)
	case outcome.Err != "":
		log.Warn("  ✗ %s failed after %d attempt(s): %s", outcome.URL, outcome.Attempts, outcome.Err)
	case outcome.StatusCode == http.StatusUnauthorized || outcome.StatusCode == http.StatusForbidden:
		log.Warn("  ✗ %s → %d after %d attempt(s), but protection does not guard this path",
			outcome.URL, outcome.StatusCode, outcome.Attempts)
	default:
		log.Warn("  ✗ %s → %d (non-2xx/3xx after %d attempt(s))", outcome.URL, outcome.StatusCode, outcome.Attempts)
	}
}

// isHealthyStatus reports whether code shows the application is live: 2xx and
// 3xx. A 401 / 403 counts only where NextDeploy's edge protection guards the
// probed path (smokeGuard.healthy); anywhere else it is the app failing.
func isHealthyStatus(code int) bool {
	return code >= http.StatusOK && code < http.StatusBadRequest
}

// smokeGuard knows which probed paths the edge protection answers with
// 401 / 403 (protection.auth.protected_paths minus its public paths, or any
// path under an IP allow / deny list).
type smokeGuard struct {
	ipRules   bool
	protected []string // nil: auth is off.
	public    []string
}

// alwaysPublicSmokePaths mirrors protection.alwaysPublicPaths: the guard
// never guards them.
func alwaysPublicSmokePaths() []string {
	return []string{"/_next/*", "/favicon.ico", "/robots.txt"}
}

func newSmokeGuard(cfg *config.NextDeployConfig) smokeGuard {
	guard := smokeGuard{ipRules: false, protected: nil, public: nil}
	if cfg == nil || cfg.Serverless == nil || cfg.Serverless.Cloudflare == nil {
		return guard
	}

	prot := cfg.Serverless.Cloudflare.Protection
	if prot == nil || !prot.Enabled {
		return guard
	}

	guard.ipRules = len(prot.Allow) > 0 || len(prot.Deny) > 0
	if prot.Auth == nil {
		return guard
	}

	guard.protected = prot.Auth.ProtectedPaths
	if len(guard.protected) == 0 {
		guard.protected = []string{"/*"}
	}

	login := prot.Auth.LoginPath
	if login == "" {
		login = "/login"
	}

	guard.public = append(append(alwaysPublicSmokePaths(), prot.PublicPaths...), login)

	return guard
}

// healthy judges one probe's status for the probed URL.
func (g smokeGuard) healthy(code int, target string) bool {
	if isHealthyStatus(code) {
		return true
	}

	if code != http.StatusUnauthorized && code != http.StatusForbidden {
		return false
	}

	return g.ipRules || g.guards(smokeURLPath(target))
}

// guards reports whether the auth guard protects path.
func (g smokeGuard) guards(path string) bool {
	if g.protected == nil {
		return false
	}

	return smokeMatchesAny(path, g.protected) && !smokeMatchesAny(path, g.public)
}

// smokeURLPath is the path of a probed URL ("/" when it has none).
func smokeURLPath(target string) string {
	parsed, err := url.Parse(target)
	if err != nil || parsed.Path == "" {
		return "/"
	}

	return parsed.Path
}

// smokeMatchesAny matches path against globs the way guard.mjs pathMatches
// does: "*" is any run of characters, and "/x/*" also matches "/x".
func smokeMatchesAny(path string, patterns []string) bool {
	for _, pattern := range patterns {
		if pattern == path || (strings.HasSuffix(pattern, "/*") && path == strings.TrimSuffix(pattern, "/*")) ||
			smokeGlob(path, pattern) {
			return true
		}
	}

	return false
}

// smokeGlob is guard.mjs globMatch: "*" matches any run, all else is literal.
func smokeGlob(subject, pattern string) bool {
	pIdx, sIdx, star, mark := 0, 0, -1, 0
	for sIdx < len(subject) {
		switch {
		case pIdx < len(pattern) && pattern[pIdx] == '*':
			star = pIdx
			pIdx++
			mark = sIdx
		case pIdx < len(pattern) && pattern[pIdx] == subject[sIdx]:
			pIdx++
			sIdx++
		case star != -1:
			pIdx = star + 1
			mark++
			sIdx = mark
		default:
			return false
		}
	}

	for pIdx < len(pattern) && pattern[pIdx] == '*' {
		pIdx++
	}

	return pIdx == len(pattern)
}

// smokeTargets builds the probe list. Prefers cfg.App.Domain.Name (root)
// plus up to 3 declared static routes. Kept small so we don't hammer
// the deployment or wait minutes for the check to complete.
func smokeTargets(cfg *config.NextDeployConfig, meta *nextcore.NextCorePayload) []string {
	return smokeTargetsWithBase(cfg, meta, "", nil)
}

func smokeTargetsWithBase(
	cfg *config.NextDeployConfig, meta *nextcore.NextCorePayload, baseOverride string, extraPaths []string,
) []string {
	base := smokeBaseURL(cfg, baseOverride)
	if base == "" {
		return nil
	}

	urls := []string{base + "/"}
	for _, path := range smokeStaticPaths(meta) {
		urls = append(urls, base+path)
	}

	extras := 0

	for _, path := range extraPaths {
		target := base + path
		if extras >= maxSmokeExtraRoutes || !strings.HasPrefix(path, "/") || isSkippableSmokeRoute(path) ||
			slices.Contains(urls, target) {
			continue
		}

		urls = append(urls, target)
		extras++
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

// smokeTriggerPath matches the cron and queue trigger routes as the
// Worker's isInternalTriggerPath does (shared/nextcompile/nextserver.go),
// on a lowercased path.
var smokeTriggerPath = regexp.MustCompile(`(^|/)api/cron/?$|(^|/)api/queue(/|$)`)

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

// isSkippableSmokeRoute excludes root (already probed first), Next.js
// internal/error routes (/_not-found, /_global-error, /_error, /404, /500)
// whose expected status codes are 404/500 rather than 2xx, and the cron and
// queue trigger routes, which the Worker answers 403 unless its own
// scheduled() / queue() handler calls them.
func isSkippableSmokeRoute(path string) bool {
	if path == "" || path == "/" {
		return true
	}

	if smokeTriggerPath.MatchString(strings.ToLower(path)) {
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
func (p *smokeProber) probe(ctx context.Context, target string, healthy func(int) bool) ProbeOutcome {
	out := ProbeOutcome{URL: target, StatusCode: 0, Duration: 0, Attempts: 0, Err: ""}
	start := time.Now()

	for attempt := 1; attempt <= p.opts.MaxAttempts; attempt++ {
		out.Attempts = attempt
		attemptStart := time.Now()

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, http.NoBody)
		if err != nil {
			out.Err = err.Error()

			break
		}

		req.Header.Set("User-Agent", smokeUserAgent)

		ok := p.send(req, &out, healthy)
		out.Duration = time.Since(attemptStart)

		if ok || attempt == p.opts.MaxAttempts {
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
func (p *smokeProber) send(req *http.Request, out *ProbeOutcome, healthy func(int) bool) bool {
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

	return healthy(resp.StatusCode)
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
