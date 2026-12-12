package cmd

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v2/shared"
)

// rootTestRedirect points *target at a pipe for the duration of fn and
// returns everything written to it. It restores *target even if fn panics.
func rootTestRedirect(t *testing.T, target **os.File, body func()) string {
	t.Helper()

	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}

	original := *target
	*target = writer

	var (
		buf  bytes.Buffer
		done sync.WaitGroup
	)

	done.Go(func() {
		_, copyErr := io.Copy(&buf, reader)
		if copyErr != nil {
			t.Errorf("drain pipe: %v", copyErr)
		}
	})

	defer func() {
		*target = original
	}()

	body()

	*target = original

	closeErr := writer.Close()
	if closeErr != nil {
		t.Errorf("close pipe writer: %v", closeErr)
	}

	done.Wait()

	closeErr = reader.Close()
	if closeErr != nil {
		t.Errorf("close pipe reader: %v", closeErr)
	}

	return buf.String()
}

// rootTestCaptureOutput runs fn with os.Stdout and os.Stderr captured and
// returns what each received. Loggers made inside fn (shared.PackageLogger)
// write to the captured stderr.
func rootTestCaptureOutput(t *testing.T, fn func()) (stdout, stderr string) {
	t.Helper()

	stderr = rootTestRedirect(t, &os.Stderr, func() {
		stdout = rootTestRedirect(t, &os.Stdout, fn)
	})

	return stdout, stderr
}

// rootTestLogger is a logger whose output goes to buf.
func rootTestLogger(buf *bytes.Buffer) *shared.Logger {
	return shared.New(buf, "", 0, shared.LevelDebug)
}

// rootTestProject makes an empty project dir, writes nextdeploy.yml into it
// when yaml is not empty, and makes it the working directory and HOME for the
// rest of the test, so no real credentials or config are ever read.
func rootTestProject(t *testing.T, yaml string) {
	t.Helper()

	dir := t.TempDir()
	if yaml != "" {
		err := os.WriteFile(filepath.Join(dir, "nextdeploy.yml"), []byte(yaml), 0o600)
		if err != nil {
			t.Fatalf("write nextdeploy.yml: %v", err)
		}
	}

	t.Setenv("HOME", t.TempDir())
	t.Chdir(dir)
}

// rootTestExitCode is the exit code err makes the CLI return, or -1 for nil.
func rootTestExitCode(err error) int {
	if err == nil {
		return -1
	}

	exitErr, ok := errors.AsType[exitCodeError](err)
	if ok {
		return exitErr.code
	}

	return 1
}

func TestExitWith(t *testing.T) {
	t.Parallel()

	err := exitWith(3)
	if got := rootTestExitCode(err); got != 3 {
		t.Errorf("exit code = %d, want 3", got)
	}

	if err.Error() != "exit status 3" {
		t.Errorf("Error() = %q", err.Error())
	}
}

func TestRootColorHelpersKeepText(t *testing.T) {
	t.Parallel()

	for name, render := range map[string]func(...any) string{
		"title": title, "success": success, "warning": warning,
		"errorMsg": errorMsg, "command": command, "highlight": highlight,
	} {
		if got := render("hello"); !strings.Contains(got, "hello") {
			t.Errorf("%s(hello) = %q, want it to contain hello", name, got)
		}
	}
}

func TestNewRootCmdHasEveryCommand(t *testing.T) {
	t.Parallel()

	root := newRootCmd()
	if root.Use != cliName {
		t.Errorf("Use = %q, want %q", root.Use, cliName)
	}

	seen := map[string]bool{}
	for _, sub := range root.Commands() {
		if seen[sub.Name()] {
			t.Errorf("command %q registered twice", sub.Name())
		}

		seen[sub.Name()] = true
	}

	for _, name := range []string{
		"build", "dev", "generate-ci", "inspect", "logs", "mcp", "plan", "ship", "target",
		"types", "update", "upgrade-daemon",
	} {
		if !seen[name] {
			t.Errorf("command %q is missing from the root command", name)
		}
	}

	if !strings.Contains(rootUsageTemplate(), "{{.UseLine}}") {
		t.Error("usage template lost its UseLine")
	}

	if !strings.Contains(rootLongHelp(), "nextdeploy --help") {
		t.Error("long help lost its --help tip")
	}
}

