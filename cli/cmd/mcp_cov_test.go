package cmd

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var errMCPCovTestBoom = errors.New("boom")

// TestMCPToolArgumentErrors checks that every tool rejects bad arguments
// itself and never reaches the CLI.
func TestMCPToolArgumentErrors(t *testing.T) {
	t.Parallel()

	staging := "staging"

	tests := []struct {
		name    string
		tool    string
		args    map[string]any
		wantMsg string
	}{
		{"plan bad env", mcpToolPlan, map[string]any{"environment": "--force"}, "invalid"},
		{"traffic bad env", mcpToolTraffic, map[string]any{"environment": "Prod!"}, "invalid"},
		{"traffic top not integer", mcpToolTraffic, map[string]any{"top": "many"}, "top"},
		{"ship bad env", mcpToolShip, map[string]any{"environment": "UPPER"}, "invalid"},
		{"ship canary not integer", mcpToolShip, map[string]any{"environment": staging, "canary": 1.5}, "canary"},
		{"ship canary out of range", mcpToolShip, map[string]any{"environment": staging, "canary": 100}, ""},
		{"rollback bad env", mcpToolRollback, map[string]any{"environment": "a b"}, "invalid"},
		{"rollback steps not integer", mcpToolRollback, map[string]any{"environment": staging, "steps": true}, "steps"},
		{"rollback steps out of range", mcpToolRollback, map[string]any{"environment": staging, "steps": 9}, ""},
		{"rollback bad commit", mcpToolRollback, map[string]any{"environment": staging, "to": "not-a-sha"}, ""},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			t.Parallel()

			cli := newMCPFakeCLI(0, "{}", "")
			tcase.args["project_dir"] = t.TempDir()

			payload, isErr := callTool(t, cli, tcase.tool, tcase.args)
			if !isErr {
				t.Fatalf("expected a tool error, got %v", payload)
			}

			if len(cli.calls) != 0 {
				t.Errorf("CLI must not run: %v", cli.calls)
			}

			if msg := mcpPayloadString(payload, "error"); !strings.Contains(msg, tcase.wantMsg) {
				t.Errorf("error = %q, want it to contain %q", msg, tcase.wantMsg)
			}
		})
	}
}

// TestMCPToolArgvBuilt checks the argv the tools build for valid ranges.
func TestMCPToolArgvBuilt(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		tool     string
		args     map[string]any
		wantArgv string
	}{
		{
			"rollback steps", mcpToolRollback,
			map[string]any{"environment": "staging", "steps": 3},
			"rollback --steps 3 --environment staging",
		},
		{
			"rollback default one release", mcpToolRollback,
			map[string]any{"environment": "staging"},
			"rollback --environment staging",
		},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			t.Parallel()

			cli := newMCPFakeCLI(0, "", "")
			tcase.args["project_dir"] = t.TempDir()

			if _, isErr := callTool(t, cli, tcase.tool, tcase.args); isErr {
				t.Fatal("unexpected tool error")
			}

			if got := strings.Join(cli.lastArgs(), " "); got != tcase.wantArgv {
				t.Errorf("argv = %q, want %q", got, tcase.wantArgv)
			}
		})
	}
}

// TestMCPToolCLIFailuresArePayloads checks that a failed CLI run comes back
// as the raw run payload with isError set.
func TestMCPToolCLIFailuresArePayloads(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		tool string
		code int
		out  string
	}{
		{"plan fails", mcpToolPlan, 1, "Failed to load config"},
		{"plan clean but no JSON", mcpToolPlan, 0, "not json"},
		{"traffic fails", mcpToolTraffic, 1, "no logs"},
		{"security fails", mcpToolSecurityCheck, 1, "ssh refused"},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			t.Parallel()

			cli := newMCPFakeCLI(tcase.code, tcase.out, "boom on stderr")

			payload, isErr := callTool(t, cli, tcase.tool, map[string]any{"project_dir": t.TempDir()})
			if !isErr {
				t.Fatalf("expected a tool error, got %v", payload)
			}

			if mcpPayloadString(payload, "output") != tcase.out || mcpPayloadString(payload, "stderr") != "boom on stderr" {
				t.Errorf("payload = %v", payload)
			}

			if code, ok := payload["exit_code"].(float64); !ok || int(code) != tcase.code {
				t.Errorf("exit_code = %v, want %d", payload["exit_code"], tcase.code)
			}
		})
	}
}

