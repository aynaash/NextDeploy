package envstore

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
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

// A line longer than bufio's 64 KiB token limit (a bundled certificate, a
// large JSON value) is read like any other.
func TestReadEnvFile_LongValue(t *testing.T) {
	long := strings.Repeat("x", 70*1024)
	envPath := writeEnv(t, "KEY="+long+"\n")

	got, err := ReadEnvFile(envPath)
	if err != nil {
		t.Fatalf("ReadEnvFile: %v", err)
	}

	if got["KEY"] != long {
		t.Errorf("KEY has %d bytes, want %d", len(got["KEY"]), len(long))
	}
}

// parseDotenv must read a file the way Next.js does (@next/env uses the
// dotenv package): quotes are removed, `export` is dropped, inline comments
// are cut from unquoted values, and double-quoted values expand \n. The
// values deployed as secrets otherwise differ from what `next dev` reads.
func TestParseDotenv(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want map[string]string
	}{
		{name: "plain", src: "A=1", want: map[string]string{"A": "1"}},
		{name: "spaces", src: "  B = two words  ", want: map[string]string{"B": "two words"}},
		{name: "equals in value", src: "C=x=y", want: map[string]string{"C": "x=y"}},
		{name: "empty", src: "EMPTY=", want: map[string]string{"EMPTY": ""}},
		{name: "blank and comment", src: "\n   \n# A=1\n", want: map[string]string{}},
		{name: "no equals", src: "NOEQUALS", want: map[string]string{}},
		{name: "double quoted", src: `A="quoted value"`, want: map[string]string{"A": "quoted value"}},
		{name: "single quoted", src: `A='it is'`, want: map[string]string{"A": "it is"}},
		{name: "backtick quoted", src: "A=`tick`", want: map[string]string{"A": "tick"}},
		{name: "export prefix", src: "export B=1", want: map[string]string{"B": "1"}},
		{name: "inline comment", src: "A=value # note", want: map[string]string{"A": "value"}},
		{name: "hash inside quotes", src: `A="pa#ss" # note`, want: map[string]string{"A": "pa#ss"}},
		{name: "escaped newline in double quotes", src: `A="l1\nl2"`, want: map[string]string{"A": "l1\nl2"}},
		{name: "escaped newline in single quotes stays", src: `A='l1\nl2'`, want: map[string]string{"A": `l1\nl2`}},
		{
			name: "multi-line quoted value",
			src:  "KEY=\"-----BEGIN KEY-----\nabc\n-----END KEY-----\"\nNEXT=2\n",
			want: map[string]string{"KEY": "-----BEGIN KEY-----\nabc\n-----END KEY-----", "NEXT": "2"},
		},
		{name: "crlf", src: "A=1\r\nB=\"2\"\r\n", want: map[string]string{"A": "1", "B": "2"}},
		{name: "url with query", src: "URL=https://example.com?a=1&b=2", want: map[string]string{"URL": "https://example.com?a=1&b=2"}},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			got := parseDotenv(testCase.src)
			if len(got) != len(testCase.want) {
				t.Fatalf("parseDotenv(%q) = %q, want %q", testCase.src, got, testCase.want)
			}

			for key, value := range testCase.want {
				if got[key] != value {
					t.Errorf("parseDotenv(%q)[%q] = %q, want %q", testCase.src, key, got[key], value)
				}
			}
		})
	}
}

// Pairs keeps file order, reports a repeated key once with its last value,
// and keeps a quoted value that spans lines whole.
func TestPairs(t *testing.T) {
	t.Parallel()

	got := Pairs("B=1\nPEM=\"-----BEGIN-----\nabc\n-----END-----\"\nA=2\nB=3\n")
	want := [][2]string{{"B", "3"}, {"PEM", "-----BEGIN-----\nabc\n-----END-----"}, {"A", "2"}}

	if !reflect.DeepEqual(got, want) {
		t.Errorf("Pairs() = %q, want %q", got, want)
	}
}
