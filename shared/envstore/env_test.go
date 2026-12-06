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

func TestStore_CRUDAndFnOptions(t *testing.T) {
	store, err := New(
		CreateFn("A", "1"),
		UpdateFn("A", "2"),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	var readVal string

	err = ReadFn("A", func(v string) error {
		readVal = v

		return nil
	})(store)
	if err != nil || readVal != "2" {
		t.Fatalf("ReadFn: got %q, err=%v", readVal, err)
	}

	err = store.Create("A", "dup")
	if !errors.Is(err, ErrKeyExists) {
		t.Fatalf("Create duplicate: err = %v, want ErrKeyExists", err)
	}

	err = store.Update("MISSING", "x")
	if !errors.Is(err, ErrKeyNotFound) {
		t.Fatalf("Update missing: err = %v, want ErrKeyNotFound", err)
	}

	_, err = store.Read("MISSING")
	if !errors.Is(err, ErrKeyNotFound) {
		t.Fatalf("Read missing: err = %v, want ErrKeyNotFound", err)
	}

	err = ReadFn("MISSING", func(string) error { return nil })(store)
	if !errors.Is(err, ErrKeyNotFound) {
		t.Fatalf("ReadFn missing: err = %v, want ErrKeyNotFound", err)
	}

	err = DeleteFn[string]("A")(store)
	if err != nil {
		t.Fatalf("DeleteFn: %v", err)
	}

	err = store.Delete("A")
	if !errors.Is(err, ErrKeyNotFound) {
		t.Fatalf("Delete removed key: err = %v, want ErrKeyNotFound", err)
	}
}

func TestNew_OptionErrorStops(t *testing.T) {
	store, err := New(CreateFn("A", 1), CreateFn("A", 2))
	if !errors.Is(err, ErrKeyExists) || store != nil {
		t.Fatalf("New with failing option = (%v, %v), want (nil, ErrKeyExists)", store, err)
	}
}

func TestStore_WithEnvFileAndGetEnv(t *testing.T) {
	envPath := writeEnv(t, "FILE_KEY=from_file\nOVERRIDE_KEY=from_file\n")

	store, err := New(WithEnvFile[string](envPath))
	if err != nil {
		t.Fatalf("New(WithEnvFile): %v", err)
	}

	_, err = store.Read("FILE_KEY")
	if err != nil {
		t.Fatalf("Read(FILE_KEY): %v", err)
	}

	t.Setenv("OVERRIDE_KEY", "from_env")

	got, err := store.GetEnv("OVERRIDE_KEY")
	if err != nil || got != "from_env" {
		t.Fatalf("GetEnv(OVERRIDE_KEY) = %q, %v; want from_env", got, err)
	}

	got, err = store.GetEnv("FILE_KEY")
	if err != nil || got != "from_file" {
		t.Fatalf("GetEnv(FILE_KEY) = %q, %v; want from_file", got, err)
	}

	_, err = store.GetEnv("ABSENT_KEY")
	if !errors.Is(err, ErrEnvNotFound) {
		t.Fatalf("GetEnv absent: err = %v, want ErrEnvNotFound", err)
	}

	_, err = New(WithEnvFile[string](filepath.Join(t.TempDir(), "nope.env")))
	if err == nil {
		t.Fatal("expected error for missing env file in WithEnvFile")
	}
}

func TestGetEnv_FileRemovedAfterLoad(t *testing.T) {
	envPath := writeEnv(t, "K=v\n")

	store, err := New(WithEnvFile[string](envPath))
	if err != nil {
		t.Fatal(err)
	}

	err = os.Remove(envPath)
	if err != nil {
		t.Fatal(err)
	}

	_, err = store.GetEnv("ENVSTORE_TEST_SURELY_UNSET")
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("GetEnv after file removal: err = %v, want not-exist", err)
	}
}

func TestGetEnv_NoFile(t *testing.T) {
	store, err := New[string]()
	if err != nil {
		t.Fatal(err)
	}

	_, err = store.GetEnv("ENVSTORE_TEST_SURELY_UNSET")
	if !errors.Is(err, ErrEnvNotFound) {
		t.Errorf("err = %v, want ErrEnvNotFound", err)
	}
}
