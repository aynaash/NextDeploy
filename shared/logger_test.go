package shared

import (
	"bytes"
	"strings"
	"sync"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/palette"
)

// plainLogger returns a logger with no timestamp, color or caller info, so
// its output is stable enough to compare byte for byte.
func plainLogger(buf *bytes.Buffer, prefix string, level LogLevel) *Logger {
	logger := New(buf, prefix, 0, level)
	logger.EnableTimestamp(false)
	logger.EnableColor(false)
	logger.EnableCallerInfo(false)

	return logger
}

func TestLogger_LevelMethodsExactOutput(t *testing.T) {
	tests := []struct {
		name string
		log  func(logger *Logger)
		want string
	}{
		{name: "trace", log: func(logger *Logger) { logger.Trace("t %d", 1) }, want: "▁▁▁▁▁ TRACE 🔍 t 1\n"},
		{name: "debug", log: func(logger *Logger) { logger.Debug("d") }, want: "▂▂▂▂▂ DEBUG 🐞 d\n"},
		{name: "info", log: func(logger *Logger) { logger.Info("i") }, want: "▃▃▃▃▃ INFO  ℹ️  i\n"},
		{name: "warn", log: func(logger *Logger) { logger.Warn("w") }, want: "▅▅▅▅▅ WARN  ⚠️  w\n"},
		{name: "error", log: func(logger *Logger) { logger.Error("e") }, want: "▆▆▆▆▆ ERROR 💥 e\n"},
		{name: "success", log: func(logger *Logger) { logger.Success("s") }, want: "▔▔▔▔▔ GOOD  ✨ s\n"},
		{name: "unknown level", log: func(logger *Logger) { logger.Log(LogLevel(42), "u") }, want: "   u\n"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var buf bytes.Buffer

			test.log(plainLogger(&buf, "", LevelTrace))

			if buf.String() != test.want {
				t.Fatalf("got %q, want %q", buf.String(), test.want)
			}
		})
	}
}

func TestLogger_FiltersBelowMinLevel(t *testing.T) {
	var buf bytes.Buffer

	logger := plainLogger(&buf, "", LevelWarn)
	logger.Info("hidden")
	logger.Table(LevelInfo, []string{"X"}, nil)
	logger.Progress(LevelInfo, 1, 2, "hidden")
	logger.JSON(LevelDebug, map[string]int{"a": 1})

	if buf.Len() != 0 {
		t.Fatalf("expected no output, got %q", buf.String())
	}

	logger.SetLevel(LevelInfo)
	logger.Info("shown")

	if !strings.Contains(buf.String(), "shown") {
		t.Fatalf("SetLevel did not lower the threshold: %q", buf.String())
	}
}

func TestLogger_ScrubsSecrets(t *testing.T) {
	var buf bytes.Buffer

	// Split so the repo's secret scanner does not flag AWS's documented fake key.
	fakeKey := "AKIA" + "IOSFODNN7EXAMPLE"
	plainLogger(&buf, "", LevelInfo).Info("key=%s", fakeKey)

	if strings.Contains(buf.String(), fakeKey) {
		t.Fatalf("secret leaked into the log: %q", buf.String())
	}
}

func TestLogger_CallerInfoPointsAtCallSite(t *testing.T) {
	var buf bytes.Buffer

	logger := New(&buf, "", 0, LevelInfo)
	logger.EnableTimestamp(false)
	logger.EnableColor(false)
	logger.Info("where am I")

	if !strings.Contains(buf.String(), "shared/logger_test.go:") {
		t.Fatalf("caller info should name this test file, got %q", buf.String())
	}
}

func TestLogger_PrefixIndentAndBanner(t *testing.T) {
	var buf bytes.Buffer

	logger := plainLogger(&buf, "pkg", LevelInfo)
	logger.RegisterPackage("pkg", "PKG")
	logger.EnableBanner(false)
	logger.Indent().Indent().Info("a\nb")

	if want := "pkgINFO  ℹ️  PKG     a\n    b\n"; buf.String() != want {
		t.Fatalf("got %q, want %q", buf.String(), want)
	}
}

