// Package logs aggregates and formats log streams from multiple sources.
package logs

import (
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/aynaash/nextdeploy/shared/palette"
)

// LogSource identifies the origin of a log entry.
type LogSource string

// Supported log sources.
const (
	SourceApp    LogSource = "APP"
	SourceAudit  LogSource = "AUDIT"
	SourceWAF    LogSource = "WAF"
	SourceDaemon LogSource = "DAEMON"
)

var (
	sourceColors = map[LogSource]palette.Color{
		SourceApp:    palette.Amber,
		SourceAudit:  palette.Sand,
		SourceWAF:    palette.Error,
		SourceDaemon: palette.Sage,
	}

	// Matches "Mar 05 19:39:47 hostname process[pid]: ".
	journalMetadataRe  = regexp.MustCompile(`^[A-Z][a-z]{2}\s+\d+\s+\d{2}:\d{2}:\d{2}\s+\S+\s+[^\s\[]+(?:\[\d+\])?: `)
	urlRe              = regexp.MustCompile(`https?://\S+`)
	auditCommandTypeRe = regexp.MustCompile(`"CommandType":"([^"]+)"`)
)

// LogAggregator formats and writes log lines from multiple sources.
type LogAggregator struct {
	Out           io.Writer
	AppName       string
	ShowTimestamp bool
}

// NewAggregator returns a LogAggregator that writes formatted logs to out.
func NewAggregator(out io.Writer, appName string) *LogAggregator {
	return &LogAggregator{
		Out:           out,
		AppName:       appName,
		ShowTimestamp: true,
	}
}

// WriteSource formats and writes each non-empty line in p tagged with source.
func (a *LogAggregator) WriteSource(source LogSource, p []byte) (n int, err error) {
	lines := strings.SplitSeq(string(p), "\n")
	for line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}

		err := a.printLine(source, line)
		if err != nil {
			return 0, err
		}
	}

	return len(p), nil
}

func (a *LogAggregator) printLine(source LogSource, content string) error {
	timestamp := ""
	if a.ShowTimestamp {
		timestamp = palette.Muted.Wrap(time.Now().Format(time.TimeOnly)) + " "
	}

	sourceColor := sourceColors[source].FG()
	reset := palette.Reset()
	sourceLabel := fmt.Sprintf("%s% -6s%s ", sourceColor, source, reset)

	// Special case for journalctl metadata (Mar 05 19:39:47 ...)
	content = stripJournalMetadata(content)

	ownerBadge := ""

	if source == SourceApp && looksLikeAppErrorLine(content) {
		diag := Classify(Signal{Messages: []string{content}})
		if diag.Owner != OwnerUnknown {
			ownerBadge = OwnerBadge(diag.Owner) + " "
		}
	}

	// Apply Next.js specific colorization.
	content = colorizeNextJS(content)

	// Apply Audit log labels if it's JSON.
	if source == SourceAudit && strings.HasPrefix(content, "{") {
		content = formatAuditJSON(content)
	}

	_, err := fmt.Fprintf(a.Out, "%s%s %s%s\n", timestamp, sourceLabel, ownerBadge, content)

	return err
}

func looksLikeAppErrorLine(line string) bool {
	for _, marker := range []string{
		"⨯",
		"Error:",
		"[nextcompile",
		"TypeError",
		"ReferenceError",
		"SyntaxError",
		"RangeError",
		"ENOENT",
		"externalRequire",
		"unhandled",
	} {
		if strings.Contains(line, marker) {
			return true
		}
	}

	return false
}

func stripJournalMetadata(line string) string {
	return journalMetadataRe.ReplaceAllString(line, "")
}

func colorizeNextJS(line string) string {
	// Levels.
	line = strings.ReplaceAll(line, "✓ Starting...", palette.Sage.Wrap("✓ Starting..."))
	line = strings.ReplaceAll(line, "✓ Ready", palette.Sage.Wrap("✓ Ready"))
	line = strings.ReplaceAll(line, "▲ Next.js", palette.Bold()+"▲ Next.js"+palette.Reset())
	line = strings.ReplaceAll(line, "⨯", palette.Error.Wrap("⨯"))
	line = strings.ReplaceAll(line, "- Local:", palette.Muted.Wrap("- Local:"))
	line = strings.ReplaceAll(line, "- Network:", palette.Muted.Wrap("- Network:"))

	// URLs.
	line = urlRe.ReplaceAllStringFunc(line, func(match string) string {
		return palette.Underline() + palette.Amber.Wrap(match)
	})

	return line
}

func formatAuditJSON(line string) string {
	// Minimal JSON extract for audit logs.
	if strings.Contains(line, `"CommandType"`) {
		match := auditCommandTypeRe.FindStringSubmatch(line)
		if len(match) > 1 {
			cmdType := match[1]

			res := palette.Sage.Wrap("SUCCESS")
			if strings.Contains(line, `"Result":"false"`) {
				res = palette.Error.Wrap("FAILED")
			}

			return fmt.Sprintf("Command: %s%s%s -> %s", palette.Bold(), cmdType, palette.Reset(), res)
		}
	}

	return line
}

// SourceWriter implements io.Writer for a specific source.
type SourceWriter struct {
	agg    *LogAggregator
	source LogSource
}

// GetWriter returns an io.Writer that tags all writes with source.
func (a *LogAggregator) GetWriter(source LogSource) io.Writer {
	return &SourceWriter{agg: a, source: source}
}

func (sw *SourceWriter) Write(p []byte) (n int, err error) {
	return sw.agg.WriteSource(sw.source, p)
}