func TestMCPRPCEdgeCases(t *testing.T) {
	t.Parallel()

	replies := runServer(t, nil,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":"not-an-object"}`,
		`{"jsonrpc":"2.0","method":"`+mcpCancelledMethod+`","params":"bad"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":"bad"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`,
	)

	if len(replies) != 3 {
		t.Fatalf("replies = %d, want 3 (the notification gets none)", len(replies))
	}

	byID := map[string]rpcReply{}
	for _, reply := range replies {
		byID[string(reply.ID)] = reply
	}

	var init struct {
		ProtocolVersion string `json:"protocolVersion"`
	}

	err := json.Unmarshal(byID["1"].Result, &init)
	if err != nil || init.ProtocolVersion != mcpSupportedProtocolVersions()[0] {
		t.Errorf("initialize result = %s (%v)", byID["1"].Result, err)
	}

	if byID["2"].Error == nil || byID["2"].Error.Code != mcpCodeInvalidParams {
		t.Errorf("tools/call with bad params = %+v", byID["2"])
	}

	var list struct {
		Tools []mcpTool `json:"tools"`
	}

	err = json.Unmarshal(byID["3"].Result, &list)
	if err != nil || len(list.Tools) != len(getMCPTools()) {
		t.Errorf("tools/list = %s (%v)", byID["3"].Result, err)
	}
}

func TestMCPTraceSaveFailureAndEmptyTakeover(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	// .nextdeploy is a file, so the trace directory can be neither read nor created.
	err := os.WriteFile(filepath.Join(dir, ".nextdeploy"), []byte("x"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	payload, isErr := callTool(t, nil, mcpToolTakeover, map[string]any{"project_dir": dir})
	if isErr || !strings.Contains(mcpPayloadString(payload, "brief"), "No agent trace found") {
		t.Errorf("takeover without a trace = %v (isErr=%v)", payload, isErr)
	}

	payload, isErr = callTool(t, nil, mcpToolTrace, map[string]any{"project_dir": dir, "objective": "x"})
	if !isErr || mcpPayloadString(payload, "error") == "" {
		t.Errorf("trace into a blocked dir = %v (isErr=%v)", payload, isErr)
	}
}

func TestCLIResultPayloadAndTail(t *testing.T) {
	t.Parallel()

	res := mcpExitResult(-1, strings.Repeat("a", mcpOutputTailBytes+10), "")
	res.Err = errMCPCovTestBoom

	payload := res.toPayload()
	if payload["error"] != "boom" {
		t.Errorf("error = %v", payload["error"])
	}

	out, ok := payload["output"].(string)
	if !ok || !strings.HasPrefix(out, "…(earlier output truncated)…\n") ||
		!strings.HasSuffix(out, strings.Repeat("a", mcpOutputTailBytes)) {
		t.Errorf("output was not tail-truncated: %d bytes", len(out))
	}

	if got := tail("  short  ", 100); got != "short" {
		t.Errorf("tail = %q", got)
	}
}

func TestMergeMCPConfigWriteFailures(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	blocker := filepath.Join(dir, "file")

	err := os.WriteFile(blocker, []byte("x"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = mergeMCPConfig(filepath.Join(blocker, ".cursor", "mcp.json"), mcpServerEntry("nextdeploy"))
	if err == nil || !strings.Contains(err.Error(), "create ") {
		t.Errorf("mkdir under a file: err = %v", err)
	}

	// The config path is a directory: reading it fails, writing it fails.
	asDir := filepath.Join(dir, "mcp.json")

	err = os.Mkdir(asDir, 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = mergeMCPConfig(asDir, mcpServerEntry("nextdeploy"))
	if err == nil || !strings.Contains(err.Error(), "write ") {
		t.Errorf("write over a directory: err = %v", err)
	}
}
