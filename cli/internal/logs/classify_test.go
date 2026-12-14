package logs

import (
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestParseOwner(t *testing.T) {
	cases := []struct {
		in      string
		want    Owner
		wantErr bool
	}{
		{"", "", false},
		{"app", OwnerApp, false},
		{"APP", OwnerApp, false},
		{"  app  ", OwnerApp, false},
		{"nextdeploy", OwnerNextDeploy, false},
		{"nd", OwnerNextDeploy, false},
		{"platform", OwnerPlatform, false},
		{"cf", OwnerPlatform, false},
		{"cloudflare", OwnerPlatform, false},
		{"unknown", OwnerUnknown, false},
		{"bogus", "", true},
	}

	for _, testCase := range cases {
		got, err := ParseOwner(testCase.in)
		if (err != nil) != testCase.wantErr {
			t.Errorf("ParseOwner(%q) err = %v, wantErr %v", testCase.in, err, testCase.wantErr)

			continue
		}

		if got != testCase.want {
			t.Errorf("ParseOwner(%q) = %q, want %q", testCase.in, got, testCase.want)
		}
	}
}

func TestParseOwner_ErrorIsSentinelWithStableText(t *testing.T) {
	_, err := ParseOwner("bogus")
	if !errors.Is(err, errInvalidOwner) {
		t.Fatalf("ParseOwner error %v does not wrap errInvalidOwner", err)
	}

	want := `invalid owner "bogus" (expected: app, nextdeploy, platform, unknown)`
	if err.Error() != want {
		t.Errorf("ParseOwner error = %q, want %q", err.Error(), want)
	}
}

func TestOwnerLabelAndBadge(t *testing.T) {
	t.Setenv("NO_COLOR", "1")

	cases := []struct {
		owner Owner
		want  string
	}{
		{OwnerApp, "[APP]"},
		{OwnerNextDeploy, "[NEXTDEPLOY]"},
		{OwnerPlatform, "[PLATFORM]"},
		{OwnerUnknown, "[UNKNOWN]"},
		{Owner("SOMETHING_ELSE"), "[UNKNOWN]"},
		{Owner(""), "[UNKNOWN]"},
	}

	for _, testCase := range cases {
		t.Run(string(testCase.owner), func(t *testing.T) {
			if got := ownerLabel(testCase.owner); got != testCase.want {
				t.Errorf("ownerLabel(%q) = %q, want %q", testCase.owner, got, testCase.want)
			}

			if got := OwnerBadge(testCase.owner); got != testCase.want {
				t.Errorf("OwnerBadge(%q) = %q, want %q (NO_COLOR)", testCase.owner, got, testCase.want)
			}
		})
	}
}

func TestOwnerBadge_ColorWrapsLabel(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("FORCE_COLOR", "1")

	for _, owner := range []Owner{OwnerApp, OwnerNextDeploy, OwnerPlatform, OwnerUnknown, Owner("x")} {
		badge := OwnerBadge(owner)
		if !strings.Contains(badge, ownerLabel(owner)) || !strings.Contains(badge, "\033[") {
			t.Errorf("OwnerBadge(%q) = %q, want ANSI-wrapped label", owner, badge)
		}
	}
}

func TestPaddedOwnerBadge(t *testing.T) {
	t.Setenv("NO_COLOR", "1")

	if got := paddedOwnerBadge(OwnerApp, 12); got != "[APP]       " {
		t.Errorf("paddedOwnerBadge(APP, 12) = %q", got)
	}

	// A width smaller than the label never produces negative padding.
	if got := paddedOwnerBadge(OwnerNextDeploy, 3); got != "[NEXTDEPLOY]" {
		t.Errorf("paddedOwnerBadge(NEXTDEPLOY, 3) = %q", got)
	}
}

func TestDedupeMessages(t *testing.T) {
	msgs := []string{
		"GET https://nextdeploy.org/?_rsc=LJGu_tk5iPI2Zyzb",
		"⨯ \n    at worker.mjs:5804:5403",
		"⨯     at worker.mjs:5539:9298\n    at async $ (worker.mjs:5539:5737)\n    at async NextNodeServer.renderToResponseWithComponentsImpl (worker.mjs:5791:42997)",
		"    at worker.mjs:5539:9298\n    at async $ (worker.mjs:5539:5737)\n    at async NextNodeServer.renderToResponseWithComponentsImpl (worker.mjs:5791:42997)",
	}

	got := DedupeMessages(msgs)
	if len(got) != 2 {
		t.Fatalf("expected 2 deduped stack messages (echo dropped, duplicate stack collapsed), got %d: %#v", len(got), got)
	}

	if detail := BestDetail(msgs); detail == "" {
		t.Fatal("expected non-empty BestDetail")
	}

	// If only request echo exists, keep it rather than returning empty.
	echoOnly := DedupeMessages([]string{"GET https://nextdeploy.org/api/health"})
	if len(echoOnly) != 1 {
		t.Fatalf("expected echo-only fallback to preserve 1 entry, got %d", len(echoOnly))
	}
}

func TestDedupeMessages_MergeRules(t *testing.T) {
	cases := []struct {
		name string
		in   []string
		want []string
	}{
		{"nil", nil, []string{}},
		{"blank and bare cross dropped", []string{"", "   ", "⨯", " ⨯  "}, []string{}},
		{"equal norm keeps longer raw", []string{"boom", "⨯ boom"}, []string{"⨯ boom"}},
		{"equal norm keeps first when not longer", []string{"⨯ boom", "boom"}, []string{"⨯ boom"}},
		{"contained message dropped", []string{"TypeError: boom at x", "boom"}, []string{"TypeError: boom at x"}},
		{"containing message replaces", []string{"boom", "TypeError: boom at x"}, []string{"TypeError: boom at x"}},
		{"distinct messages keep order", []string{"alpha", "beta", "alpha"}, []string{"alpha", "beta"}},
		{"echo dropped when other messages exist", []string{"POST http://x/y", "real error"}, []string{"real error"}},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got := DedupeMessages(testCase.in)
			if strings.Join(got, "\x00") != strings.Join(testCase.want, "\x00") || len(got) != len(testCase.want) {
				t.Errorf("DedupeMessages(%q) = %q, want %q", testCase.in, got, testCase.want)
			}
		})
	}
}

