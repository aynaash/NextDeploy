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

	"github.com/aynaash/nextdeploy/shared/palette"
	"github.com/aynaash/nextdeploy/shared/sensitive"
)

// LogLevel orders log messages by severity; messages below a Logger's
// minimum level are dropped.
type LogLevel int

// spinnerInterval is how often Timed redraws its spinner.
const spinnerInterval = 100 * time.Millisecond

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

var levelNames = map[LogLevel]string{
	LevelTrace:   "TRACE",
	LevelDebug:   "DEBUG",
	LevelInfo:    "INFO ",
	LevelWarn:    "WARN ",
	LevelError:   "ERROR",
	LevelFatal:   "FATAL",
	LevelSuccess: "GOOD ",
}

// levelColors maps each level to a palette color. Codes are resolved at call
// time (see colorForLevel) so COLORTERM/NO_COLOR are honored.
var levelColors = map[LogLevel]palette.Color{
	LevelTrace:   palette.Dim,
	LevelDebug:   palette.Muted,
	LevelInfo:    palette.Sand,
	LevelWarn:    palette.Warn,
	LevelError:   palette.Error,
	LevelSuccess: palette.Sage,
}

// colorForLevel returns the escape sequence for level. Fatal uses an Error-colored
// background rather than a foreground.
func colorForLevel(level LogLevel) string {
	if level == LevelFatal {
		return palette.Error.BG()
	}

	return levelColors[level].FG()
}

var levelEmojis = map[LogLevel]string{
	LevelTrace:   "🔍",
	LevelDebug:   "🐞",
	LevelInfo:    "ℹ️ ",
	LevelWarn:    "⚠️ ",
	LevelError:   "💥",
	LevelFatal:   "☠️ ",
	LevelSuccess: "✨",
}

var levelBanners = map[LogLevel]string{
	LevelTrace:   "▁▁▁▁▁",
	LevelDebug:   "▂▂▂▂▂",
	LevelInfo:    "▃▃▃▃▃",
	LevelWarn:    "▅▅▅▅▅",
	LevelError:   "▆▆▆▆▆",
	LevelFatal:   "▇▇▇▇▇",
	LevelSuccess: "▔▔▔▔▔",
}

// Logger is a levelled, colourised logger that scrubs secrets from every
// message. It is safe for concurrent use.
type Logger struct {
	mu            sync.Mutex
	minLevel      LogLevel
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
// package key for RegisterPackage) and minimum level. flag is accepted for
// log.New compatibility and ignored: Logger formats its own timestamps.
func New(out io.Writer, prefix string, flag int, minLevel LogLevel) *Logger {
	return &Logger{
		minLevel:      minLevel,
		logger:        log.New(out, prefix, 0),
		showCaller:    true,
		showTimestamp: true,
		showBanner:    true,
		packageMap:    make(map[string]string),
		colorEnabled:  true,
		timeFormat:    "2006-01-02 15:04:05.000",
	}
}

// DefaultLogger writes to stderr. Logs are diagnostics; stdout is reserved for
// command output, so `nextdeploy status --json | jq` gets only JSON.
func DefaultLogger() *Logger {
	return New(os.Stderr, "", 0, LevelDebug)
}

// SetLevel changes the minimum level that is written.
func (l *Logger) SetLevel(level LogLevel) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.minLevel = level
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

// EnableBanner toggles the coloured level bar before each line.
func (l *Logger) EnableBanner(enable bool) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.showBanner = enable
}

// EnableColor toggles ANSI colour codes.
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
		minLevel:      l.minLevel,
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

// enabled reports whether level passes the minimum level. It takes the lock
// because SetLevel may run concurrently.
func (l *Logger) enabled(level LogLevel) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	return level >= l.minLevel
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

