package nextcore

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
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
