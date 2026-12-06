package sensitive

import (
	"errors"
	"io"
	"os"
	"strings"
	"testing"
)

var errBrokenPipe = errors.New("broken pipe")

// failingWriter rejects every write.
type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errBrokenPipe }

func TestWriteScrubbed_WrapsWriteError(t *testing.T) {
	t.Parallel()

	_, err := Fprintf(failingWriter{}, "x=%d", 1)
	if !errors.Is(err, errBrokenPipe) {
		t.Fatalf("Fprintf error = %v, want wrapped errBrokenPipe", err)
	}
}

// captureStdout runs body with os.Stdout redirected and returns what it wrote.
func captureStdout(t *testing.T, body func()) string {
	t.Helper()

	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}

	original := os.Stdout
	os.Stdout = writer

	defer func() { os.Stdout = original }()

	body()

	err = writer.Close()
	if err != nil {
		t.Fatalf("close pipe writer: %v", err)
	}

	out, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("read pipe: %v", err)
	}

	err = reader.Close()
	if err != nil {
		t.Fatalf("close pipe reader: %v", err)
	}

	return string(out)
}

// Mutates os.Stdout and the global registry, so not parallel.
func TestStdoutPrinters(t *testing.T) {
	t.Cleanup(Clear)
	Clear()
	Register("stdout-secret-value")

	out := captureStdout(t, func() {
		for _, write := range []func() (int, error){
			func() (int, error) { return Print("a=", "stdout-secret-value") },
			func() (int, error) { return Println(" b=", "stdout-secret-value") },
			func() (int, error) { return Printf("c=%s", "stdout-secret-value") },
		} {
			_, err := write()
			if err != nil {
				t.Errorf("print: %v", err)
			}
		}
	})

	if strings.Contains(out, "stdout-secret-value") {
		t.Fatalf("secret leaked to stdout: %q", out)
	}

	if strings.Count(out, redaction) != 3 {
		t.Errorf("want 3 redactions on stdout, got %q", out)
	}
}

// Mutates the global registry, so not parallel.
func TestScrub_FastPathAndShortValues(t *testing.T) {
	t.Cleanup(Clear)
	Clear()

	if got := Scrub("plain log line"); got != "plain log line" {
		t.Errorf("Scrub on empty registry changed the line: %q", got)
	}

	Register("short")

	if got := Scrub("a short id"); got != "a short id" {
		t.Errorf("values under minRedactLen must not be registered, got %q", got)
	}
}
