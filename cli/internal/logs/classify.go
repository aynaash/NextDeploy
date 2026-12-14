package logs

import (
	"errors"
	"fmt"
	"strings"

	"github.com/aynaash/nextdeploy/v3/shared/palette"
)

// Owner identifies which layer is responsible for an error.
type Owner string

// Fault owners a Diagnosis can name.
const (
	OwnerApp        Owner = "APP"
	OwnerNextDeploy Owner = "NEXTDEPLOY"
	OwnerPlatform   Owner = "PLATFORM"
	OwnerUnknown    Owner = "UNKNOWN"
)

const (
	// unknownOwnerLabel is the badge text for OwnerUnknown and any unrecognized owner.
	unknownOwnerLabel = "[UNKNOWN]"
	// detailPreviewMaxLen caps the one-line message preview produced by BestDetail.
	detailPreviewMaxLen = 140
	// crossMark is the "⨯" prefix Next.js puts on error log lines.
	crossMark = "⨯"
)

// HTTP status codes the classifier keys on.
const (
	statusTooManyRequests     = 429
	statusBadGateway          = 502
	statusServiceUnavailable  = 503
	statusGatewayTimeout      = 504
	statusClientErrorMin      = 400
	statusServerErrorMin      = 500
	nextRouterSegmentPrefetch = "next-router-segment-prefetch"
)

// errInvalidOwner is returned by ParseOwner for an unrecognized owner filter.
var errInvalidOwner = errors.New("invalid owner")

// ParseOwner parses a user-supplied owner filter string.
// An empty string means "no filter" and returns "" with nil error.
func ParseOwner(raw string) (Owner, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return "", nil
	case "app":
		return OwnerApp, nil
	case "nextdeploy", "nd":
		return OwnerNextDeploy, nil
	case "platform", "cf", "cloudflare":
		return OwnerPlatform, nil
	case "unknown":
		return OwnerUnknown, nil
	default:
		return "", fmt.Errorf("%w %q (expected: app, nextdeploy, platform, unknown)", errInvalidOwner, raw)
	}
}

// Diagnosis describes the classified fault owner, machine-readable code, and actionable hint.
type Diagnosis struct {
	Owner   Owner  `json:"owner"`
	Code    string `json:"code"`
	Summary string `json:"summary"`
	Hint    string `json:"hint"`
}

// Signal holds all available request/error signals used to classify a failure.
type Signal struct {
	Method     string
	Path       string
	URL        string
	Status     int
	Outcome    string
	Headers    map[string]string
	Messages   []string
	Exceptions []string
}

func (s *Signal) header(name string) string {
	return headerLookup(s.Headers, name)
}

// ownerLabel returns the uncolored badge text for o.
func ownerLabel(o Owner) string {
	switch o {
	case OwnerApp:
		return "[APP]"
	case OwnerNextDeploy:
		return "[NEXTDEPLOY]"
	case OwnerPlatform:
		return "[PLATFORM]"
	case OwnerUnknown:
		return unknownOwnerLabel
	default:
		// Any unrecognized owner renders as UNKNOWN.
		return ownerLabel(OwnerUnknown)
	}
}

// OwnerBadge returns a consistent ANSI-colored badge for terminal output.
func OwnerBadge(o Owner) string {
	label := ownerLabel(o)
	switch o {
	case OwnerApp:
		return palette.Amber.BoldFG() + label + palette.Reset()
	case OwnerNextDeploy:
		return palette.Error.BoldFG() + label + palette.Reset()
	case OwnerPlatform:
		return palette.Sand.BoldFG() + label + palette.Reset()
	case OwnerUnknown:
		return palette.Muted.Wrap(label)
	default:
		// Any unrecognized owner renders as UNKNOWN.
		return OwnerBadge(OwnerUnknown)
	}
}

// paddedOwnerBadge returns OwnerBadge(o) right-padded with spaces to a visible
// width of width columns. Padding is based on the label, not the escape codes,
// whose length varies between truecolor, 256-color and NO_COLOR output.
func paddedOwnerBadge(o Owner, width int) string {
	pad := max(width-len(ownerLabel(o)), 0)

	return OwnerBadge(o) + strings.Repeat(" ", pad)
}

