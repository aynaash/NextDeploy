package serverless

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/aynaash/nextdeploy/shared"
	"github.com/aynaash/nextdeploy/shared/config"
	"github.com/aynaash/nextdeploy/shared/nextcore"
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
	// FailOnError makes the smoke check fail the deploy on any non-2xx.
	// Default false (warn-only) — deploys sometimes race with CF caching.
	FailOnError bool
	// BaseURL overrides cfg.App.Domain.Name (e.g. a resolved preview
	// *.workers.dev URL for non-production deploys).
	BaseURL string
}

func defaultSmokeOpts() SmokeOpts {
	return SmokeOpts{
		MaxAttempts: 3,
		Delay:       5 * time.Second,
		Timeout:     10 * time.Second,
		FailOnError: false,
	}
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
// deploy gate on this check.
func SmokeVerify(
	ctx context.Context,
	log *shared.Logger,
	cfg *config.NextDeployConfig,
	meta *nextcore.NextCorePayload,
	opts SmokeOpts,
) (*SmokeResult, error) {
	if opts.MaxAttempts == 0 {
		defaults := defaultSmokeOpts()

		opts.MaxAttempts = defaults.MaxAttempts
		if opts.Delay == 0 {
			opts.Delay = defaults.Delay
		}

		if opts.Timeout == 0 {
			opts.Timeout = defaults.Timeout
		}
	}

	urls := smokeTargetsWithBase(cfg, meta, opts.BaseURL)
	if len(urls) == 0 {
		log.Info("Smoke verify skipped — no domain configured and no routes to probe.")

		return &SmokeResult{}, nil
	}

	client := &http.Client{Timeout: opts.Timeout}
	result := &SmokeResult{}

	log.Info("Smoke verify: probing %d URL(s)...", len(urls))

	for _, u := range urls {
		outcome := probeOnce(ctx, client, u, opts)

		result.Probed = append(result.Probed, outcome)
		if isHealthyStatus(outcome.StatusCode) {
			result.Passed++

			log.Info("  ✓ %s → %d (%s, %d attempt(s))", u, outcome.StatusCode, outcome.Duration.Round(time.Millisecond), outcome.Attempts)

			continue
		}

		result.Failed++

		if outcome.Err != "" {
			log.Warn("  ✗ %s failed after %d attempt(s): %s", u, outcome.Attempts, outcome.Err)
		} else {
			log.Warn("  ✗ %s → %d (non-2xx/3xx after %d attempt(s))", u, outcome.StatusCode, outcome.Attempts)
		}
	}

	log.Info("Smoke verify: %d passed, %d failed", result.Passed, result.Failed)

	if opts.FailOnError && result.Failed > 0 {
		return result, fmt.Errorf("smoke verify failed: %d of %d probes did not return healthy status", result.Failed, len(urls))
	}

	return result, nil
}

// isHealthyStatus defines status codes indicating the application is live.
// 2xx and 3xx are healthy. 401 (Unauthorized) and 403 (Forbidden) also confirm
// that the Worker and edge auth middleware are active and protecting routes.
func isHealthyStatus(code int) bool {
	return (code >= 200 && code < 400) || code == http.StatusUnauthorized || code == http.StatusForbidden
}

// smokeTargets builds the probe list. Prefers cfg.App.Domain.Name (root)
// plus up to 3 declared static routes. Kept small so we don't hammer
// the deployment or wait minutes for the check to complete.
func smokeTargets(cfg *config.NextDeployConfig, meta *nextcore.NextCorePayload) []string {
	return smokeTargetsWithBase(cfg, meta, "")
}

func smokeTargetsWithBase(cfg *config.NextDeployConfig, meta *nextcore.NextCorePayload, baseOverride string) []string {
	domain := strings.TrimSpace(baseOverride)
	if domain == "" {
		// Never fall back to production app.domain during non-production preview deploys.
		env := strings.ToLower(strings.TrimSpace(cfg.App.Environment))
		if env == "" || env == "production" || env == "prod" {
			domain = strings.TrimSpace(cfg.App.Domain.Name)
		}
	}

	if domain == "" {
		return nil
	}

	scheme := "https://"
	if strings.HasPrefix(domain, "http://") || strings.HasPrefix(domain, "https://") {
		scheme = ""
	}

	base := strings.TrimSuffix(scheme+domain, "/")

	urls := []string{base + "/"}

	if meta != nil {
		added := 0
		for _, path := range meta.RouteInfo.StaticRoutes {
			if added >= 3 {
				break
			}

			if isSkippableSmokeRoute(path) {
				continue
			}

			urls = append(urls, base+path)
			added++
		}
	}

	return urls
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
	}

	return false
}

// probeOnce does up to MaxAttempts GETs against url. Returns on first
// 2xx/3xx; exhausts attempts on persistent failure.
func probeOnce(ctx context.Context, client *http.Client, url string, opts SmokeOpts) ProbeOutcome {
	out := ProbeOutcome{URL: url}
	start := time.Now()

	for attempt := 1; attempt <= opts.MaxAttempts; attempt++ {
		out.Attempts = attempt
		attemptStart := time.Now()

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
		if err != nil {
			out.Err = err.Error()

			break
		}

		req.Header.Set("User-Agent", "nextdeploy-smoke/1.0")
		resp, err := client.Do(req)

		out.Duration = time.Since(attemptStart)
		if err != nil {
			out.Err = err.Error()

			if attempt < opts.MaxAttempts {
				select {
				case <-ctx.Done():
					return out
				case <-time.After(opts.Delay):
				}

				continue
			}

			break
		}

		_ = resp.Body.Close()
		out.StatusCode = resp.StatusCode
		out.Err = ""

		if isHealthyStatus(resp.StatusCode) {
			break
		}

		if attempt < opts.MaxAttempts {
			select {
			case <-ctx.Done():
				return out
			case <-time.After(opts.Delay):
			}
		}
	}

	out.Duration = time.Since(start)

	return out
}
