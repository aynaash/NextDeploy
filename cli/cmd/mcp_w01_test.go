package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var errMCPTestStdoutClosed = errors.New("stdout closed")

// mcpTestFailWriter refuses every write, like a closed stdout.
type mcpTestFailWriter struct{}

func (mcpTestFailWriter) Write([]byte) (int, error) { return 0, errMCPTestStdoutClosed }

// mcpTestFlag reports whether payload[key] is the boolean true.
func mcpTestFlag(payload map[string]any, key string) bool {
	value, ok := payload[key].(bool)

	return ok && value
}

// mcpTestFrame wraps body in LSP-style Content-Length framing.
func mcpTestFrame(body string) string {
	return fmt.Sprintf("Content-Length: %d\r\nContent-Type: application/json\r\n\r\n%s", len(body), body)
}

// mcpTestServe feeds input to a fresh server and returns its replies.
func mcpTestServe(t *testing.T, input string) []rpcReply {
	t.Helper()

	var out bytes.Buffer

	newMCPServer(&out).serve(strings.NewReader(input))

	return parseReplies(t, out.String())
}

func TestMCPAcceptsContentLengthFraming(t *testing.T) {
	t.Parallel()

	replies := mcpTestServe(t, mcpTestFrame(`{"jsonrpc":"2.0","id":7,"method":"ping"}`)+"\n")
	if len(replies) != 1 || string(replies[0].ID) != "7" || replies[0].Error != nil {
		t.Errorf("replies = %+v", replies)
	}
}

func TestMCPBadFramingIsAParseError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		input string
	}{
		{name: "bad length", input: "Content-Length: abc\r\n\r\n{}\n"},
		{name: "zero length", input: "Content-Length: 0\r\n\r\n"},
		{name: "short body", input: "Content-Length: 500\r\n\r\n{\"jsonrpc\":\"2.0\"}\n"},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			t.Parallel()

			replies := mcpTestServe(t, tcase.input)
			if len(replies) == 0 || replies[0].Error == nil || replies[0].Error.Code != mcpCodeParseError {
				t.Errorf("replies = %+v, want a parse error first", replies)
			}

			if string(replies[0].ID) != "null" {
				t.Errorf("a parse error must carry id null, got %s", replies[0].ID)
			}
		})
	}
}

func TestMCPWriteFailureGoesToStderr(t *testing.T) {
	_, stderr := rootTestCaptureOutput(t, func() {
		newMCPServer(mcpTestFailWriter{}).sendResult(json.RawMessage("1"), map[string]any{"ok": true})
	})

	if !strings.Contains(stderr, "nextdeploy mcp: write response: stdout closed") {
		t.Errorf("stderr = %q", stderr)
	}
}

func TestMCPWriteSkipsUnencodableResult(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	newMCPServer(&out).sendResult(json.RawMessage("1"), map[string]any{"fn": func() {}})

	if out.Len() != 0 {
		t.Errorf("an unencodable response must not be written: %q", out.String())
	}
}

func TestMCPSendToolResultEncodingFailure(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	newMCPServer(&out).sendToolResult(json.RawMessage("3"), map[string]any{"ch": make(chan int)}, false)

	replies := parseReplies(t, out.String())
	if len(replies) != 1 {
		t.Fatalf("replies = %+v", replies)
	}

	var res mcpToolResult

	err := json.Unmarshal(replies[0].Result, &res)
	if err != nil {
		t.Fatal(err)
	}

	if !res.IsError || !strings.HasPrefix(res.Content[0].Text, "failed to encode result") {
		t.Errorf("result = %+v", res)
	}
}

func TestToolArgsInteger(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		value       any
		want        int
		wantPresent bool
		wantErr     error
	}{
		{name: "missing", value: nil, want: 0, wantPresent: false, wantErr: nil},
		{name: "whole number", value: float64(20), want: 20, wantPresent: true, wantErr: nil},
		{name: "fraction", value: 2.5, want: 0, wantPresent: true, wantErr: errMCPNotWholeNumber},
		{name: "numeric string", value: " 12 ", want: 12, wantPresent: true, wantErr: nil},
		{name: "word", value: "ten", want: 0, wantPresent: true, wantErr: errMCPNotInteger},
		{name: "bool", value: true, want: 0, wantPresent: true, wantErr: errMCPNotInteger},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			t.Parallel()

			args := toolArgs{}
			if tcase.value != nil {
				args["top"] = tcase.value
			}

			got, present, err := args.integer("top")
			if got != tcase.want || present != tcase.wantPresent || !errors.Is(err, tcase.wantErr) {
				t.Errorf("integer = %d, %v, %v; want %d, %v, %v",
					got, present, err, tcase.want, tcase.wantPresent, tcase.wantErr)
			}
		})
	}
}