func TestBestDetail(t *testing.T) {
	long := strings.Repeat("a", 200)

	cases := []struct {
		name string
		in   []string
		want string
	}{
		{"empty", nil, ""},
		{"first non-blank line without cross", []string{"⨯ \n   \n  TypeError: x\nmore"}, "TypeError: x"},
		{"long line truncated", []string{long}, strings.Repeat("a", 140) + "..."},
		{"exactly max not truncated", []string{strings.Repeat("b", 140)}, strings.Repeat("b", 140)},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := BestDetail(testCase.in); got != testCase.want {
				t.Errorf("BestDetail() = %q, want %q", got, testCase.want)
			}
		})
	}
}

func TestTruncateOneLine(t *testing.T) {
	cases := []struct {
		in     string
		maxLen int
		want   string
	}{
		{"a\r\nb\nc", 100, "a | b | c"},
		{"abcdef", 3, "abc..."},
		{"abc", 3, "abc"},
	}

	for _, testCase := range cases {
		if got := truncateOneLine(testCase.in, testCase.maxLen); got != testCase.want {
			t.Errorf("truncateOneLine(%q, %d) = %q, want %q", testCase.in, testCase.maxLen, got, testCase.want)
		}
	}
}

func TestIsRequestEchoMessage(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"GET https://x.org/", true},
		{"POST http://x.org/a", true},
		{"OPTIONS https://x.org", true},
		{"GET /relative", false},
		{"get https://x.org/", false},
		{"GET https://x.org/\nstack", false},
		{"TypeError at https://x.org", false},
		{"", false},
	}

	for _, testCase := range cases {
		if got := isRequestEchoMessage(testCase.in); got != testCase.want {
			t.Errorf("isRequestEchoMessage(%q) = %v, want %v", testCase.in, got, testCase.want)
		}
	}
}

