package logs

import (
	"bytes"
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/palette"
)

var errTestWrite = errors.New("test write failure")

// failingWriter fails every write after allowed successful ones, counting calls.
type failingWriter struct {
	allowed int
	calls   int
}

func (w *failingWriter) Write(data []byte) (int, error) {
	w.calls++
	if w.calls > w.allowed {
		return 0, errTestWrite
	}

	return len(data), nil
}

func newPlainAggregator(out *bytes.Buffer) *LogAggregator {
	agg := NewAggregator(out, "demo")
	agg.ShowTimestamp = false

	return agg
}

func TestNewAggregator_Defaults(t *testing.T) {
	var out bytes.Buffer

	agg := NewAggregator(&out, "demo")
	if agg.Out != &out || agg.AppName != "demo" || !agg.ShowTimestamp {
		t.Errorf("NewAggregator() = %+v", agg)
	}
}

func TestWriteSource(t *testing.T) {
	t.Setenv("NO_COLOR", "1")

	cases := []struct {
		name   string
		source LogSource
		input  string
		want   string
	}{
		{
			name:   "blank lines skipped",
			source: SourceDaemon,
			input:  "\n  \nhello\n\n",
			want:   "DAEMON  hello\n",
		},
		{
			name:   "journal metadata stripped",
			source: SourceDaemon,
			input:  "Mar 05 19:39:47 web-1 nextdeployd[812]: started",
			want:   "DAEMON  started\n",
		},
		{
			name:   "app error line gets owner badge",
			source: SourceApp,
			input:  "TypeError: Cannot read properties of undefined",
			want:   "APP     [APP] TypeError: Cannot read properties of undefined\n",
		},
		{
			name:   "app error with unknown owner gets no badge",
			source: SourceApp,
			input:  "unhandled weirdness",
			want:   "APP     unhandled weirdness\n",
		},
		{
			name:   "non-app error line gets no badge",
			source: SourceWAF,
			input:  "TypeError: blocked",
			want:   "WAF     TypeError: blocked\n",
		},
		{
			name:   "audit json success",
			source: SourceAudit,
			input:  `{"CommandType":"Deploy","Result":"true"}`,
			want:   "AUDIT   Command: Deploy -> SUCCESS\n",
		},
		{
			name:   "audit json failure",
			source: SourceAudit,
			input:  `{"CommandType":"Deploy","Result":"false"}`,
			want:   "AUDIT   Command: Deploy -> FAILED\n",
		},
		{
			name:   "audit json without command type unchanged",
			source: SourceAudit,
			input:  `{"other":1}`,
			want:   "AUDIT   {\"other\":1}\n",
		},
		{
			name:   "multiple lines",
			source: SourceApp,
			input:  "one\ntwo",
			want:   "APP     one\nAPP     two\n",
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			var out bytes.Buffer

			written, err := newPlainAggregator(&out).WriteSource(testCase.source, []byte(testCase.input))
			if err != nil {
				t.Fatalf("WriteSource() error = %v", err)
			}

			if written != len(testCase.input) {
				t.Errorf("WriteSource() n = %d, want %d", written, len(testCase.input))
			}

			if out.String() != testCase.want {
				t.Errorf("WriteSource() output = %q, want %q", out.String(), testCase.want)
			}
		})
	}
}

func TestWriteSource_Timestamp(t *testing.T) {
	t.Setenv("NO_COLOR", "1")

	var out bytes.Buffer

	_, err := NewAggregator(&out, "demo").WriteSource(SourceApp, []byte("ready"))
	if err != nil {
		t.Fatalf("WriteSource() error = %v", err)
	}

	if !regexp.MustCompile(`^\d{2}:\d{2}:\d{2} APP {5}ready\n$`).MatchString(out.String()) {
		t.Errorf("timestamped output = %q", out.String())
	}
}