func TestLogger_WithPrefixCopiesPackageMap(t *testing.T) {
	var buf bytes.Buffer

	parent := plainLogger(&buf, "", LevelInfo)
	parent.RegisterPackage("child", "CHILD")

	child := parent.WithPrefix("child")
	child.RegisterPackage("other", "OTHER")

	if _, leaked := parent.packageMap["other"]; leaked {
		t.Fatal("WithPrefix must copy the package map, not share it")
	}

	child.EnableBanner(false)
	child.Info("x")

	if want := "childINFO  ℹ️  CHILD x\n"; buf.String() != want {
		t.Fatalf("got %q, want %q", buf.String(), want)
	}
}

func TestPackageAndDefaultLogger(t *testing.T) {
	logger := PackageLogger("mypkg", "MY")
	if logger.logger.Prefix() != "mypkg" || logger.packageDisplay() != "MY " {
		t.Fatalf("prefix %q, display %q", logger.logger.Prefix(), logger.packageDisplay())
	}

	if DefaultLogger().minLevel != LevelDebug {
		t.Fatal("DefaultLogger should log from debug up")
	}
}

func TestLogger_TimestampFormat(t *testing.T) {
	var buf bytes.Buffer

	logger := plainLogger(&buf, "", LevelInfo)
	logger.EnableTimestamp(true)
	logger.SetTimeFormat("STAMP")
	logger.Info("x")

	if !strings.HasPrefix(buf.String(), palette.Muted.Wrap("STAMP")+" ") {
		t.Fatalf("expected the custom timestamp first, got %q", buf.String())
	}
}

func TestLogger_SetOutput(t *testing.T) {
	var first, second bytes.Buffer

	logger := plainLogger(&first, "", LevelInfo)
	logger.SetOutput(&second)
	logger.Info("moved")

	if first.Len() != 0 || !strings.Contains(second.String(), "moved") {
		t.Fatalf("first=%q second=%q", first.String(), second.String())
	}
}

func TestLogger_ColorSequences(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("FORCE_COLOR", "1")
	t.Setenv("COLORTERM", "truecolor")

	var buf bytes.Buffer

	logger := plainLogger(&buf, "", LevelInfo)
	logger.EnableColor(true)
	logger.Warn("w")

	if !strings.Contains(buf.String(), palette.Warn.FG()+"WARN "+palette.Reset()) {
		t.Fatalf("expected warn color around the level name, got %q", buf.String())
	}

	levelColor, resetColor := logger.levelColors(LevelFatal)
	if levelColor != palette.Error.BG() || resetColor != palette.Reset() {
		t.Fatalf("fatal colors = %q, %q", levelColor, resetColor)
	}
}

func TestColorForLevel(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("FORCE_COLOR", "1")
	t.Setenv("COLORTERM", "truecolor")

	tests := map[LogLevel]string{
		LevelTrace:    palette.Dim.FG(),
		LevelDebug:    palette.Muted.FG(),
		LevelInfo:     palette.Sand.FG(),
		LevelWarn:     palette.Warn.FG(),
		LevelSuccess:  palette.Sage.FG(),
		LevelError:    palette.Error.FG(),
		LevelFatal:    palette.Error.BG(),
		LogLevel(-1):  palette.Color{R: 0, G: 0, B: 0, Index: 0}.FG(),
		LogLevel(100): palette.Color{R: 0, G: 0, B: 0, Index: 0}.FG(),
	}
	for level, want := range tests {
		if got := colorForLevel(level); got != want {
			t.Errorf("colorForLevel(%d) = %q, want %q", level, got, want)
		}
	}
}