func TestHasNonEmptyErrorColon(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"Error: boom", true},
		{"  TypeError: boom", true},
		{"line\nError:   \nok", false},
		{"Error:", false},
		{"no colon here", false},
	}

	for _, testCase := range cases {
		if got := hasNonEmptyErrorColon(testCase.in); got != testCase.want {
			t.Errorf("hasNonEmptyErrorColon(%q) = %v, want %v", testCase.in, got, testCase.want)
		}
	}
}

func TestHasUserSourcePath(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"at Page (app/page.tsx:1:2)", true},
		{"at x (src/lib/db.ts:3)", true},
		{"at y (components/Nav.tsx)", true},
		{"at z (node_modules/app/x.js)", false},
		{"at w (next/dist/server/app/x.js)", false},
		{"node_modules/foo\nat Page (pages/index.tsx)", true},
		{"worker.mjs:1:2", false},
	}

	for _, testCase := range cases {
		if got := hasUserSourcePath(testCase.in); got != testCase.want {
			t.Errorf("hasUserSourcePath(%q) = %v, want %v", testCase.in, got, testCase.want)
		}
	}
}

func TestHasEmptyCrossError(t *testing.T) {
	cases := []struct {
		in   []string
		want bool
	}{
		{[]string{"⨯"}, true},
		{[]string{"  ⨯   at worker.mjs:1"}, true},
		{[]string{"⨯ TypeError: x"}, false},
		{[]string{"plain", "⨯ "}, true},
		{nil, false},
	}

	for _, testCase := range cases {
		if got := hasEmptyCrossError(testCase.in); got != testCase.want {
			t.Errorf("hasEmptyCrossError(%q) = %v, want %v", testCase.in, got, testCase.want)
		}
	}
}

func TestPlatformLifecycleOutcome_NoMatch(t *testing.T) {
	diag, ok := platformLifecycleOutcome("ok")
	if ok || diag.Code != "" {
		t.Errorf("platformLifecycleOutcome(ok) = (%+v, %v), want no match", diag, ok)
	}
}

// classifyCase is one Classify input and its expected owner and code.
type classifyCase struct {
	name      string
	sig       Signal
	wantOwner Owner
	wantCode  string
}

// sigOpt sets one field of a test Signal.
type sigOpt func(*Signal)

// newSig returns a GET / Signal with the given status and options applied.
func newSig(status int, opts ...sigOpt) Signal {
	sig := Signal{
		Method:     "GET",
		Path:       "/",
		URL:        "",
		Status:     status,
		Outcome:    "",
		Headers:    nil,
		Messages:   nil,
		Exceptions: nil,
	}
	for _, opt := range opts {
		opt(&sig)
	}

	return sig
}

func withURL(url string) sigOpt { return func(s *Signal) { s.URL = url } }

func withOutcome(outcome string) sigOpt { return func(s *Signal) { s.Outcome = outcome } }

func withHeaders(headers map[string]string) sigOpt { return func(s *Signal) { s.Headers = headers } }

func withMessages(msgs ...string) sigOpt { return func(s *Signal) { s.Messages = msgs } }

func withExceptions(exc ...string) sigOpt { return func(s *Signal) { s.Exceptions = exc } }