// dedupItem is one candidate message for DedupeMessages: the trimmed original
// text plus its normalised form used for comparison.
type dedupItem struct {
	raw  string
	norm string
}

// DedupeMessages collapses Cloudflare's multi-fragment log bursts (e.g. request echo,
// bare "⨯", short stack, full stack) into distinct, non-redundant messages.
func DedupeMessages(msgs []string) []string {
	candidates := dedupCandidates(msgs)

	// Keep the longest/most informative version when one normalized message is a
	// prefix or suffix of another, preserving order of first appearance.
	kept := make([]dedupItem, 0, len(candidates))
	for _, candidate := range candidates {
		kept = mergeDedupItem(kept, candidate)
	}

	out := make([]string, len(kept))
	for i, k := range kept {
		out[i] = k.raw
	}

	return out
}

// dedupCandidates drops blank messages and request echoes. Echo lines are only
// returned when nothing else is left, so a request with no other log line
// still keeps one message.
func dedupCandidates(msgs []string) []dedupItem {
	var nonEcho, echoOnly []dedupItem

	for _, msg := range msgs {
		trimmed := strings.TrimSpace(msg)
		if trimmed == "" {
			continue
		}

		norm := normalizeForDedup(trimmed)
		if norm == "" {
			continue
		}

		item := dedupItem{raw: trimmed, norm: norm}
		if isRequestEchoMessage(norm) {
			echoOnly = append(echoOnly, item)

			continue
		}

		nonEcho = append(nonEcho, item)
	}

	if len(nonEcho) == 0 {
		return echoOnly
	}

	return nonEcho
}

// mergeDedupItem folds candidate into kept: an equal message keeps the longer
// raw text, a message contained in a kept one is dropped, a message that
// contains a kept one replaces it, and anything else is appended.
func mergeDedupItem(kept []dedupItem, candidate dedupItem) []dedupItem {
	for idx, existing := range kept {
		switch {
		case existing.norm == candidate.norm:
			if len(candidate.raw) > len(existing.raw) {
				kept[idx] = candidate
			}

			return kept
		case strings.Contains(existing.norm, candidate.norm):
			return kept
		case strings.Contains(candidate.norm, existing.norm):
			kept[idx] = candidate

			return kept
		}
	}

	return append(kept, candidate)
}

// BestDetail extracts a concise single-line preview from deduplicated messages.
func BestDetail(msgs []string) string {
	deduped := DedupeMessages(msgs)
	if len(deduped) == 0 {
		return ""
	}

	for _, msg := range deduped {
		lines := strings.SplitSeq(msg, "\n")
		for ln := range lines {
			clean := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(ln), crossMark))
			if clean == "" {
				continue
			}

			return truncateOneLine(clean, detailPreviewMaxLen)
		}
	}

	return truncateOneLine(deduped[0], detailPreviewMaxLen)
}

func normalizeForDedup(msg string) string {
	msg = strings.TrimSpace(msg)
	msg = strings.TrimPrefix(msg, crossMark)

	return strings.TrimSpace(msg)
}

// isRequestEchoMessage reports whether msg is a single-line "METHOD http(s)://..."
// request echo that Cloudflare logs alongside the real error.
func isRequestEchoMessage(msg string) bool {
	if strings.Contains(msg, "\n") || !containsAny(msg, "http://", "https://") {
		return false
	}

	for _, method := range []string{"GET ", "POST ", "PUT ", "PATCH ", "DELETE ", "HEAD ", "OPTIONS "} {
		if strings.HasPrefix(msg, method) {
			return true
		}
	}

	return false
}

func truncateOneLine(text string, maxLen int) string {
	text = strings.ReplaceAll(text, "\r", "")

	text = strings.ReplaceAll(text, "\n", " | ")
	if len(text) > maxLen {
		return text[:maxLen] + "..."
	}

	return text
}

// classifyInput is the precomputed view of a Signal shared by every rule.
type classifyInput struct {
	sig          *Signal
	rawText      string
	lowerText    string
	lowerOutcome string
	appException bool
}