func TestRootPersistentPreRunSilencesUsage(t *testing.T) {
	t.Parallel()

	root := newRootCmd()
	root.PersistentPreRun(root, nil)

	if !root.SilenceUsage {
		t.Error("PersistentPreRun must set SilenceUsage")
	}
}

func TestRootWelcome(t *testing.T) {
	stdout, _ := rootTestCaptureOutput(t, func() { rootWelcome(nil, nil) })
	if !strings.Contains(stdout, "Quick Start") || !strings.Contains(stdout, "nextdeploy ship") {
		t.Errorf("welcome without args = %q", stdout)
	}

	stdout, _ = rootTestCaptureOutput(t, func() { rootWelcome(nil, []string{"x"}) })
	if strings.Contains(stdout, "Quick Start") {
		t.Errorf("welcome with args must skip the quick start: %q", stdout)
	}
}

func TestHasArg(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		args []string
		want bool
	}{
		{name: "exact", args: []string{"ship", "--json"}, want: true},
		{name: "with value", args: []string{"--json=true"}, want: true},
		{name: "prefix only", args: []string{"--jsonx"}, want: false},
		{name: "absent", args: []string{"ship"}, want: false},
		{name: "empty", args: nil, want: false},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			t.Parallel()

			if got := hasArg(tcase.args, "--json"); got != tcase.want {
				t.Errorf("hasArg(%v) = %v, want %v", tcase.args, got, tcase.want)
			}
		})
	}
}

// rootTestExecute runs Execute with os.Args set to args.
func rootTestExecute(t *testing.T, args ...string) (code int, stdout string) {
	t.Helper()

	oldArgs := os.Args

	t.Cleanup(func() { os.Args = oldArgs })

	os.Args = append([]string{cliName}, args...)

	stdout, _ = rootTestCaptureOutput(t, func() { code = Execute() })

	return code, stdout
}

func TestExecute(t *testing.T) {
	rootTestProject(t, "")
	// Quiet mode: no update check goroutine, no help footer.
	t.Setenv(mcpChildEnv, "1")

	code, stdout := rootTestExecute(t, "target")
	if code != 1 {
		t.Errorf("target without nextdeploy.yml: exit code = %d, want 1 (stdout %q)", code, stdout)
	}

	code, stdout = rootTestExecute(t, "no-such-command")
	if code != 1 || !strings.Contains(stdout, "Error:") {
		t.Errorf("unknown command: code = %d, stdout = %q", code, stdout)
	}

	code, stdout = rootTestExecute(t, "inspect", "explain")
	if code != 0 || strings.Contains(stdout, "Need help?") {
		t.Errorf("quiet success: code = %d, stdout = %q", code, stdout)
	}
}

// Regression (B9): the update check used to run in an unjoined goroutine
// that printed whenever it finished. Execute now waits for it (bounded) and
// prints the notice to stderr after the command's output. A dev build makes
// no network call, so the check finishes at once with nothing to say.
func TestExecute_NotQuietWaitsForUpdateCheck(t *testing.T) {
	rootTestProject(t, "")
	t.Setenv(mcpChildEnv, "")

	oldArgs := os.Args

	t.Cleanup(func() { os.Args = oldArgs })

	os.Args = []string{cliName, "inspect", "explain"}

	var code int

	start := time.Now()
	stdout, stderr := rootTestCaptureOutput(t, func() { code = Execute() })

	if code != 0 || !strings.Contains(stdout, "Need help?") {
		t.Fatalf("code = %d, stdout = %q", code, stdout)
	}

	if strings.Contains(stderr, "Update available") {
		t.Fatalf("a dev build must not print an update notice: %q", stderr)
	}

	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("Execute took %v; the update wait must be bounded", elapsed)
	}
}