func TestWriteSource_WriteErrorIsWrapped(t *testing.T) {
	t.Setenv("NO_COLOR", "1")

	agg := NewAggregator(&failingWriter{allowed: 0, calls: 0}, "demo")

	written, err := agg.WriteSource(SourceApp, []byte("line"))
	if !errors.Is(err, errTestWrite) {
		t.Fatalf("WriteSource() error = %v, want wrapping errTestWrite", err)
	}

	if written != 0 {
		t.Errorf("WriteSource() n = %d on error, want 0", written)
	}

	if !strings.Contains(err.Error(), "write APP log line") {
		t.Errorf("error lacks context: %v", err)
	}
}

func TestGetWriter(t *testing.T) {
	t.Setenv("NO_COLOR", "1")

	var out bytes.Buffer

	writer := newPlainAggregator(&out).GetWriter(SourceWAF)

	written, err := writer.Write([]byte("blocked\n"))
	if err != nil || written != len("blocked\n") {
		t.Fatalf("Write() = (%d, %v)", written, err)
	}

	if out.String() != "WAF     blocked\n" {
		t.Errorf("GetWriter output = %q", out.String())
	}
}

func TestSourceColor(t *testing.T) {
	cases := []struct {
		source LogSource
		want   palette.Color
	}{
		{SourceApp, palette.Amber},
		{SourceAudit, palette.Sand},
		{SourceWAF, palette.Error},
		{SourceDaemon, palette.Sage},
		{LogSource("OTHER"), palette.Color{R: 0, G: 0, B: 0, Index: 0}},
	}

	for _, testCase := range cases {
		if got := sourceColor(testCase.source); got != testCase.want {
			t.Errorf("sourceColor(%q) = %+v, want %+v", testCase.source, got, testCase.want)
		}
	}
}

func TestLooksLikeAppErrorLine(t *testing.T) {
	cases := []struct {
		line string
		want bool
	}{
		{"⨯ boom", true},
		{"Error: x", true},
		{"[nextcompile handler]", true},
		{"ReferenceError: y", true},
		{"SyntaxError", true},
		{"RangeError", true},
		{"ENOENT", true},
		{"at externalRequire", true},
		{"unhandled rejection", true},
		{"✓ Ready in 200ms", false},
		{"GET / 200", false},
	}

	for _, testCase := range cases {
		if got := looksLikeAppErrorLine(testCase.line); got != testCase.want {
			t.Errorf("looksLikeAppErrorLine(%q) = %v, want %v", testCase.line, got, testCase.want)
		}
	}
}

func TestColorizeNextJS(t *testing.T) {
	t.Setenv("NO_COLOR", "1")

	plain := "▲ Next.js ✓ Ready - Local: http://localhost:3000"
	if got := colorizeNextJS(plain); got != plain {
		t.Errorf("colorizeNextJS with NO_COLOR = %q, want unchanged", got)
	}

	t.Setenv("NO_COLOR", "")
	t.Setenv("FORCE_COLOR", "1")

	colored := colorizeNextJS("⨯ see https://x.org/a")
	if !strings.Contains(colored, "\033[4m") || !strings.Contains(colored, "https://x.org/a") {
		t.Errorf("colorizeNextJS should underline URLs, got %q", colored)
	}
}

func TestFormatAuditJSON(t *testing.T) {
	t.Setenv("NO_COLOR", "1")

	cases := []struct {
		in   string
		want string
	}{
		{`{"CommandType":"Run","Result":"true"}`, "Command: Run -> SUCCESS"},
		{`{"CommandType":"Run","Result":"false"}`, "Command: Run -> FAILED"},
		{`{"CommandType": 5}`, `{"CommandType": 5}`},
		{`{"x":1}`, `{"x":1}`},
	}

	for _, testCase := range cases {
		if got := formatAuditJSON(testCase.in); got != testCase.want {
			t.Errorf("formatAuditJSON(%q) = %q, want %q", testCase.in, got, testCase.want)
		}
	}
}