func newClassifyInput(sig *Signal) *classifyInput {
	allParts := make([]string, 0, len(sig.Messages)+len(sig.Exceptions))
	allParts = append(allParts, sig.Messages...)
	allParts = append(allParts, sig.Exceptions...)
	rawText := strings.Join(allParts, "\n")
	lowerText := strings.ToLower(rawText)

	return &classifyInput{
		sig:          sig,
		rawText:      rawText,
		lowerText:    lowerText,
		lowerOutcome: strings.ToLower(strings.TrimSpace(sig.Outcome)),
		appException: hasAppExceptionPattern(rawText, lowerText),
	}
}

// classifyRule returns a diagnosis and true when it recognizes the input.
type classifyRule func(input *classifyInput) (Diagnosis, bool)

// Classify determines whether a failure belongs to APP, NEXTDEPLOY, PLATFORM, or UNKNOWN.
// Rules run in priority order; the first match wins. sig is only read.
func Classify(sig *Signal) Diagnosis {
	input := newClassifyInput(sig)

	rules := [...]classifyRule{
		// Rule group A: Cloudflare / Platform limits & edge blocks.
		platformOutcomeRule,
		platformRateLimitRule,
		platformUpstreamTimeoutRule,
		// Rule group B: Explicit NextDeploy runtime / adapter errors.
		nextDeployCacheRule,
		nextDeployRuntimeRule,
		nextDeployGuardKVRule,
		nextDeployAdapterRule,
		nextDeployPolyfillRule,
		nextDeployVFSMissingRule,
		// Rule group C: Context.externalRequire during module evaluation.
		externalRequireRule,
		// Rule group D: Next.js 16 RSC segment prefetch failing in NextDeploy Worker.
		rscSegmentPrefetchRule,
		// Rule group E: Application code errors.
		appGetEnvRule,
		appReadonlyHeadersRule,
		appServerActionRule,
		appAfterCallbackRule,
		appFSReadMissingRule,
		appRuntimeExceptionRule,
		appRouteErrorRule,
		appHTTP4xxRule,
		// Rule group F: Fallback.
		rscRenderFallbackRule,
	}

	for _, rule := range rules {
		diag, ok := rule(input)
		if ok {
			return diag
		}
	}

	return Diagnosis{
		Owner:   OwnerUnknown,
		Code:    "unknown_error",
		Summary: "Unclassified server error",
		Hint:    "Run with --raw to inspect full logs, or add try/catch logging in your route.",
	}
}

// platformOutcomeRule maps Cloudflare Worker outcomes that signal a platform limit.
func platformOutcomeRule(input *classifyInput) (Diagnosis, bool) {
	switch input.lowerOutcome {
	case "exceededcpu":
		return Diagnosis{
			Owner:   OwnerPlatform,
			Code:    "platform_cpu_limit",
			Summary: "Worker exceeded Cloudflare CPU time limit",
			Hint:    "Optimize hot server paths or move heavy computation off the request path.",
		}, true
	case "exceededmemory":
		return Diagnosis{
			Owner:   OwnerPlatform,
			Code:    "platform_memory_limit",
			Summary: "Worker exceeded Cloudflare memory limit",
			Hint:    "Reduce in-memory bundle/payload size or stream large responses instead of buffering.",
		}, true
	case "exceededresources":
		return Diagnosis{
			Owner:   OwnerPlatform,
			Code:    "platform_resource_limit",
			Summary: "Worker exceeded Cloudflare runtime resource limits",
			Hint:    "Inspect worker CPU/memory usage and subrequest count.",
		}, true
	default:
		return platformLifecycleOutcome(input.lowerOutcome)
	}
}

// platformLifecycleOutcome maps startup, cancellation and stream outcomes.
func platformLifecycleOutcome(lowerOutcome string) (Diagnosis, bool) {
	switch lowerOutcome {
	case "scriptstartup":
		return Diagnosis{
			Owner:   OwnerPlatform,
			Code:    "platform_script_startup",
			Summary: "Worker failed Cloudflare script startup limits",
			Hint:    "Reduce top-level module initialization work and bundle size.",
		}, true
	case "canceled":
		return Diagnosis{
			Owner:   OwnerPlatform,
			Code:    "platform_canceled",
			Summary: "Request canceled before Worker completed",
			Hint:    "Client disconnected early or Cloudflare terminated an overdue request.",
		}, true
	case "responsestreamdisconnected":
		return Diagnosis{
			Owner:   OwnerPlatform,
			Code:    "platform_stream_disconnected",
			Summary: "Client disconnected during response stream",
			Hint:    "Usually benign client abort during streaming/SSR.",
		}, true
	default:
		return Diagnosis{Owner: "", Code: "", Summary: "", Hint: ""}, false
	}
}

