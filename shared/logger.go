package shared

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/aynaash/nextdeploy/v3/shared/palette"
	"github.com/aynaash/nextdeploy/v3/shared/sensitive"
)

// LogLevel orders log messages by severity; messages below a Logger's
// minimum level are dropped.
type LogLevel int

// Log levels, from most verbose to most severe.
const (
	LevelTrace LogLevel = iota
	LevelDebug
	LevelInfo
	LevelWarn
	LevelSuccess
	LevelError
	LevelFatal
)

const (
	// spinnerInterval is how often Timed redraws its spinner.
	spinnerInterval = 100 * time.Millisecond
	// callerSkip is the stack depth from callerInfo to the code that called
	// Info/Warn/...: callerInfo -> Log -> Info -> call site.
	callerSkip = 3
	// tableCellPadding is the space on either side of a table cell.
	tableCellPadding = 2
	// percentScale turns a 0..1 ratio into a percentage.
	percentScale = 100
	// progressBarWidth is the number of cells in a Progress bar.
	progressBarWidth = 30
)

// levelStyle is the fixed text that decorates a log line of one level.
type levelStyle struct {
	name   string
	emoji  string
	banner string
}

// styleFor returns the name, emoji and banner for level. Unknown levels get
// empty strings.
func styleFor(level LogLevel) levelStyle {
	switch level {
	case LevelTrace:
		return levelStyle{name: "TRACE", emoji: "🔍", banner: "▁▁▁▁▁"}
	case LevelDebug:
		return levelStyle{name: "DEBUG", emoji: "🐞", banner: "▂▂▂▂▂"}
	case LevelInfo:
		return levelStyle{name: "INFO ", emoji: "ℹ️ ", banner: "▃▃▃▃▃"}
	case LevelWarn:
		return levelStyle{name: "WARN ", emoji: "⚠️ ", banner: "▅▅▅▅▅"}
	case LevelSuccess:
		return levelStyle{name: "GOOD ", emoji: "✨", banner: "▔▔▔▔▔"}
	case LevelError:
		return levelStyle{name: "ERROR", emoji: "💥", banner: "▆▆▆▆▆"}
	case LevelFatal:
		return levelStyle{name: "FATAL", emoji: "☠️ ", banner: "▇▇▇▇▇"}
	default:
		return levelStyle{name: "", emoji: "", banner: ""}
	}
}

// colorForLevel returns the escape sequence for level. Codes are resolved at
// call time so COLORTERM/NO_COLOR are honored. Fatal uses an Error-colored
// background rather than a foreground.
func colorForLevel(level LogLevel) string {
	switch level {
	case LevelTrace:
		return palette.Dim.FG()
	case LevelDebug:
		return palette.Muted.FG()
	case LevelInfo:
		return palette.Sand.FG()
	case LevelWarn:
		return palette.Warn.FG()
	case LevelSuccess:
		return palette.Sage.FG()
	case LevelError:
		return palette.Error.FG()
	case LevelFatal:
		return palette.Error.BG()
	default:
		return palette.Color{R: 0, G: 0, B: 0, Index: 0}.FG()
	}
}

// Logger is a leveled, colorized logger that scrubs secrets from every
// message. It is safe for concurrent use.
type Logger struct {
	mu       sync.Mutex
	minLevel LogLevel
	// followDefault makes the Logger use the process default level (see
	// SetDefaultLevel) instead of minLevel, until SetLevel is called.
	followDefault bool
	logger        *log.Logger
	showCaller    bool
	showTimestamp bool
	showBanner    bool
	packageMap    map[string]string
	colorEnabled  bool
	timeFormat    string
	indentLevel   int
}

// New returns a Logger writing to out with the given prefix (used as the
// package key for RegisterPackage) and minimum level. The int argument is
// accepted for log.New compatibility and ignored: Logger formats its own
// timestamps.
func New(out io.Writer, prefix string, _ int, minLevel LogLevel) *Logger {
	return &Logger{
		mu:            sync.Mutex{},
		minLevel:      minLevel,
		followDefault: false,
		logger:        log.New(out, prefix, 0),
		showCaller:    true,
		showTimestamp: true,
		showBanner:    true,
		packageMap:    make(map[string]string),
		colorEnabled:  true,
		timeFormat:    "2006-01-02 15:04:05.000",
		indentLevel:   0,
	}
}