func TestStyleFor(t *testing.T) {
	tests := map[LogLevel]levelStyle{
		LevelTrace:   {name: "TRACE", emoji: "🔍", banner: "▁▁▁▁▁"},
		LevelDebug:   {name: "DEBUG", emoji: "🐞", banner: "▂▂▂▂▂"},
		LevelInfo:    {name: "INFO ", emoji: "ℹ️ ", banner: "▃▃▃▃▃"},
		LevelWarn:    {name: "WARN ", emoji: "⚠️ ", banner: "▅▅▅▅▅"},
		LevelSuccess: {name: "GOOD ", emoji: "✨", banner: "▔▔▔▔▔"},
		LevelError:   {name: "ERROR", emoji: "💥", banner: "▆▆▆▆▆"},
		LevelFatal:   {name: "FATAL", emoji: "☠️ ", banner: "▇▇▇▇▇"},
		LogLevel(9):  {name: "", emoji: "", banner: ""},
	}
	for level, want := range tests {
		if got := styleFor(level); got != want {
			t.Errorf("styleFor(%d) = %+v, want %+v", level, got, want)
		}
	}
}

func TestShortCallerPathAndIndentLines(t *testing.T) {
	if got := shortCallerPath("/a/b/c/d/e.go"); got != "c/d/e.go" {
		t.Fatalf("shortCallerPath = %q", got)
	}

	if got := shortCallerPath("d/e.go"); got != "d/e.go" {
		t.Fatalf("short paths stay as-is, got %q", got)
	}

	if got := indentLines("a\nb", 1); got != "  a\n  b" {
		t.Fatalf("indentLines = %q", got)
	}

	if got := indentLines("a", 0); got != "a" {
		t.Fatalf("depth 0 must not indent, got %q", got)
	}
}

func TestLogger_CallerInfoDisabled(t *testing.T) {
	logger := plainLogger(&bytes.Buffer{}, "", LevelInfo)
	if got := logger.callerInfo(); got != "" {
		t.Fatalf("callerInfo with caller info off = %q", got)
	}

	if got := logger.packageDisplay(); got != "" {
		t.Fatalf("packageDisplay without a prefix = %q", got)
	}

	unregistered := plainLogger(&bytes.Buffer{}, "nobody", LevelInfo)
	if got := unregistered.packageDisplay(); got != "" {
		t.Fatalf("packageDisplay for an unregistered prefix = %q", got)
	}
}

func TestLogger_TableExactOutput(t *testing.T) {
	var buf bytes.Buffer

	logger := plainLogger(&buf, "", LevelInfo)
	logger.EnableBanner(false)
	logger.Table(LevelInfo, []string{"NAME", "STATUS"}, [][]string{{"web", "running"}, {"api-server", "x"}})

	want := "INFO  ℹ️  \n" +
		" NAME       │ STATUS  \n" +
		"────────────┼─────────\n" +
		" web        │ running \n" +
		" api-server │ x       \n\n"
	if buf.String() != want {
		t.Fatalf("got\n%q\nwant\n%q", buf.String(), want)
	}
}

// Regression: a row with more cells than headers indexed past the end of
// the column widths and panicked.
func TestLogger_TableRowLongerThanHeaders(t *testing.T) {
	var buf bytes.Buffer

	logger := plainLogger(&buf, "", LevelInfo)
	logger.Table(LevelInfo, []string{"A"}, [][]string{{"1", "extra"}})

	if !strings.Contains(buf.String(), " 1 │ extra ") {
		t.Fatalf("extra cell missing: %q", buf.String())
	}
}