func platformRateLimitRule(input *classifyInput) (Diagnosis, bool) {
	matched := input.sig.Status == statusTooManyRequests &&
		!containsAny(input.lowerText, "rate_limit kv", "kvbinding")

	return Diagnosis{
		Owner:   OwnerPlatform,
		Code:    "platform_rate_limited",
		Summary: "Request blocked by edge rate limiter (429)",
		Hint:    "Adjust rate_limit in nextdeploy.yml if this threshold is too low.",
	}, matched
}

func platformUpstreamTimeoutRule(input *classifyInput) (Diagnosis, bool) {
	status := input.sig.Status
	isGatewayStatus := status == statusBadGateway || status == statusServiceUnavailable ||
		status == statusGatewayTimeout

	matched := isGatewayStatus &&
		containsAny(input.lowerText, "timeout", "timed out", "upstream", "gateway", "network connection lost")

	return Diagnosis{
		Owner:   OwnerPlatform,
		Code:    "platform_upstream_timeout",
		Summary: fmt.Sprintf("Platform/upstream gateway failure (HTTP %d)", status),
		Hint:    "Check upstream API latency, external fetch timeouts, or Cloudflare transient errors.",
	}, matched
}

func nextDeployCacheRule(input *classifyInput) (Diagnosis, bool) {
	return Diagnosis{
		Owner:   OwnerNextDeploy,
		Code:    "nextdeploy_cache_r2",
		Summary: "NextDeploy R2 cache/ISR write failed",
		Hint:    "Verify ASSETS R2 binding permissions and bucket health.",
	}, containsAny(input.lowerText, "[nextcompile cachehandler", "[nextcompile isr write-back failed]")
}

func nextDeployRuntimeRule(input *classifyInput) (Diagnosis, bool) {
	return Diagnosis{
		Owner:   OwnerNextDeploy,
		Code:    "nextdeploy_runtime_error",
		Summary: "NextDeploy Worker runtime handler failed",
		Hint:    "Run with --raw to inspect the underlying stack; report if reproducible.",
	}, strings.Contains(input.lowerText, "[nextcompile ")
}

func nextDeployGuardKVRule(input *classifyInput) (Diagnosis, bool) {
	return Diagnosis{
		Owner:   OwnerNextDeploy,
		Code:    "nextdeploy_guard_kv",
		Summary: "NextDeploy edge guard KV binding error",
		Hint:    "Check the KV namespace binding name in nextdeploy.yml and Cloudflare KV quotas.",
	}, containsAny(input.lowerText, "rate_limit kvbinding", "rate_limit kv.get failed", "rate_limit kv.put failed")
}

func nextDeployAdapterRule(input *classifyInput) (Diagnosis, bool) {
	matched := containsAny(input.lowerText,
		"__nextdeployvfs", "__nextdeployloadmodule", "__nextdeploycachehandler",
		"vfs_fs_shim", "http_bridge", "nextserver_driver", "cf_cache_handler")

	return Diagnosis{
		Owner:   OwnerNextDeploy,
		Code:    "nextdeploy_adapter_internal",
		Summary: "NextDeploy Cloudflare adapter runtime error",
		Hint:    "Run with --raw to inspect the adapter stack and update/report NextDeploy CLI.",
	}, matched
}

func nextDeployPolyfillRule(input *classifyInput) (Diagnosis, bool) {
	matched := strings.Contains(input.lowerText, "[unenv]") &&
		strings.Contains(input.lowerText, "not implemented")

	return Diagnosis{
		Owner:   OwnerNextDeploy,
		Code:    "nextdeploy_node_polyfill",
		Summary: "Unimplemented Node.js API polyfill in Worker runtime",
		Hint:    "Raise compatibility_date in nextdeploy.yml or avoid this Node API on Workers.",
	}, matched
}