func TestMCPLogsTool(t *testing.T) {
	t.Parallel()

	t.Run("json answer", func(t *testing.T) {
		t.Parallel()

		cli := newMCPFakeCLI(0, `{"distinctRequests":3}`, "")

		payload, isErr := callTool(t, cli, mcpToolLogs, map[string]any{
			"since": "1h", "route": "/api", "all": true, "environment": "staging",
		})
		if isErr || payload["distinctRequests"] != float64(3) {
			t.Errorf("payload = %v, isErr = %v", payload, isErr)
		}

		want := "logs --errors --since 1h --json --route /api --all --environment staging"
		if got := strings.Join(cli.lastArgs(), " "); got != want {
			t.Errorf("argv = %q, want %q", got, want)
		}
	})

	t.Run("timed out stream is still an answer", func(t *testing.T) {
		t.Parallel()

		cli := newMCPFakeCLI(-1, "partial line", "")
		cli.res.TimedOut = true

		payload, isErr := callTool(t, cli, mcpToolLogs, nil)
		if isErr || !mcpTestFlag(payload, "timed_out") {
			t.Errorf("payload = %v, isErr = %v", payload, isErr)
		}

		if got := strings.Join(cli.lastArgs(), " "); got != "logs --errors --since 15m --json" {
			t.Errorf("default argv = %q", got)
		}
	})

	t.Run("failure", func(t *testing.T) {
		t.Parallel()

		payload, isErr := callTool(t, newMCPFakeCLI(1, "", "no config"), mcpToolLogs, nil)
		if !isErr || mcpPayloadString(payload, "stderr") != "no config" {
			t.Errorf("payload = %v, isErr = %v", payload, isErr)
		}
	})

	for name, args := range map[string]map[string]any{
		"bad since":       {"since": "soon"},
		"negative since":  {"since": "-5m"},
		"relative route":  {"route": "api"},
		"bad environment": {"environment": "--force"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cli := newMCPFakeCLI(0, "{}", "")

			_, isErr := callTool(t, cli, mcpToolLogs, args)
			if !isErr || cli.lastArgs() != nil {
				t.Errorf("isErr = %v, argv = %q; want a validation error and no CLI run", isErr, cli.lastArgs())
			}
		})
	}
}