// DefaultLogger writes to stderr. Logs are diagnostics; stdout is reserved for
// command output, so `nextdeploy status --json | jq` gets only JSON. Its
// minimum level is the process default (SetDefaultLevel), read on every
// line, so a command can quiet the package loggers made at init time.
func DefaultLogger() *Logger {
	logger := New(os.Stderr, "", 0, LevelDebug)
	logger.followDefault = true

	return logger
}

// SetLevel changes the minimum level that is written.
func (l *Logger) SetLevel(level LogLevel) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.minLevel = level
	l.followDefault = false
}

// SetOutput redirects the logger to w.
func (l *Logger) SetOutput(w io.Writer) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.logger.SetOutput(w)
}

// EnableCallerInfo toggles the trailing (file:line) of the call site.
func (l *Logger) EnableCallerInfo(enable bool) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.showCaller = enable
}

// EnableTimestamp toggles the leading timestamp.
func (l *Logger) EnableTimestamp(enable bool) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.showTimestamp = enable
}

// EnableBanner toggles the colored level bar before each line.
func (l *Logger) EnableBanner(enable bool) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.showBanner = enable
}

// EnableColor toggles ANSI color codes.
func (l *Logger) EnableColor(enable bool) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.colorEnabled = enable
}

// SetTimeFormat sets the time.Format layout used for timestamps.
func (l *Logger) SetTimeFormat(format string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.timeFormat = format
}

// RegisterPackage shows displayName on lines logged with prefix pkg.
func (l *Logger) RegisterPackage(pkg, displayName string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.packageMap[pkg] = displayName
}

// Indent returns a child logger whose messages are indented one more level.
// It shares the parent's output and package map.
func (l *Logger) Indent() *Logger {
	l.mu.Lock()
	defer l.mu.Unlock()

	return &Logger{
		mu:            sync.Mutex{},
		minLevel:      l.minLevel,
		followDefault: l.followDefault,
		logger:        l.logger,
		showCaller:    l.showCaller,
		showTimestamp: l.showTimestamp,
		showBanner:    l.showBanner,
		packageMap:    l.packageMap,
		colorEnabled:  l.colorEnabled,
		timeFormat:    l.timeFormat,
		indentLevel:   l.indentLevel + 1,
	}
}

// shortCallerPath trims file to its last three path segments so caller info
// stays readable.
func shortCallerPath(file string) string {
	const keepSegments = 3

	parts := strings.Split(file, "/")
	if len(parts) > keepSegments {
		return strings.Join(parts[len(parts)-keepSegments:], "/")
	}

	return file
}

// indentLines prefixes text, and every line inside it, with depth levels of
// two-space indentation.
func indentLines(text string, depth int) string {
	indent := strings.Repeat("  ", depth)

	return indent + strings.ReplaceAll(text, "\n", "\n"+indent)
}

// Log formats msg with args, scrubs secrets and writes it at level. Caller
// info reports the function two frames up (the caller of Info, Warn, ...).
func (l *Logger) Log(level LogLevel, msg string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if level < l.floor() {
		return
	}

	callerInfo := l.callerInfo()
	style := styleFor(level)
	levelColor, resetColor := l.levelColors(level)
	scrubbed := sensitive.Scrub(fmt.Sprintf(msg, args...))
	processRecap.record(level, scrubbed)
	formattedMsg := indentLines(scrubbed, l.indentLevel)

	var logLine strings.Builder

	l.writeTimestamp(&logLine)

	if l.showBanner {
		fmt.Fprintf(&logLine, "%s%s%s ", levelColor, style.banner, resetColor)
	}

	fmt.Fprintf(&logLine, "%s%s%s %s ", levelColor, style.name, resetColor, style.emoji)
	logLine.WriteString(l.packageDisplay())
	logLine.WriteString(formattedMsg)

	if callerInfo != "" {
		logLine.WriteString(" " + palette.Muted.Wrap("("+callerInfo+")"))
	}

	l.logger.Println(logLine.String())
}

// Trace logs a printf-style message at trace level.
func (l *Logger) Trace(msg string, args ...any) {
	l.Log(LevelTrace, msg, args...)
}

// Debug logs a printf-style message at debug level.
func (l *Logger) Debug(msg string, args ...any) {
	l.Log(LevelDebug, msg, args...)
}

// Info logs a printf-style message at info level.
func (l *Logger) Info(msg string, args ...any) {
	l.Log(LevelInfo, msg, args...)
}

