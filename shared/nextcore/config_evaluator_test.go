package nextcore

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// installFakeConfigEvalRuntime writes an executable shell script named name
// into dir. The script body receives the same argv as the real runtime:
// $1 = "-e", $2 = the JS source, $3 = the config path.
func installFakeConfigEvalRuntime(t *testing.T, dir, name, body string) {
	t.Helper()

	if runtime.GOOS == "windows" {
		t.Skip("fake runtimes are POSIX shell scripts")
	}

	script := "#!/bin/sh\n" + body + "\n"

	err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o700) //nolint:gosec // G306: test fake must be executable.
	if err != nil {
		t.Fatal(err)
	}
}

func TestEvaluateConfigViaRuntime_NoRuntimeOnPath(t *testing.T) {
	t.Setenv("PATH", t.TempDir())

	_, err := evaluateConfigViaRuntime(filepath.Join(t.TempDir(), "next.config.mjs"))
	if !errors.Is(err, errNoConfigEvalRuntime) {
		t.Fatalf("err = %v, want errNoConfigEvalRuntime", err)
	}
}

func TestEvaluateConfigViaRuntime_PrefersBunAndDecodesNumbers(t *testing.T) {
	binDir := t.TempDir()
	installFakeConfigEvalRuntime(t, binDir, "bun",
		`printf '{"runtime":"bun","flag":"%s","path":"%s","port":3000}' "$1" "$3"`)
	installFakeConfigEvalRuntime(t, binDir, "node", `printf '{"runtime":"node"}'`)
	t.Setenv("PATH", binDir)

	configPath := filepath.Join(t.TempDir(), "next.config.mjs")

	got, err := evaluateConfigViaRuntime(configPath)
	if err != nil {
		t.Fatalf("evaluateConfigViaRuntime: %v", err)
	}

	if got["runtime"] != "bun" {
		t.Errorf("runtime = %v, want bun", got["runtime"])
	}

	if got["flag"] != "-e" {
		t.Errorf("first arg = %v, want -e", got["flag"])
	}

	if got["path"] != configPath {
		t.Errorf("config path arg = %v, want %s", got["path"], configPath)
	}

	if port, ok := got["port"].(json.Number); !ok || port.String() != "3000" {
		t.Errorf("port = %#v, want json.Number(3000)", got["port"])
	}
}

func TestEvaluateConfigViaRuntime_FallsBackToNode(t *testing.T) {
	binDir := t.TempDir()
	installFakeConfigEvalRuntime(t, binDir, "node", `printf '{"runtime":"node"}'`)
	t.Setenv("PATH", binDir)

	got, err := evaluateConfigViaRuntime("next.config.js")
	if err != nil {
		t.Fatalf("evaluateConfigViaRuntime: %v", err)
	}

	if got["runtime"] != "node" {
		t.Errorf("runtime = %v, want node", got["runtime"])
	}
}

func TestEvaluateConfigViaRuntime_RuntimeFailureIncludesStderr(t *testing.T) {
	binDir := t.TempDir()
	installFakeConfigEvalRuntime(t, binDir, "bun",
		`printf 'partial'; printf 'Config Eval Error: boom' >&2; exit 1`)
	t.Setenv("PATH", binDir)

	_, err := evaluateConfigViaRuntime("next.config.mjs")
	if err == nil {
		t.Fatal("expected an error from a failing runtime")
	}

	msg := err.Error()
	for _, want := range []string{"failed to evaluate config via", "Output: partial", "Stderr: Config Eval Error: boom"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q does not contain %q", msg, want)
		}
	}
}

func TestEvaluateConfigViaRuntime_InvalidJSON(t *testing.T) {
	binDir := t.TempDir()
	installFakeConfigEvalRuntime(t, binDir, "bun", `printf 'not json'`)
	t.Setenv("PATH", binDir)

	_, err := evaluateConfigViaRuntime("next.config.mjs")
	if err == nil || !strings.Contains(err.Error(), "failed to parse JSON from config evaluator") {
		t.Fatalf("err = %v, want JSON parse error", err)
	}
}

func TestRunConfigEvaluatorScript_CanceledContext(t *testing.T) {
	binDir := t.TempDir()
	installFakeConfigEvalRuntime(t, binDir, "bun", `printf '{}'`)
	t.Setenv("PATH", binDir)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := runConfigEvaluatorScript(ctx, "ignored", "next.config.mjs")
	if err == nil {
		t.Fatal("expected an error when the context is already canceled")
	}
}

// requireNode puts only the real node binary on PATH, or skips.
func requireNode(t *testing.T) {
	t.Helper()

	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}

	binDir := t.TempDir()

	err = os.Symlink(nodePath, filepath.Join(binDir, "node"))
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", binDir)
}

// evalWithin runs evaluate in a goroutine and fails the test if it has not
// returned after limit: before the fix such a config hung the build forever.
func evalWithin(t *testing.T, limit time.Duration, evaluate func() error) error {
	t.Helper()

	done := make(chan error, 1)

	go func() { done <- evaluate() }()

	select {
	case err := <-done:
		return err
	case <-time.After(limit):
		t.Fatalf("config evaluation still running after %s", limit)

		return nil
	}
}

// A config that leaves a timer or socket open keeps node alive after it has
// printed the JSON; the evaluator must not wait for the event loop to drain.
func TestEvaluateConfigViaRuntime_OpenHandleDoesNotHang(t *testing.T) {
	requireNode(t)

	configPath := filepath.Join(t.TempDir(), "next.config.mjs")

	err := os.WriteFile(configPath, []byte("setInterval(() => {}, 1000);\nexport default { distDir: 'build' };\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	var got map[string]any

	err = evalWithin(t, 20*time.Second, func() error {
		var evalErr error

		got, evalErr = evaluateConfigViaRuntime(configPath)

		return evalErr
	})
	if err != nil {
		t.Fatalf("evaluateConfigViaRuntime: %v", err)
	}

	if got["distDir"] != "build" {
		t.Fatalf("distDir = %v, want build", got["distDir"])
	}
}

// A config that never settles is stopped by the timeout instead of hanging.
func TestEvaluateConfigWithin_NeverSettlesTimesOut(t *testing.T) {
	requireNode(t)

	configPath := filepath.Join(t.TempDir(), "next.config.mjs")

	err := os.WriteFile(configPath,
		[]byte("export default new Promise(() => { setInterval(() => {}, 1000); });\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = evalWithin(t, 20*time.Second, func() error {
		_, evalErr := evaluateConfigWithin(configPath, time.Second)

		return evalErr
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded", err)
	}
}
