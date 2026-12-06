package cloudflare

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v2/cli/internal/logs"
)

// tailGoldenTimestampMs is the event time used by every golden case; the
// rendered wall-clock time depends on the machine's zone, so goldens hold a
// {TIME} placeholder instead.
const tailGoldenTimestampMs = 1795699996836

func tailTestOptions() TailOptions {
	return TailOptions{
		RouteFilter: "", ErrorsOnly: false, OwnerFilter: "", Raw: false, QuietAssets: false, NDJSONOut: nil,
	}
}

func tailTestLog(level string, message any) CFTailLogEntry {
	return CFTailLogEntry{Timestamp: 0, Level: level, Message: message}
}

func tailTestException(name, message string) CFTailException {
	return CFTailException{Name: name, Message: message, Timestamp: 0}
}

// tailTestEvent builds a request event. status 0 leaves the response out.
func tailTestEvent(method, rawURL string, status int, outcome string) *CFTailMessage {
	detail := &CFTailEventDetail{
		Request:  &CFTailRequest{URL: rawURL, Method: method, Headers: nil},
		Response: nil,
	}
	if status != 0 {
		detail.Response = &CFTailResponse{Status: status}
	}

	return &CFTailMessage{
		Outcome: outcome, ScriptName: "app", EventTimestampMs: tailGoldenTimestampMs, EventType: "fetch",
		Logs: nil, Exceptions: nil, Event: detail, CPUTimeMs: 1.5, WallTimeMs: 12.25,
	}
}

type tailFormatCase struct {
	name   string
	event  *CFTailMessage
	opts   TailOptions
	ndjson bool
}

// tailFormatCases covers every branch of formatTailEvent. Their outputs are
// pinned in tailFormatGoldens.
func tailFormatCases() []tailFormatCase {
	appCrash := tailTestEvent("GET", "https://nextdeploy.org/docs/concepts/security?_rsc=abc", 500, "ok")
	appCrash.Event.Request.Headers = map[string]string{
		"next-router-prefetch":         "1",
		"Next-Router-Segment-Prefetch": "/_tree",
	}
	appCrash.Logs = []CFTailLogEntry{
		tailTestLog("error", "GET https://nextdeploy.org/docs/concepts/security?_rsc=abc"),
		tailTestLog("error", "⨯     at Context.externalRequire [as x] (worker.mjs:3:12269)"),
		tailTestLog("error", "    at Context.externalRequire [as x] (worker.mjs:3:12269)"),
	}

	okWithLogs := tailTestEvent("POST", "https://app.example/api/items", 201, "ok")
	okWithLogs.Logs = []CFTailLogEntry{
		tailTestLog("log", "created"),
		tailTestLog("warn", []any{"slow", 3, true}),
		tailTestLog("info", nil),
	}

	notFound := tailTestEvent("GET", "https://app.example/missing", 404, "ok")
	notFound.WallTimeMs = 0

	cpuLimit := tailTestEvent("", "https://app.example/heavy", 0, "exceededCpu")
	cpuLimit.Exceptions = []CFTailException{tailTestException("Error", "Worker exceeded CPU time limit.")}

	fatalLog := tailTestEvent("GET", "https://app.example/fatal", 200, "ok")
	fatalLog.Logs = []CFTailLogEntry{tailTestLog("FATAL", "boom")}

	noRequest := &CFTailMessage{
		Outcome: "", ScriptName: "app", EventTimestampMs: tailGoldenTimestampMs, EventType: "scheduled",
		Logs: []CFTailLogEntry{tailTestLog("log", "cron ran")}, Exceptions: nil, Event: nil, CPUTimeMs: 0, WallTimeMs: 0,
	}

	unparsable := tailTestEvent("GET", "::not a url", 200, "ok")
	asset := tailTestEvent("GET", "https://app.example/_next/static/chunks/app.js", 200, "ok")
	favicon := tailTestEvent("GET", "https://app.example/favicon.ico?v=2", 200, "ok")

	opts := tailTestOptions
	with := func(mutate func(*TailOptions)) TailOptions {
		out := opts()
		mutate(&out)

		return out
	}

	return []tailFormatCase{
		{name: "app crash simple", event: appCrash, opts: with(func(o *TailOptions) { o.QuietAssets = true }), ndjson: true},
		{name: "app crash raw", event: appCrash, opts: with(func(o *TailOptions) { o.Raw = true }), ndjson: true},
		{name: "app crash owner filtered out", event: appCrash, opts: with(func(o *TailOptions) { o.OwnerFilter = logs.OwnerNextDeploy }), ndjson: true},
		{name: "app crash owner match", event: appCrash, opts: with(func(o *TailOptions) { o.OwnerFilter = logs.OwnerApp }), ndjson: false},
		{name: "ok with logs", event: okWithLogs, opts: opts(), ndjson: true},
		{name: "ok errors only", event: okWithLogs, opts: with(func(o *TailOptions) { o.ErrorsOnly = true }), ndjson: false},
		{name: "ok owner filter hides success", event: okWithLogs, opts: with(func(o *TailOptions) { o.OwnerFilter = logs.OwnerApp }), ndjson: false},
		{name: "route filter miss", event: okWithLogs, opts: with(func(o *TailOptions) { o.RouteFilter = "/other" }), ndjson: false},
		{name: "route filter hit", event: okWithLogs, opts: with(func(o *TailOptions) { o.RouteFilter = "/api/" }), ndjson: false},
		{name: "not found", event: notFound, opts: opts(), ndjson: true},
		{name: "cpu limit", event: cpuLimit, opts: opts(), ndjson: true},
		{name: "cpu limit raw", event: cpuLimit, opts: with(func(o *TailOptions) { o.Raw = true }), ndjson: false},
		{name: "fatal log", event: fatalLog, opts: opts(), ndjson: false},
		{name: "no request", event: noRequest, opts: opts(), ndjson: false},
		{name: "unparsable url", event: unparsable, opts: opts(), ndjson: false},
		{name: "quiet asset", event: asset, opts: with(func(o *TailOptions) { o.QuietAssets = true }), ndjson: false},
		{name: "quiet asset raw shows", event: asset, opts: with(func(o *TailOptions) { o.QuietAssets = true; o.Raw = true }), ndjson: false},
		{name: "quiet favicon", event: favicon, opts: with(func(o *TailOptions) { o.QuietAssets = true }), ndjson: false},
		{name: "asset not quiet", event: asset, opts: opts(), ndjson: false},
		{name: "nil event", event: nil, opts: opts(), ndjson: true},
	}
}

// renderTailCase runs formatTailEvent with colors forced on and the local
// wall-clock time replaced by {TIME}.
func renderTailCase(t *testing.T, testCase *tailFormatCase) (text, ndjson string) {
	t.Helper()

	var textBuf, ndjsonBuf bytes.Buffer

	opts := testCase.opts
	if testCase.ndjson {
		opts.NDJSONOut = &ndjsonBuf
	}

	runFormatTailEventForTest(t, &textBuf, testCase.event, opts)

	stamp := time.UnixMilli(tailGoldenTimestampMs).Format(time.TimeOnly)

	return strings.ReplaceAll(textBuf.String(), stamp, "{TIME}"), ndjsonBuf.String()
}

func setTailColorEnv(t *testing.T) {
	t.Helper()
	t.Setenv("NO_COLOR", "")
	t.Setenv("FORCE_COLOR", "1")
	t.Setenv("COLORTERM", "")
}