// Warn logs a printf-style message at warn level.
func (l *Logger) Warn(msg string, args ...any) {
	l.Log(LevelWarn, msg, args...)
}

// Error logs a printf-style message at error level.
func (l *Logger) Error(msg string, args ...any) {
	l.Log(LevelError, msg, args...)
}

// Fatal logs at fatal level and exits the process with status 1.
func (l *Logger) Fatal(msg string, args ...any) {
	l.Log(LevelFatal, msg, args...)
	os.Exit(1) //nolint:revive // deep-exit: exiting is Fatal's documented contract, like log.Fatal.
}

// Success logs a printf-style message at success level.
func (l *Logger) Success(msg string, args ...any) {
	l.Log(LevelSuccess, msg, args...)
}

// WithPrefix returns a copy of the logger with a new prefix and a copy of
// the package map.
func (l *Logger) WithPrefix(prefix string) *Logger {
	l.mu.Lock()
	defer l.mu.Unlock()

	newLogger := &Logger{
		mu:            sync.Mutex{},
		minLevel:      l.minLevel,
		followDefault: l.followDefault,
		logger:        log.New(l.logger.Writer(), prefix, 0),
		showCaller:    l.showCaller,
		showTimestamp: l.showTimestamp,
		showBanner:    l.showBanner,
		packageMap:    make(map[string]string),
		colorEnabled:  l.colorEnabled,
		timeFormat:    l.timeFormat,
		indentLevel:   0,
	}

	maps.Copy(newLogger.packageMap, l.packageMap)

	return newLogger
}

// PackageLogger returns a stderr logger whose lines are tagged with
// displayName.
func PackageLogger(pkgName, displayName string) *Logger {
	logger := DefaultLogger()
	logger.RegisterPackage(pkgName, displayName)

	return logger.WithPrefix(pkgName)
}

// Timed runs work while drawing a spinner labeled label, then logs how long
// work took. The spinner goroutine has fully stopped before the line is
// cleared, so no stale frame can be drawn after the completion message.
func (l *Logger) Timed(label string, work func()) {
	start := time.Now()
	done := make(chan struct{})
	stopped := make(chan struct{})

	go l.spin(label, done, stopped)

	work()
	close(done)
	<-stopped

	l.logger.Print("\r\033[K")

	duration := time.Since(start)
	l.Info("%s completed in %s", label, duration)
}

// JSON pretty-prints data to stdout when level is enabled.
func (l *Logger) JSON(level LogLevel, data any) {
	if !l.enabled(level) {
		return
	}

	jsonData, err := json.MarshalIndent(data, strings.Repeat("  ", l.indentLevel), "  ")
	if err != nil {
		l.Error("Failed to marshal JSON: %v", err)

		return
	}

	fmt.Println(string(jsonData))
}

// Table logs rows as an aligned text table under headers, at info level,
// when level is enabled.
func (l *Logger) Table(level LogLevel, headers []string, rows [][]string) {
	if !l.enabled(level) {
		return
	}

	widths := columnWidths(headers, rows)

	var table strings.Builder

	table.WriteString("\n")
	writeTableRow(&table, headers, widths)
	writeTableRule(&table, widths)

	for _, row := range rows {
		writeTableRow(&table, row, widths)
	}

	l.Info("%s", table.String())
}

// Progress draws a single-line progress bar for current out of total,
// ending the line once current reaches total.
func (l *Logger) Progress(level LogLevel, current, total int, label string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if level < l.floor() {
		return
	}

	bar, progress := progressBar(current, total)
	style := styleFor(level)
	levelColor, resetColor := l.levelColors(level)

	msg := fmt.Sprintf("%s [%s] %3.0f%% %s", label, bar, progress*percentScale, style.emoji)

	var logLine strings.Builder

	l.writeTimestamp(&logLine)
	fmt.Fprintf(&logLine, "%s%s%s %s %s", levelColor, style.name, resetColor, style.emoji, msg)

	l.logger.Print("\r" + logLine.String())

	if current >= total {
		l.logger.Println()
	}
}

// enabled reports whether level passes the minimum level. It takes the lock
// because SetLevel may run concurrently.
func (l *Logger) enabled(level LogLevel) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	return level >= l.floor()
}

// floor is the minimum level written: the process default for a Logger that
// follows it, minLevel otherwise. The caller holds l.mu.
func (l *Logger) floor() LogLevel {
	if l.followDefault {
		return DefaultLevel()
	}

	return l.minLevel
}