// Log formats msg with args, scrubs secrets and writes it at level. Caller
// info reports the function two frames up (the caller of Info, Warn, ...).
func (l *Logger) Log(level LogLevel, msg string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if level < l.minLevel {
		return
	}

	var callerInfo string

	if l.showCaller {
		_, file, line, ok := runtime.Caller(2)
		if ok {
			callerInfo = fmt.Sprintf("%s:%d", shortCallerPath(file), line)
		}
	}

	var pkgDisplay string

	if l.logger.Prefix() != "" {
		if display, exists := l.packageMap[l.logger.Prefix()]; exists {
			pkgDisplay = display + " "
		}
	}

	levelName := levelNames[level]
	levelColor := colorForLevel(level)
	levelEmoji := levelEmojis[level]
	levelBanner := levelBanners[level]
	resetColor := palette.Reset()

	if !l.colorEnabled {
		levelColor = ""
		resetColor = ""
	}

	formattedMsg := fmt.Sprintf(msg, args...)
	formattedMsg = sensitive.Scrub(formattedMsg)

	indent := strings.Repeat("  ", l.indentLevel)
	formattedMsg = indent + strings.ReplaceAll(formattedMsg, "\n", "\n"+indent)

	var logLine strings.Builder

	if l.showTimestamp {
		logLine.WriteString(palette.Muted.Wrap(time.Now().Format(l.timeFormat)) + " ")
	}

	if l.showBanner {
		fmt.Fprintf(&logLine, "%s%s%s ", levelColor, levelBanner, resetColor)
	}

	fmt.Fprintf(&logLine, "%s%s%s %s ", levelColor, levelName, resetColor, levelEmoji)

	if pkgDisplay != "" {
		logLine.WriteString(pkgDisplay)
	}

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
	os.Exit(1)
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
		minLevel:      l.minLevel,
		logger:        log.New(l.logger.Writer(), prefix, 0),
		showCaller:    l.showCaller,
		showTimestamp: l.showTimestamp,
		showBanner:    l.showBanner,
		packageMap:    make(map[string]string),
		colorEnabled:  l.colorEnabled,
		timeFormat:    l.timeFormat,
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

// Timed runs fn while drawing a spinner labelled label, then logs how long
// fn took.
func (l *Logger) Timed(label string, fn func()) {
	start := time.Now()
	done := make(chan bool)

	go func() {
		spinner := []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}
		i := 0

		for {
			select {
			case <-done:
				return
			default:
				l.mu.Lock()
				levelColor := colorForLevel(LevelInfo)
				resetColor := palette.Reset()

				if !l.colorEnabled {
					levelColor = ""
					resetColor = ""
				}

				msg := fmt.Sprintf("%s%s%s %s %s...", levelColor, levelNames[LevelInfo], resetColor, spinner[i], label)
				if l.showTimestamp {
					msg = palette.Muted.Wrap(time.Now().Format(l.timeFormat)) + " " + msg
				}

				l.logger.Print("\r" + msg)
				l.mu.Unlock()

				i = (i + 1) % len(spinner)

				time.Sleep(spinnerInterval)
			}
		}
	}()

	fn()
	close(done)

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

	fmtattedJSON := string(jsonData)
	fmt.Println("" + fmtattedJSON)
}

// Table logs rows as an aligned text table under headers, at info level,
// when level is enabled.
func (l *Logger) Table(level LogLevel, headers []string, rows [][]string) {
	if !l.enabled(level) {
		return
	}

	colWidths := make([]int, len(headers))
	for i, h := range headers {
		colWidths[i] = len(h)
	}

	for _, row := range rows {
		for i, cell := range row {
			if len(cell) > colWidths[i] {
				colWidths[i] = len(cell)
			}
		}
	}

	var table strings.Builder

	table.WriteString("\n")

	for i, h := range headers {
		fmt.Fprintf(&table, " %-*s ", colWidths[i], h)

		if i < len(headers)-1 {
			table.WriteString("│")
		}
	}

	table.WriteString("\n")

	for i, w := range colWidths {
		table.WriteString(strings.Repeat("─", w+2))

		if i < len(colWidths)-1 {
			table.WriteString("┼")
		}
	}

	table.WriteString("\n")

	for _, row := range rows {
		for i, cell := range row {
			fmt.Fprintf(&table, " %-*s ", colWidths[i], cell)

			if i < len(row)-1 {
				table.WriteString("│")
			}
		}

		table.WriteString("\n")
	}

	l.Info("%s", table.String())
}

// progressBarWidth is the number of cells in a Progress bar.
const progressBarWidth = 30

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

// Progress draws a single-line progress bar for current out of total,
// ending the line once current reaches total.
func (l *Logger) Progress(level LogLevel, current, total int, label string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if level < l.minLevel {
		return
	}

	bar, progress := progressBar(current, total)

	levelColor := colorForLevel(level)
	resetColor := palette.Reset()

	if !l.colorEnabled {
		levelColor = ""
		resetColor = ""
	}

	msg := fmt.Sprintf("%s [%s] %3.0f%% %s", label, bar, progress*100, levelEmojis[level])

	var logLine strings.Builder

	if l.showTimestamp {
		logLine.WriteString(palette.Muted.Wrap(time.Now().Format(l.timeFormat)) + " ")
	}

	fmt.Fprintf(&logLine, "%s%s%s %s %s",
		levelColor, levelNames[level], resetColor,
		levelEmojis[level], msg)

	l.logger.Print("\r" + logLine.String())

	if current >= total {
		l.logger.Println()
	}
}
