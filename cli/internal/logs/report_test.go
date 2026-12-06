package logs

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

const reportRule = "────────────────────────────────────────────────────────────────────────"

// emptyReport returns an AnalysisReport with every field zero except ByOwner.
func emptyReport() *AnalysisReport {
	return &AnalysisReport{
		TotalRawEvents:   0,
		DistinctRequests: 0,
		Truncated:        false,
		ByOwner:          make(map[Owner]int),
		Groups:           nil,
		TopPathStatus:    nil,
		TopCountries:     nil,
		ByMinute:         nil,
		Records:          nil,
	}
}

func sampleReport() *AnalysisReport {
	rep := emptyReport()
	rep.TotalRawEvents = 9
	rep.DistinctRequests = 4
	rep.ByOwner[OwnerApp] = 3
	rep.ByOwner[OwnerPlatform] = 1
	rep.Groups = []IssueGroup{
		{
			Owner: OwnerApp, Code: "app_x", Summary: "App broke", Hint: "Fix the app", Count: 3,
			SampleRoutes: []string{"/a", "/b"}, ExtraRoutes: 2, SampleDetail: "TypeError: x",
		},
		{
			Owner: OwnerPlatform, Code: "platform_y", Summary: "Edge limit", Hint: "", Count: 1,
			SampleRoutes: nil, ExtraRoutes: 0, SampleDetail: "",
		},
	}
	rep.TopPathStatus = []CountItem{{Key: "/a 500", Count: 2}, {Key: "/b 500", Count: 1}}
	rep.TopCountries = []CountItem{{Key: "KE", Count: 4}}
	rep.ByMinute = nil

	return rep
}

func TestFormatReport_Full(t *testing.T) {
	t.Setenv("NO_COLOR", "1")

	var out bytes.Buffer

	FormatReport(&out, sampleReport(), 0)

	want := "\n" +
		"NextDeploy Log Triage — 4 failing requests (from 9 raw error events)\n" +
		reportRule + "\n" +
		"WHO OWNS THESE ERRORS?\n" +
		"  [APP]             3 ( 75.0%)  Your Next.js app code / imports / route logic\n" +
		"  [PLATFORM]        1 ( 25.0%)  Cloudflare Workers CPU / memory / edge limits\n" +
		"\n" +
		"TOP ISSUES (grouped by cause)\n" +
		"  [APP]     3x  App broke\n" +
		"     Routes: /a, /b (+2 more)\n" +
		"     Detail: TypeError: x\n" +
		"     Fix:    Fix the app\n" +
		"  [PLATFORM]     1x  Edge limit\n" +
		"\n" +
		"TOP FAILING ROUTES\n" +
		"       2  /a 500\n" +
		"       1  /b 500\n" +
		"\n" +
		"TOP COUNTRIES\n" +
		"       4  KE\n" +
		"\n"

	if out.String() != want {
		t.Errorf("FormatReport output =\n%s\nwant\n%s", out.String(), want)
	}
}

func TestFormatReport_EmptyAndTruncated(t *testing.T) {
	t.Setenv("NO_COLOR", "1")

	rep := emptyReport()
	rep.Truncated = true

	var out bytes.Buffer

	FormatReport(&out, rep, 5)

	want := "\n" +
		"NextDeploy Log Triage — 0 failing requests (from 0 raw error events)\n" +
		"Note: input JSON had a truncated tail; recovered all complete events before EOF.\n" +
		reportRule + "\n" +
		"No matching errors found.\n"

	if out.String() != want {
		t.Errorf("FormatReport empty output =\n%q\nwant\n%q", out.String(), want)
	}
}

func TestFormatReport_TopNLimitsRows(t *testing.T) {
	t.Setenv("NO_COLOR", "1")

	var out bytes.Buffer

	FormatReport(&out, sampleReport(), 1)

	text := out.String()
	if strings.Contains(text, "Edge limit") || strings.Contains(text, "/b 500") {
		t.Errorf("topN=1 should keep only the first issue and route row:\n%s", text)
	}
}

func TestRenderReport_StopsAfterFirstWriteError(t *testing.T) {
	writer := &failingWriter{allowed: 1, calls: 0}
	report := &reportWriter{out: writer, err: nil}

	renderReport(report, sampleReport(), 0)

	if !errors.Is(report.err, errTestWrite) {
		t.Fatalf("report.err = %v, want errTestWrite", report.err)
	}

	if writer.calls != 2 {
		t.Errorf("writer called %d times, want rendering to stop at the first failure", writer.calls)
	}
}

func TestReportWriter_LineAndPrintf(t *testing.T) {
	var out bytes.Buffer

	report := &reportWriter{out: &out, err: nil}
	report.line("a")
	report.printf("%d-%s\n", 1, "b")

	if out.String() != "a\n1-b\n" || report.err != nil {
		t.Errorf("reportWriter output = %q, err = %v", out.String(), report.err)
	}
}

func TestRenderCountSection_EmptyWritesNothing(t *testing.T) {
	var out bytes.Buffer

	renderCountSection(&reportWriter{out: &out, err: nil}, "TITLE", nil, 5)

	if out.Len() != 0 {
		t.Errorf("empty section wrote %q", out.String())
	}
}