func nextDeployVFSMissingRule(input *classifyInput) (Diagnosis, bool) {
	matched := strings.Contains(input.lowerText, "enoent") &&
		containsAny(input.lowerText, ".next/", "build_id", "routes-manifest.json")

	return Diagnosis{
		Owner:   OwnerNextDeploy,
		Code:    "nextdeploy_vfs_missing",
		Summary: "Missing .next build file in NextDeploy virtual filesystem",
		Hint:    "Rebuild and redeploy; if it persists, file a NextDeploy bug.",
	}, matched
}

// externalRequireRule splits Context.externalRequire failures between a
// NextDeploy bundling bug (internal Next.js module) and an app import problem.
func externalRequireRule(input *classifyInput) (Diagnosis, bool) {
	if !strings.Contains(input.lowerText, "context.externalrequire") {
		return Diagnosis{Owner: "", Code: "", Summary: "", Hint: ""}, false
	}

	if containsAny(input.lowerText, "next/dist/", "__nextdeploy") {
		return Diagnosis{
			Owner:   OwnerNextDeploy,
			Code:    "nextdeploy_external_require",
			Summary: "NextDeploy bundle failed to resolve internal Next.js module",
			Hint:    "Rebuild with latest NextDeploy CLI or report bundle externalization bug.",
		}, true
	}

	return Diagnosis{
		Owner:   OwnerApp,
		Code:    "app_external_require",
		Summary: "Route failed to load a Node-only module on Workers (externalRequire)",
		Hint: "Check server imports on this route for Node-only deps " +
			"(fs, gray-matter, child_process, native addons), bundle data at build time, " +
			"or set compatibility_date >= 2025-09-15 (node:fs, node:os) in nextdeploy.yml: " +
			"`nextdeploy doctor --fix` sets the tested date.",
	}, true
}

func rscSegmentPrefetchRule(input *classifyInput) (Diagnosis, bool) {
	hasSegmentPrefetchHeader := input.sig.header(nextRouterSegmentPrefetch) != ""
	isRSCPrefetch := strings.Contains(input.sig.URL, "_rsc=") && input.sig.header("next-router-prefetch") == "1"
	failedRender := input.sig.Status >= statusServerErrorMin ||
		strings.Contains(input.rawText, "NextNodeServer.renderToResponseWithComponentsImpl")

	return Diagnosis{
		Owner:   OwnerNextDeploy,
		Code:    "nextdeploy_rsc_segment_prefetch",
		Summary: "Next.js RSC segment prefetch failed in NextDeploy Worker runtime",
		Hint: "Pre-rendered .segment.rsc files are not served from R2 for next-router-segment-prefetch " +
			"requests (NextDeploy runtime issue; normal page loads still work).",
	}, (hasSegmentPrefetchHeader || isRSCPrefetch) && failedRender && !input.appException
}

func appGetEnvRule(input *classifyInput) (Diagnosis, bool) {
	return Diagnosis{
		Owner:   OwnerApp,
		Code:    "app_getenv_outside_request",
		Summary: "App called getEnv() outside a request context",
		Hint:    "Call getEnv() inside a Server Component, Route Handler, Server Action, or proxy.ts request.",
	}, containsAny(input.lowerText, "cloudflare env not available", "getenv() must be called inside a request")
}

func appReadonlyHeadersRule(input *classifyInput) (Diagnosis, bool) {
	return Diagnosis{
		Owner:   OwnerApp,
		Code:    "app_readonly_headers",
		Summary: "App attempted to mutate read-only headers()",
		Hint:    "Set response headers on the NextResponse / Response object instead of mutating headers().",
	}, strings.Contains(input.lowerText, "headers() returns a read-only headers")
}

func appServerActionRule(input *classifyInput) (Diagnosis, bool) {
	return Diagnosis{
		Owner:   OwnerApp,
		Code:    "app_invalid_server_action",
		Summary: "Unsupported Content-Type sent to Server Action",
		Hint: "Ensure Server Action forms/requests use multipart/form-data, text/plain, " +
			"or application/x-www-form-urlencoded.",
	}, strings.Contains(input.lowerText, "unsupported content-type for server action")
}

func appAfterCallbackRule(input *classifyInput) (Diagnosis, bool) {
	return Diagnosis{
		Owner:   OwnerApp,
		Code:    "app_after_callback_error",
		Summary: "Background after() callback threw an error",
		Hint:    "Add try/catch error handling inside your next/server after() callback.",
	}, strings.Contains(input.lowerText, "after() threw:")
}

