package logs

import (
	"fmt"
	"io"
	"strings"

	"github.com/aynaash/nextdeploy/v2/shared/palette"
)

const (
	// defaultReportTopN is the row limit FormatReport uses when topN <= 0.
	defaultReportTopN = 15
	// ownerBadgeWidth is the visible column width owner badges are padded to.
	ownerBadgeWidth = 12
	// percentScale converts a ratio into a percentage.
	percentScale = 100
)

// reportWriter is a sticky-error writer: after the first failed write every
// later call is a no-op, so rendering code can stay linear and the caller
// checks err once at the end.
type reportWriter struct {
	out io.Writer
	err error
}

func (rw *reportWriter) printf(format string, args ...any) {
	if rw.err != nil {
		return
	}

	_, err := fmt.Fprintf(rw.out, format, args...)
	if err != nil {
		rw.err = fmt.Errorf("write log report: %w", err)
	}
}

func (rw *reportWriter) line(text string) {
	rw.printf("%s\n", text)
}

// FormatReport writes a concise, ownership-focused triage report to w.
// Output is best effort: the exported signature has no error result, so a
// failed write stops further output and the error is dropped (the code this
// replaced ignored every write error).
func FormatReport(w io.Writer, rep *AnalysisReport, topN int) {
	report := &reportWriter{out: w, err: nil}
	renderReport(report, rep, topN)
}

// renderReport writes the full report; callers that care read report.err afterwards.
func renderReport(report *reportWriter, rep *AnalysisReport, topN int) {
	if topN <= 0 {
		topN = defaultReportTopN
	}

	report.line("")
	report.printf("%sNextDeploy Log Triage%s — %d failing requests (from %d raw error events)\n",
		palette.Amber.BoldFG(), palette.Reset(), rep.DistinctRequests, rep.TotalRawEvents)

	if rep.Truncated {
		report.line(palette.Warn.Wrap("Note: input JSON had a truncated tail; recovered all complete events before EOF."))
	}

	report.line(palette.Muted.Wrap("────────────────────────────────────────────────────────────────────────"))

	if rep.DistinctRequests == 0 {
		report.line("No matching errors found.")

		return
	}

	renderOwnerBreakdown(report, rep)
	renderTopIssues(report, rep.Groups, topN)
	renderCountSection(report, "TOP FAILING ROUTES", rep.TopPathStatus, topN)
	renderCountSection(report, "TOP COUNTRIES", rep.TopCountries, topN)
	renderCountSection(report, "ERROR TIMELINE (UTC minute)", rep.ByMinute, topN)
	report.line("")
}

// ownerRow is one line of the "WHO OWNS THESE ERRORS?" table.
type ownerRow struct {
	owner Owner
	desc  string
}

func renderOwnerBreakdown(report *reportWriter, rep *AnalysisReport) {
	report.line(palette.Bold() + "WHO OWNS THESE ERRORS?" + palette.Reset())

	rows := []ownerRow{
		{owner: OwnerApp, desc: "Your Next.js app code / imports / route logic"},
		{owner: OwnerNextDeploy, desc: "NextDeploy Worker runtime / adapter / R2 or KV glue"},
		{owner: OwnerPlatform, desc: "Cloudflare Workers CPU / memory / edge limits"},
		{owner: OwnerUnknown, desc: "Unclassified errors (inspect with --raw)"},
	}
	for _, row := range rows {
		cnt := rep.ByOwner[row.owner]
		if cnt == 0 {
			continue
		}

		pct := float64(cnt) / float64(rep.DistinctRequests) * percentScale
		report.printf("  %s %6d (%5.1f%%)  %s\n", paddedOwnerBadge(row.owner, ownerBadgeWidth), cnt, pct, row.desc)
	}
}

func renderTopIssues(report *reportWriter, groups []IssueGroup, topN int) {
	report.line("")
	report.line(palette.Bold() + "TOP ISSUES (grouped by cause)" + palette.Reset())

	limit := min(len(groups), topN)
	for i := range limit {
		renderIssueGroup(report, &groups[i])
	}
}

func renderIssueGroup(report *reportWriter, group *IssueGroup) {
	routeStr := strings.Join(group.SampleRoutes, ", ")
	if group.ExtraRoutes > 0 {
		routeStr += fmt.Sprintf(" (+%d more)", group.ExtraRoutes)
	}

	report.printf("  %s %5dx  %s\n", OwnerBadge(group.Owner), group.Count, group.Summary)

	if routeStr != "" {
		report.printf("     %s %s\n", palette.Muted.Wrap("Routes:"), routeStr)
	}

	if group.SampleDetail != "" {
		report.printf("     %s %s\n", palette.Muted.Wrap("Detail:"), group.SampleDetail)
	}

	if group.Hint != "" {
		report.printf("     %s    %s\n", palette.Sage.Wrap("Fix:"), group.Hint)
	}
}

func renderCountSection(report *reportWriter, title string, items []CountItem, topN int) {
	if len(items) == 0 {
		return
	}

	report.line("")
	report.printf("%s%s%s\n", palette.Bold(), title, palette.Reset())

	limit := min(len(items), topN)
	for i := range limit {
		report.printf("  %6d  %s\n", items[i].Count, items[i].Key)
	}
}