func TestMCPProjectDirMustBeADirectory(t *testing.T) {
	t.Parallel()

	file := filepath.Join(t.TempDir(), "file.txt")

	err := os.WriteFile(file, nil, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cli := newMCPFakeCLI(0, "{}", "")

	payload, isErr := callTool(t, cli, mcpToolStatus, map[string]any{"project_dir": file})
	if !isErr || !strings.Contains(mcpPayloadString(payload, "error"), "not a directory") || cli.lastArgs() != nil {
		t.Errorf("payload = %v, isErr = %v", payload, isErr)
	}
}

func TestLoadMetadataIn(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	_, err := loadMetadataIn(dir)
	if err == nil || !strings.Contains(err.Error(), "read ") {
		t.Errorf("missing metadata: err = %v", err)
	}

	err = os.MkdirAll(filepath.Join(dir, ".nextdeploy"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(dir, ".nextdeploy", "metadata.json")

	err = os.WriteFile(path, []byte("{not json"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	_, err = loadMetadataIn(dir)
	if err == nil || !strings.Contains(err.Error(), "parse ") {
		t.Errorf("malformed metadata: err = %v", err)
	}

	err = os.WriteFile(path, []byte(`{"app_name":"shop","dist_dir":".next"}`), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	meta, err := loadMetadataIn(dir)
	if err != nil || meta.AppName != "shop" {
		t.Errorf("meta = %+v, err = %v", meta, err)
	}

	payload, isErr := mcpRunInspect(context.Background(), dir, toolArgs{})
	if isErr {
		t.Errorf("inspect of a built project must not be an error: %v", payload)
	}
}

// mcpTestNoTests makes a child run of the test binary exit without running
// any test.
const mcpTestNoTests = "-test.run=^$"

func TestRunNextdeployCLIReexecutesBinary(t *testing.T) {
	t.Parallel()

	res := runNextdeployCLI(context.Background(), t.TempDir(), time.Minute, mcpTestNoTests)
	if res.ExitCode != 0 || res.TimedOut || res.Canceled || res.Err != nil {
		t.Errorf("clean run = %+v", res)
	}

	if res.Command != "nextdeploy "+mcpTestNoTests {
		t.Errorf("Command = %q", res.Command)
	}

	res = runNextdeployCLI(context.Background(), t.TempDir(), time.Minute, mcpTestNoTests, "-test.no-such-flag")
	if res.ExitCode == 0 || res.Err != nil {
		t.Errorf("bad flag run = %+v, want a non-zero exit code", res)
	}
}

func TestRunNextdeployCLIFailures(t *testing.T) {
	t.Parallel()

	res := runNextdeployCLI(context.Background(), filepath.Join(t.TempDir(), "missing"), time.Minute, mcpTestNoTests)
	if res.ExitCode != -1 || res.Err == nil {
		t.Errorf("missing dir = %+v, want exit -1 with an error", res)
	}

	res = runNextdeployCLI(context.Background(), t.TempDir(), time.Nanosecond, mcpTestNoTests)
	if !res.TimedOut || res.ExitCode != -1 {
		t.Errorf("timeout = %+v", res)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	res = runNextdeployCLI(ctx, t.TempDir(), time.Minute, mcpTestNoTests)
	if !res.Canceled || res.ExitCode != -1 {
		t.Errorf("canceled = %+v", res)
	}

	payload := res.toPayload()
	if !mcpTestFlag(payload, "canceled") || payload["error"] != nil {
		t.Errorf("payload = %v", payload)
	}
}

func TestScaffoldMCPConfig(t *testing.T) {
	rootTestProject(t, "")

	stdout, _ := rootTestCaptureOutput(t, func() { scaffoldMCPConfig("ALL") })

	for _, want := range []string{
		"Claude Code MCP config", "Cursor MCP config", "Antigravity MCP config",
		"Claude Desktop: add this",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout missing %q:\n%s", want, stdout)
		}
	}

	for _, path := range []string{
		".mcp.json", filepath.Join(".cursor", "mcp.json"),
		filepath.Join(".antigravity", "mcp_servers.json"),
	} {
		data, err := os.ReadFile(filepath.Clean(path))
		if err != nil || !strings.Contains(string(data), `"command": "nextdeploy"`) {
			t.Errorf("%s = %q, %v", path, data, err)
		}
	}

	stdout, _ = rootTestCaptureOutput(t, func() { scaffoldMCPConfig("vim") })
	if !strings.Contains(stdout, `Unknown client "vim"`) {
		t.Errorf("unknown client output: %q", stdout)
	}
}

func TestMCPInitCmdReportsBrokenConfig(t *testing.T) {
	rootTestProject(t, "")

	err := os.WriteFile(".mcp.json", []byte("{broken"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cmd := newMCPInitCmd()
	cmd.SetArgs([]string{"--client", "claude-code"})

	stdout, _ := rootTestCaptureOutput(t, func() {
		runErr := cmd.Execute()
		if runErr != nil {
			t.Errorf("mcp init: %v", runErr)
		}
	})

	if !strings.Contains(stdout, "✗ Claude Code") || !strings.Contains(stdout, "not valid JSON") {
		t.Errorf("stdout = %q", stdout)
	}

	data, err := os.ReadFile(".mcp.json")
	if err != nil || string(data) != "{broken" {
		t.Errorf("a broken config must be left alone: %q, %v", data, err)
	}
}

func TestMCPWantsClient(t *testing.T) {
	t.Parallel()

	if !mcpWantsClient(mcpClientAll, mcpClientCursor) || !mcpWantsClient(mcpClientCursor, mcpClientCursor) ||
		mcpWantsClient(mcpClientClaude, mcpClientCursor) {
		t.Error("mcpWantsClient must match the named client or all")
	}
}

func TestMCPCmdServesStdinUntilEOF(t *testing.T) {
	stdin, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		closeErr := stdin.Close()
		if closeErr != nil {
			t.Error(closeErr)
		}
	})

	oldStdin := os.Stdin
	os.Stdin = stdin

	t.Cleanup(func() { os.Stdin = oldStdin })

	cmd := newMCPCmd()
	cmd.SetArgs(nil)

	stdout, stderr := rootTestCaptureOutput(t, func() {
		runErr := cmd.Execute()
		if runErr != nil {
			t.Errorf("mcp: %v", runErr)
		}
	})

	if stdout != "" || strings.Contains(stderr, "waiting for an AI client") {
		t.Errorf("non-terminal stdin: stdout %q, stderr %q", stdout, stderr)
	}
}