func TestColumnWidths(t *testing.T) {
	got := columnWidths([]string{"ab", "c"}, [][]string{{"a", "cdef"}, {"abc"}, {"", "", "xy"}})

	want := []int{3, 4, 2}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

func TestWriteTableRowAndRule(t *testing.T) {
	var table strings.Builder

	writeTableRow(&table, []string{"a", "b"}, []int{2, 1})
	writeTableRule(&table, []int{2, 1})

	if want := " a  │ b \n────┼───\n"; table.String() != want {
		t.Fatalf("got %q, want %q", table.String(), want)
	}
}

func TestProgressBar(t *testing.T) {
	tests := []struct {
		name      string
		current   int
		total     int
		wantFull  int
		wantRatio float64
	}{
		{name: "empty", current: 0, total: 10, wantFull: 0, wantRatio: 0},
		{name: "half", current: 5, total: 10, wantFull: 15, wantRatio: 0.5},
		{name: "done", current: 10, total: 10, wantFull: 30, wantRatio: 1},
		{name: "over total is clamped", current: 15, total: 10, wantFull: 30, wantRatio: 1.5},
		{name: "negative is clamped", current: -5, total: 10, wantFull: 0, wantRatio: -0.5},
		{name: "zero total", current: 0, total: 0, wantFull: 30, wantRatio: 1},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			bar, ratio := progressBar(test.current, test.total)
			if ratio != test.wantRatio {
				t.Fatalf("ratio = %v, want %v", ratio, test.wantRatio)
			}

			if strings.Count(bar, "█") != test.wantFull || strings.Count(bar, "░") != progressBarWidth-test.wantFull {
				t.Fatalf("bar = %q, want %d filled cells", bar, test.wantFull)
			}
		})
	}
}

func TestLogger_ProgressOutput(t *testing.T) {
	var buf bytes.Buffer

	logger := plainLogger(&buf, "", LevelInfo)
	logger.Progress(LevelInfo, 5, 10, "upload")

	bar, _ := progressBar(5, 10)
	if want := "\rINFO  ℹ️  upload [" + bar + "]  50% ℹ️ \n"; buf.String() != want {
		t.Fatalf("got %q, want %q", buf.String(), want)
	}

	buf.Reset()
	logger.Progress(LevelInfo, 12, 10, "upload")

	if !strings.HasSuffix(buf.String(), "120% ℹ️ \n\n") {
		t.Fatalf("finished progress should end the line, got %q", buf.String())
	}
}

func TestLogger_Timed(t *testing.T) {
	var buf bytes.Buffer

	logger := plainLogger(&buf, "", LevelInfo)
	ran := false

	logger.Timed("build", func() { ran = true })

	if !ran {
		t.Fatal("Timed did not run the work")
	}

	out := buf.String()

	clearAt := strings.LastIndex(out, "\r\033[K")
	if clearAt < 0 {
		t.Fatalf("missing line clear: %q", out)
	}

	// The spinner has stopped before the clear, so only the summary follows.
	tail := out[clearAt:]
	if strings.Contains(tail, "build...") || !strings.Contains(tail, "build completed in ") {
		t.Fatalf("unexpected output after clear: %q", tail)
	}
}

func TestLogger_DrawSpinnerFrame(t *testing.T) {
	var buf bytes.Buffer

	logger := plainLogger(&buf, "", LevelInfo)
	logger.drawSpinnerFrame("work", "⠋")

	if want := "\rINFO  ⠋ work...\n"; buf.String() != want {
		t.Fatalf("got %q, want %q", buf.String(), want)
	}

	buf.Reset()
	logger.EnableTimestamp(true)
	logger.SetTimeFormat("T")
	logger.drawSpinnerFrame("work", "⠙")

	if !strings.HasPrefix(buf.String(), "\r"+palette.Muted.Wrap("T")+" ") {
		t.Fatalf("expected timestamp prefix, got %q", buf.String())
	}
}

func TestLogger_JSONMarshalError(t *testing.T) {
	var buf bytes.Buffer

	logger := plainLogger(&buf, "", LevelInfo)
	logger.JSON(LevelInfo, make(chan int))

	if !strings.Contains(buf.String(), "Failed to marshal JSON") {
		t.Fatalf("expected a marshal error log, got %q", buf.String())
	}
}

func TestLogger_ConcurrentUse(t *testing.T) {
	var buf bytes.Buffer

	logger := plainLogger(&buf, "", LevelInfo)

	var group sync.WaitGroup
	for range 8 {
		group.Go(func() {
			logger.SetLevel(LevelInfo)
			logger.Info("x")
			logger.Progress(LevelInfo, 1, 2, "p")
		})
	}

	group.Wait()

	if strings.Count(buf.String(), "INFO  ℹ️  x") != 8 {
		t.Fatalf("lost log lines: %q", buf.String())
	}
}