func appFSReadMissingRule(input *classifyInput) (Diagnosis, bool) {
	return Diagnosis{
		Owner:   OwnerApp,
		Code:    "app_fs_read_missing",
		Summary: "App tried to read a local file that does not exist on Workers",
		Hint:    "Cloudflare Workers have no local project filesystem — inline/prebuild data into JSON or store it in R2.",
	}, strings.Contains(input.lowerText, "enoent")
}

func appRuntimeExceptionRule(input *classifyInput) (Diagnosis, bool) {
	return Diagnosis{
		Owner:   OwnerApp,
		Code:    "app_runtime_exception",
		Summary: "Unhandled exception in application code",
		Hint:    "Inspect the failing route handler/component and add input/null guards or error handling.",
	}, input.appException
}

func appRouteErrorRule(input *classifyInput) (Diagnosis, bool) {
	return Diagnosis{
		Owner:   OwnerApp,
		Code:    "app_route_error",
		Summary: "Error originated in application route/component source",
		Hint:    "Inspect the referenced app/src/lib file and stack trace with --raw.",
	}, hasUserSourcePath(input.rawText)
}

func appHTTP4xxRule(input *classifyInput) (Diagnosis, bool) {
	status := input.sig.Status

	return Diagnosis{
		Owner:   OwnerApp,
		Code:    "app_http_4xx",
		Summary: fmt.Sprintf("Application returned HTTP %d", status),
		Hint:    "Check route matching, auth checks, or request validation in your app.",
	}, status >= statusClientErrorMin && status < statusServerErrorMin
}

func rscRenderFallbackRule(input *classifyInput) (Diagnosis, bool) {
	matched := input.sig.Status >= statusServerErrorMin &&
		strings.Contains(input.rawText, "NextNodeServer.") &&
		strings.Contains(input.sig.URL, "_rsc=") &&
		hasEmptyCrossError(input.sig.Messages)

	return Diagnosis{
		Owner:   OwnerNextDeploy,
		Code:    "nextdeploy_rsc_render_error",
		Summary: "Next.js RSC render failed inside NextDeploy Worker with no app error",
		Hint:    "Likely a missing R2 static/segment artifact or Next.js Worker shim gap; run with --raw to inspect.",
	}, matched
}

func containsAny(haystack string, needles ...string) bool {
	for _, n := range needles {
		if strings.Contains(haystack, n) {
			return true
		}
	}

	return false
}

func hasAppExceptionPattern(rawText, lowerText string) bool {
	for _, tok := range []string{
		jsTypeError,
		jsReferenceError,
		jsSyntaxError,
		jsRangeError,
		"URIError",
		"ZodError",
		"PrismaClient",
		"PostgresError",
		"D1_ERROR",
	} {
		if strings.Contains(rawText, tok) {
			return true
		}
	}

	return containsAny(lowerText,
		"cannot read properties of",
		"is not a function",
		"is not defined",
		"fetch failed",
		"econnrefused",
		"hydration",
	) || hasNonEmptyErrorColon(rawText)
}

func hasNonEmptyErrorColon(rawText string) bool {
	for line := range strings.SplitSeq(rawText, "\n") {
		trimmed := strings.TrimSpace(line)

		_, rest, found := strings.Cut(trimmed, "Error:")
		if found && strings.TrimSpace(rest) != "" {
			return true
		}
	}

	return false
}

func hasUserSourcePath(rawText string) bool {
	for line := range strings.SplitSeq(rawText, "\n") {
		if strings.Contains(line, "node_modules/") || strings.Contains(line, "next/dist/") {
			continue
		}

		if containsAny(line, "app/", "pages/", "src/", "lib/", "components/") {
			return true
		}
	}

	return false
}

func hasEmptyCrossError(msgs []string) bool {
	for _, msg := range msgs {
		trimmed := strings.TrimSpace(msg)
		if after, ok := strings.CutPrefix(trimmed, crossMark); ok {
			rest := strings.TrimSpace(after)
			if rest == "" || strings.HasPrefix(rest, "at ") {
				return true
			}
		}
	}

	return false
}