func classifyCases() []classifyCase {
	prefetchHeaders := map[string]string{
		"next-router-prefetch":         "1",
		"next-router-segment-prefetch": "/__PAGE__",
	}

	return []classifyCase{
		{
			name: "rsc segment prefetch in nextdeploy worker",
			sig: newSig(500,
				withURL("https://nextdeploy.org/?_rsc=LJGu_tk5iPI2Zyzb"),
				withHeaders(prefetchHeaders),
				withMessages(
					"⨯ \n    at worker.mjs:5804:5403",
					"⨯     at worker.mjs:5539:9298\n    at async NextNodeServer.renderToResponseWithComponentsImpl (worker.mjs:5791:42997)",
				),
			),
			wantOwner: OwnerNextDeploy,
			wantCode:  "nextdeploy_rsc_segment_prefetch",
		},
		{
			name: "rsc prefetch via _rsc query and prefetch header, case-insensitive",
			sig: newSig(500,
				withURL("https://nextdeploy.org/?_rsc=1"),
				withHeaders(map[string]string{"Next-Router-Prefetch": "1"}),
			),
			wantOwner: OwnerNextDeploy,
			wantCode:  "nextdeploy_rsc_segment_prefetch",
		},
		{
			name: "rsc prefetch with explicit app exception is the app's fault",
			sig: newSig(500,
				withURL("https://nextdeploy.org/?_rsc=1"),
				withHeaders(prefetchHeaders),
				withExceptions("TypeError: x is undefined"),
			),
			wantOwner: OwnerApp,
			wantCode:  "app_runtime_exception",
		},
		{
			name: "externalRequire during docs module evaluation",
			sig: newSig(500,
				withURL("https://nextdeploy.org/docs/concepts/security?_rsc=CKPo2T6QqhkmtnA0"),
				withHeaders(prefetchHeaders),
				withMessages("⨯     at Context.externalRequire [as x] (worker.mjs:3:12269)\n    at module evaluation (worker.mjs:3062:22882)"),
			),
			wantOwner: OwnerApp,
			wantCode:  "app_external_require",
		},
		{
			name: "externalRequire internal next/dist module",
			sig: newSig(500,
				withMessages("Error: Cannot find module 'next/dist/server/runtime' at Context.externalRequire (worker.mjs:3:12269)"),
			),
			wantOwner: OwnerNextDeploy,
			wantCode:  "nextdeploy_external_require",
		},
		{
			name: "nextcompile handler error",
			sig: newSig(500,
				withMessages("[nextcompile nextserver handler error] TypeError: something internal"),
			),
			wantOwner: OwnerNextDeploy,
			wantCode:  "nextdeploy_runtime_error",
		},
		{
			name: "nextcompile cacheHandler R2 put failed",
			sig: newSig(500,
				withMessages("[nextcompile cacheHandler R2 put failed] R2 bucket unavailable"),
			),
			wantOwner: OwnerNextDeploy,
			wantCode:  "nextdeploy_cache_r2",
		},
		{
			name: "nextcompile ISR write-back failed",
			sig: newSig(500,
				withMessages("[nextcompile ISR write-back failed] timeout"),
			),
			wantOwner: OwnerNextDeploy,
			wantCode:  "nextdeploy_cache_r2",
		},
		{
			name: "guard kv binding missing",
			sig: newSig(500,
				withMessages(`rate_limit kvBinding "RATE_LIMIT" not bound`),
			),
			wantOwner: OwnerNextDeploy,
			wantCode:  "nextdeploy_guard_kv",
		},
		{
			name: "429 caused by guard kv failure is not an edge block",
			sig: newSig(429,
				withMessages("rate_limit kv.get failed: quota"),
			),
			wantOwner: OwnerNextDeploy,
			wantCode:  "nextdeploy_guard_kv",
		},
		{
			name: "adapter internal stack frame",
			sig: newSig(500,
				withMessages("at __nextdeployLoadModule (worker.mjs:1:1)"),
			),
			wantOwner: OwnerNextDeploy,
			wantCode:  "nextdeploy_adapter_internal",
		},
		{
			name: "unenv polyfill not implemented",
			sig: newSig(500,
				withMessages("[unenv] fs.watch is not implemented yet!"),
			),
			wantOwner: OwnerNextDeploy,
			wantCode:  "nextdeploy_node_polyfill",
		},
		{
			name: "missing .next manifest in vfs",
			sig: newSig(500,
				withMessages("ENOENT: no such file or directory, open '.next/routes-manifest.json'"),
			),
			wantOwner: OwnerNextDeploy,
			wantCode:  "nextdeploy_vfs_missing",
		},
		{
			name: "app fs read missing content/docs",
			sig: newSig(500,
				withMessages("ENOENT: no such file or directory, open '/var/task/content/docs/cli/reference.md'"),
			),
			wantOwner: OwnerApp,
			wantCode:  "app_fs_read_missing",
		},
		{
			name: "app getEnv outside request",
			sig: newSig(500,
				withMessages("Error: Cloudflare env not available — getEnv() must be called inside a request"),
			),
			wantOwner: OwnerApp,
			wantCode:  "app_getenv_outside_request",
		},
		{
			name: "app mutates read-only headers",
			sig: newSig(500,
				withMessages("Error: Headers() returns a read-only Headers object"),
			),
			wantOwner: OwnerApp,
			wantCode:  "app_readonly_headers",
		},
		{
			name: "app server action content type",
			sig: newSig(500,
				withMessages("Unsupported Content-Type for Server Action: application/json"),
			),
			wantOwner: OwnerApp,
			wantCode:  "app_invalid_server_action",
		},
		{
			name: "app after callback threw",
			sig: newSig(200,
				withMessages("after() threw: oops"),
			),
			wantOwner: OwnerApp,
			wantCode:  "app_after_callback_error",
		},
		{
			name: "app TypeError exception",
			sig: newSig(500,
				withExceptions("TypeError: Cannot read properties of undefined (reading 'slug')"),
			),
			wantOwner: OwnerApp,
			wantCode:  "app_runtime_exception",
		},
		{
			name: "app route source path",
			sig: newSig(500,
				withMessages("at Page (app/blog/page.tsx:10:3)"),
			),
			wantOwner: OwnerApp,
			wantCode:  "app_route_error",
		},
		{
			name:      "app 404",
			sig:       newSig(404),
			wantOwner: OwnerApp,
			wantCode:  "app_http_4xx",
		},
		{
			name: "platform exceededCpu",
			sig: newSig(500,
				withOutcome("exceededCpu"),
			),
			wantOwner: OwnerPlatform,
			wantCode:  "platform_cpu_limit",
		},
		{
			name: "platform exceededMemory",
			sig: newSig(500,
				withOutcome("exceededMemory"),
			),
			wantOwner: OwnerPlatform,
			wantCode:  "platform_memory_limit",
		},
		{
			name: "platform exceededResources",
			sig: newSig(0,
				withOutcome(" ExceededResources "),
			),
			wantOwner: OwnerPlatform,
			wantCode:  "platform_resource_limit",
		},
		{
			name: "platform scriptStartup",
			sig: newSig(0,
				withOutcome("scriptStartup"),
			),
			wantOwner: OwnerPlatform,
			wantCode:  "platform_script_startup",
		},
		{
			name: "platform canceled",
			sig: newSig(0,
				withOutcome("canceled"),
			),
			wantOwner: OwnerPlatform,
			wantCode:  "platform_canceled",
		},
		{
			name: "platform response stream disconnected",
			sig: newSig(0,
				withOutcome("responseStreamDisconnected"),
			),
			wantOwner: OwnerPlatform,
			wantCode:  "platform_stream_disconnected",
		},
		{
			name:      "platform 429 rate limited",
			sig:       newSig(429),
			wantOwner: OwnerPlatform,
			wantCode:  "platform_rate_limited",
		},
		{
			name: "platform upstream timeout on 504",
			sig: newSig(504,
				withMessages("upstream request timed out"),
			),
			wantOwner: OwnerPlatform,
			wantCode:  "platform_upstream_timeout",
		},
		{
			name:      "502 without gateway keywords is not upstream timeout",
			sig:       newSig(502),
			wantOwner: OwnerUnknown,
			wantCode:  "unknown_error",
		},
		{
			name: "rsc render fallback with empty cross error",
			sig: newSig(500,
				withURL("https://nextdeploy.org/x?_rsc=abc"),
				withMessages("⨯", "at NextNodeServer.renderPageComponent (worker.mjs:1:1)"),
			),
			wantOwner: OwnerNextDeploy,
			wantCode:  "nextdeploy_rsc_render_error",
		},
		{
			name: "unclassified 500",
			sig: newSig(500,
				withMessages("something odd happened"),
			),
			wantOwner: OwnerUnknown,
			wantCode:  "unknown_error",
		},
	}
}

