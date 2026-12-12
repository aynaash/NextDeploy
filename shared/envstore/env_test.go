package envstore

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeEnv(t *testing.T, content string) string {
	t.Helper()

	envPath := filepath.Join(t.TempDir(), ".env")

	err := os.WriteFile(envPath, []byte(content), 0o600)
	if err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	return envPath
}

func TestReadEnvFile(t *testing.T) {
	envPath := writeEnv(t,
		"# comment\n\nFOO=bar\n  SPACED = hello world  \nMALFORMED_LINE\nURL=https://example.com?a=1&b=2\n")

	got, err := ReadEnvFile(envPath)
	if err != nil {
		t.Fatalf("ReadEnvFile: %v", err)
	}

	want := map[string]string{
		"FOO":    "bar",
		"SPACED": "hello world",
		"URL":    "https://example.com?a=1&b=2",
	}
	if len(got) != len(want) {
		t.Fatalf("got %d entries, want %d: %v", len(got), len(want), got)
	}

	for key, value := range want {
		if got[key] != value {
			t.Errorf("got[%q] = %q, want %q", key, got[key], value)
		}
	}
}

// Callers (cli/internal/serverless/core) skip a missing .env with
// errors.Is(err, fs.ErrNotExist), so the wrapped error must still match it.
func TestReadEnvFile_MissingIsNotExist(t *testing.T) {
	_, err := ReadEnvFile(filepath.Join(t.TempDir(), "missing.env"))
	if err == nil {
		t.Fatal("expected error reading missing env file")
	}

	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("errors.Is(%v, fs.ErrNotExist) = false; callers would warn on a missing .env", err)
	}

	if !strings.Contains(err.Error(), "missing.env") {
		t.Errorf("error %q does not name the file", err)
	}
}

func TestReadEnvFile_ScanError(t *testing.T) {
	// A single line longer than bufio.MaxScanTokenSize makes the scanner fail.
	envPath := writeEnv(t, "KEY="+strings.Repeat("x", 70*1024)+"\n")

	_, err := ReadEnvFile(envPath)
	if err == nil || !strings.Contains(err.Error(), "read env file") {
		t.Errorf("err = %v, want scan error", err)
	}
}

func TestParseEnvLine(t *testing.T) {
	tests := []struct {
		raw       string
		wantKey   string
		wantValue string
		wantOK    bool
	}{
		{raw: "A=1", wantKey: "A", wantValue: "1", wantOK: true},
		{raw: "  B = two words  ", wantKey: "B", wantValue: "two words", wantOK: true},
		{raw: "C=x=y", wantKey: "C", wantValue: "x=y", wantOK: true},
		{raw: "EMPTY=", wantKey: "EMPTY", wantValue: "", wantOK: true},
		{raw: "", wantKey: "", wantValue: "", wantOK: false},
		{raw: "   ", wantKey: "", wantValue: "", wantOK: false},
		{raw: "# A=1", wantKey: "", wantValue: "", wantOK: false},
		{raw: "NOEQUALS", wantKey: "", wantValue: "", wantOK: false},
		// Quotes, export and inline comments, as dotenv (and next dev) read them.
		{raw: `API_KEY="abc"`, wantKey: "API_KEY", wantValue: "abc", wantOK: true},
		{raw: `S='a #b'`, wantKey: "S", wantValue: "a #b", wantOK: true},
		{raw: `D="line1\nline2 \"q\""`, wantKey: "D", wantValue: "line1\nline2 \"q\"", wantOK: true},
		{raw: `S2='raw\n'`, wantKey: "S2", wantValue: `raw\n`, wantOK: true},
		{raw: `Q="abc" # note`, wantKey: "Q", wantValue: "abc", wantOK: true},
		{raw: "export A=b", wantKey: "A", wantValue: "b", wantOK: true},
		{raw: "export  E = \"v\"", wantKey: "E", wantValue: "v", wantOK: true},
		{raw: "U=plain # comment", wantKey: "U", wantValue: "plain", wantOK: true},
		{raw: "H=a#b", wantKey: "H", wantValue: "a#b", wantOK: true},
		{raw: `OPEN="abc`, wantKey: "OPEN", wantValue: `"abc`, wantOK: true},
		{raw: "exported=1", wantKey: "exported", wantValue: "1", wantOK: true},
	}

	for _, testCase := range tests {
		t.Run(testCase.raw, func(t *testing.T) {
			key, value, ok := parseEnvLine(testCase.raw)
			if key != testCase.wantKey || value != testCase.wantValue || ok != testCase.wantOK {
				t.Errorf("parseEnvLine(%q) = (%q, %q, %v), want (%q, %q, %v)",
					testCase.raw, key, value, ok, testCase.wantKey, testCase.wantValue, testCase.wantOK)
			}
		})
	}
}