// callerInfo returns "file:line" of the code that called Info/Warn/..., or ""
// when caller info is off. It must be called directly from Log, which fixes
// the stack depth (see callerSkip). The caller holds l.mu.
func (l *Logger) callerInfo() string {
	if !l.showCaller {
		return ""
	}

	_, file, line, ok := runtime.Caller(callerSkip)
	if !ok {
		return ""
	}

	return fmt.Sprintf("%s:%d", shortCallerPath(file), line)
}

// packageDisplay returns the registered display name for the logger's
// prefix followed by a space, or "". The caller holds l.mu.
func (l *Logger) packageDisplay() string {
	prefix := l.logger.Prefix()
	if prefix == "" {
		return ""
	}

	display, exists := l.packageMap[prefix]
	if !exists {
		return ""
	}

	return display + " "
}

// levelColors returns the color and reset sequences for level, both empty
// when color is disabled. The caller holds l.mu.
func (l *Logger) levelColors(level LogLevel) (levelColor, resetColor string) {
	if !l.colorEnabled {
		return "", ""
	}

	return colorForLevel(level), palette.Reset()
}

// writeTimestamp writes the current time and a space to line when timestamps
// are on. The caller holds l.mu.
func (l *Logger) writeTimestamp(line *strings.Builder) {
	if l.showTimestamp {
		line.WriteString(palette.Muted.Wrap(time.Now().Format(l.timeFormat)) + " ")
	}
}

// spin redraws a spinner frame every spinnerInterval until done is closed,
// then closes stopped.
func (l *Logger) spin(label string, done <-chan struct{}, stopped chan<- struct{}) {
	defer close(stopped)

	frames := []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

	ticker := time.NewTicker(spinnerInterval)
	defer ticker.Stop()

	for frame := 0; ; frame = (frame + 1) % len(frames) {
		select {
		case <-done:
			return
		default:
		}

		l.drawSpinnerFrame(label, frames[frame])

		select {
		case <-done:
			return
		case <-ticker.C:
		}
	}
}

// drawSpinnerFrame overwrites the current line with one spinner frame.
func (l *Logger) drawSpinnerFrame(label, frame string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	levelColor, resetColor := l.levelColors(LevelInfo)

	msg := fmt.Sprintf("%s%s%s %s %s...", levelColor, styleFor(LevelInfo).name, resetColor, frame, label)
	if l.showTimestamp {
		msg = palette.Muted.Wrap(time.Now().Format(l.timeFormat)) + " " + msg
	}

	l.logger.Print("\r" + msg)
}

// columnWidths returns the width of each table column: the longest of its
// header and cells. Rows longer than headers widen the table instead of
// indexing past the end of the widths slice.
func columnWidths(headers []string, rows [][]string) []int {
	columns := len(headers)
	for _, row := range rows {
		columns = max(columns, len(row))
	}

	widths := make([]int, columns)
	for i, header := range headers {
		widths[i] = len(header)
	}

	for _, row := range rows {
		for i, cell := range row {
			widths[i] = max(widths[i], len(cell))
		}
	}

	return widths
}

// writeTableRow writes cells padded to widths, separated by "│", and a
// newline.
func writeTableRow(table *strings.Builder, cells []string, widths []int) {
	for i, cell := range cells {
		fmt.Fprintf(table, " %-*s ", widths[i], cell)

		if i < len(cells)-1 {
			table.WriteString("│")
		}
	}

	table.WriteString("\n")
}

// writeTableRule writes the horizontal rule between the header and body.
func writeTableRule(table *strings.Builder, widths []int) {
	for i, width := range widths {
		table.WriteString(strings.Repeat("─", width+tableCellPadding))

		if i < len(widths)-1 {
			table.WriteString("┼")
		}
	}

	table.WriteString("\n")
}

// progressBar renders the bar for current out of total and returns the ratio
// used for the percentage. The bar is clamped to [0, progressBarWidth] cells
// so out-of-range input (current > total, negative current, total <= 0)
// renders instead of panicking in strings.Repeat.
func progressBar(current, total int) (bar string, ratio float64) {
	ratio = 1
	if total > 0 {
		ratio = float64(current) / float64(total)
	}

	filled := int(progressBarWidth * min(max(ratio, 0), 1))
	bar = strings.Repeat("█", filled) + strings.Repeat("░", progressBarWidth-filled)

	return bar, ratio
}
