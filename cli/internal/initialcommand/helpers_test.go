package initialcommand

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"

	"github.com/aynaash/nextdeploy/v2/shared"
)

var (
	errScriptedPrompt = errors.New("scripted prompt failure")
	errNoAnswer       = errors.New("fake prompter has no scripted answer left")
)

// fakePrompter answers prompts from a script and records what was asked.
type fakePrompter struct {
	selects  []string
	confirms []bool
	err      error
	asked    []string
}

func (f *fakePrompter) Select(message string, _ []string) (string, error) {
	f.asked = append(f.asked, message)
	if f.err != nil {
		return "", f.err
	}

	if len(f.selects) == 0 {
		return "", errNoAnswer
	}

	answer := f.selects[0]
	f.selects = f.selects[1:]

	return answer, nil
}

func (f *fakePrompter) Confirm(message string, _ bool) (bool, error) {
	f.asked = append(f.asked, message)
	if f.err != nil {
		return false, f.err
	}

	if len(f.confirms) == 0 {
		return false, errNoAnswer
	}

	answer := f.confirms[0]
	f.confirms = f.confirms[1:]

	return answer, nil
}

// newFakePrompter scripts the select and confirm answers, in order.
func newFakePrompter(selects []string, confirms []bool) *fakePrompter {
	return &fakePrompter{selects: selects, confirms: confirms, err: nil, asked: nil}
}

// failingPrompter fails every prompt with errScriptedPrompt.
func failingPrompter() *fakePrompter {
	return &fakePrompter{selects: nil, confirms: nil, err: errScriptedPrompt, asked: nil}
}

// newTestRunner returns a runner whose log output is captured in the buffer.
func newTestRunner(prompt prompter) (initRunner, *bytes.Buffer) {
	var buf bytes.Buffer

	log := shared.New(&buf, "", 0, shared.LevelDebug)

	return initRunner{log: log, prompt: prompt}, &buf
}

// newInitCmd builds a command carrying the flags `nextdeploy init` registers.
func newInitCmd(target, platform, mode, db string) *cobra.Command {
	cmd := &cobra.Command{}
	cmd.Flags().String("target", target, "")
	cmd.Flags().String("platform", platform, "")
	cmd.Flags().String("mode", mode, "")
	cmd.Flags().String("db", db, "")

	return cmd
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()

	err := os.WriteFile(path, []byte(content), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

func readTestFile(t *testing.T, path string) string {
	t.Helper()

	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}

	return string(data)
}

func mkdirTest(t *testing.T, path string) {
	t.Helper()

	err := os.MkdirAll(path, 0o750)
	if err != nil {
		t.Fatal(err)
	}
}

// chdirWithNextApp switches into a fresh temp dir holding a Next.js package.json.
func chdirWithNextApp(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()
	t.Chdir(dir)
	writeTestFile(t, filepath.Join(dir, "package.json"), nextPackageJSON)

	return dir
}