func TestClassify(t *testing.T) {
	for _, testCase := range classifyCases() {
		t.Run(testCase.name, func(t *testing.T) {
			got := Classify(&testCase.sig)
			if got.Owner != testCase.wantOwner || got.Code != testCase.wantCode {
				t.Fatalf("Classify() = (%s, %s), want (%s, %s); summary=%q",
					got.Owner, got.Code, testCase.wantOwner, testCase.wantCode, got.Summary)
			}

			if got.Summary == "" || got.Hint == "" {
				t.Errorf("expected non-empty Summary and Hint, got %+v", got)
			}
		})
	}
}

func TestClassify_StatusInSummary(t *testing.T) {
	sig := Signal{
		Method:     "",
		Path:       "",
		URL:        "",
		Status:     503,
		Outcome:    "",
		Headers:    nil,
		Messages:   []string{"gateway error"},
		Exceptions: nil,
	}
	if got := Classify(&sig).Summary; got != "Platform/upstream gateway failure (HTTP 503)" {
		t.Errorf("upstream summary = %q", got)
	}

	sig.Status = 403
	sig.Messages = nil

	if got := Classify(&sig).Summary; got != "Application returned HTTP 403" {
		t.Errorf("4xx summary = %q", got)
	}
}

// TestClassify_SplitHintsUnchanged pins the exact text of hints whose Go string
// literals were split across lines, so the split cannot change their bytes.
func TestClassify_SplitHintsUnchanged(t *testing.T) {
	cases := []struct {
		code string
		hint string
	}{
		{
			"app_external_require",
			"Check server imports on this route for Node-only deps (fs, gray-matter, child_process, native addons), bundle data at build time, or set compatibility_date >= 2025-09-15 (node:fs, node:os) in nextdeploy.yml: `nextdeploy doctor --fix` sets the tested date.",
		},
		{
			"nextdeploy_rsc_segment_prefetch",
			"Pre-rendered .segment.rsc files are not served from R2 for next-router-segment-prefetch requests (NextDeploy runtime issue; normal page loads still work).",
		},
		{
			"app_invalid_server_action",
			"Ensure Server Action forms/requests use multipart/form-data, text/plain, or application/x-www-form-urlencoded.",
		},
	}

	byCode := map[string]string{}

	for _, testCase := range classifyCases() {
		diag := Classify(&testCase.sig)
		byCode[diag.Code] = diag.Hint
	}

	for _, testCase := range cases {
		if got := byCode[testCase.code]; got != testCase.hint {
			t.Errorf("hint for %s =\n%q\nwant\n%q", testCase.code, got, testCase.hint)
		}
	}
}

func TestClassifyLeavesSignalUnchanged(t *testing.T) {
	t.Parallel()

	sig := Signal{
		Method:     "GET",
		Path:       "/api",
		URL:        "https://x.org/api",
		Status:     500,
		Outcome:    "exception",
		Headers:    map[string]string{"cf-ray": "abc"},
		Messages:   []string{"Error: boom"},
		Exceptions: []string{"TypeError: x is undefined"},
	}

	want := Signal{
		Method:     sig.Method,
		Path:       sig.Path,
		URL:        sig.URL,
		Status:     sig.Status,
		Outcome:    sig.Outcome,
		Headers:    maps.Clone(sig.Headers),
		Messages:   slices.Clone(sig.Messages),
		Exceptions: slices.Clone(sig.Exceptions),
	}

	Classify(&sig)

	if !reflect.DeepEqual(sig, want) {
		t.Errorf("Classify modified its input:\n got %+v\nwant %+v", sig, want)
	}
}
