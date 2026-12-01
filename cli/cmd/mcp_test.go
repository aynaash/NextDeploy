package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeCLI records the argv of every CLI invocation and returns a canned result.
type fakeCLI struct {
	mu    sync.Mutex
	calls [][]string
	res   cliResult
	block chan struct{} // if set, calls wait until it's closed
}

func (f *fakeCLI) run(ctx context.Context, dir string, timeout time.Duration, args ...string) cliResult {
	f.mu.Lock()
	f.calls = append(f.calls, args)
	f.mu.Unlock()
	if f.block != nil {
		select {
		case <-f.block:
		case <-ctx.Done():
			return cliResult{Canceled: true, ExitCode: -1}
		}
	}
	return f.res
}

func (f *fakeCLI) lastArgs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) == 0 {
		return nil
	}
	return f.calls[len(f.calls)-1]
}

type rpcReply struct {
	ID     json.RawMessage `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *rpcError       `json:"error"`
}

// runServer feeds newline-delimited messages to a server and returns its replies.
func runServer(t *testing.T, cli *fakeCLI, msgs ...string) []rpcReply {
	t.Helper()
	var out bytes.Buffer
	s := newMCPServer(&out)
	if cli != nil {
		s.runCLI = cli.run
	}
	s.serve(strings.NewReader(strings.Join(msgs, "\n") + "\n"))
	return parseReplies(t, out.String())
}

func parseReplies(t *testing.T, out string) []rpcReply {
	t.Helper()
	var replies []rpcReply
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}
		var r rpcReply
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("server wrote invalid JSON %q: %v", line, err)
		}
		replies = append(replies, r)
	}
	return replies
}

// callTool runs one tools/call and returns the decoded tool payload and isError.
func callTool(t *testing.T, cli *fakeCLI, name string, args map[string]interface{}) (map[string]interface{}, bool) {
	t.Helper()
	params, _ := json.Marshal(map[string]interface{}{"name": name, "arguments": args})
	replies := runServer(t, cli, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":`+string(params)+`}`)
	if len(replies) != 1 {
		t.Fatalf("expected 1 reply, got %d", len(replies))
	}
	if replies[0].Error != nil {
		t.Fatalf("unexpected RPC error: %+v", replies[0].Error)
	}
	var res mcpToolResult
	if err := json.Unmarshal(replies[0].Result, &res); err != nil {
		t.Fatalf("bad tool result: %v", err)
	}
	var payload map[string]interface{}
	if err := json.Unmarshal([]byte(res.Content[0].Text), &payload); err != nil {
		t.Fatalf("tool text is not a JSON object: %q", res.Content[0].Text)
	}
	return payload, res.IsError
}

func TestMCPToolsList(t *testing.T) {
	want := []string{
		"nextdeploy_inspect", "nextdeploy_plan", "nextdeploy_ship", "nextdeploy_status",
		"nextdeploy_logs", "nextdeploy_traffic", "nextdeploy_security_check", "nextdeploy_rollback", "nextdeploy_trace", "nextdeploy_takeover",
	}
	got := map[string]mcpTool{}
	for _, tool := range getMCPTools() {
		got[tool.Name] = tool
	}
	if len(got) != len(want) {
		t.Errorf("expected %d tools, got %d", len(want), len(got))
	}
	for _, name := range want {
		tool, ok := got[name]
		if !ok {
			t.Errorf("missing tool %s", name)
			continue
		}
		if tool.Annotations == nil {
			t.Errorf("%s has no annotations", name)
		}
	}
	for _, name := range []string{"nextdeploy_ship", "nextdeploy_rollback"} {
		if !got[name].Annotations.DestructiveHint {
			t.Errorf("%s must be marked destructive", name)
		}
	}
}

func TestMCPInitializeNegotiatesVersion(t *testing.T) {
	cases := map[string]string{
		"2024-11-05": "2024-11-05",
		"2025-06-18": "2025-06-18",
		"1999-01-01": mcpSupportedProtocolVersions[0],
	}
	for asked, want := range cases {
		replies := runServer(t, nil, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"`+asked+`"}}`)
		var res struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(replies[0].Result, &res)
		if res.ProtocolVersion != want {
			t.Errorf("client asked %s: got %s, want %s", asked, res.ProtocolVersion, want)
		}
	}
}

func TestMCPNotificationsGetNoReply(t *testing.T) {
	replies := runServer(t, nil,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":99}}`,
		`{"jsonrpc":"2.0","method":"notifications/something_new"}`,
		`{"jsonrpc":"2.0","id":7,"method":"ping"}`,
	)
	if len(replies) != 1 || string(replies[0].ID) != "7" {
		t.Fatalf("expected only the ping reply, got %+v", replies)
	}
}

func TestMCPUnknownMethodAndTool(t *testing.T) {
	replies := runServer(t, nil,
		`{"jsonrpc":"2.0","id":"a","method":"resources/list"}`,
		`{"jsonrpc":"2.0","id":"b","method":"tools/call","params":{"name":"nextdeploy_nope","arguments":{}}}`,
	)
	if len(replies) != 2 {
		t.Fatalf("expected 2 replies, got %d", len(replies))
	}
	for _, r := range replies {
		if r.Error == nil {
			t.Errorf("reply %s: expected an error", r.ID)
		}
	}
}

func TestMCPParseErrorHasNullID(t *testing.T) {
	var out bytes.Buffer
	newMCPServer(&out).serve(strings.NewReader("{not json\n"))
	if !strings.Contains(out.String(), `"id":null`) || !strings.Contains(out.String(), "-32700") {
		t.Fatalf("expected parse error with id null, got %s", out.String())
	}
}

func TestMCPShipRefusesProductionWithoutConfirmation(t *testing.T) {
	for _, env := range []string{"", "production"} {
		cli := &fakeCLI{}
		payload, isErr := callTool(t, cli, "nextdeploy_ship", map[string]interface{}{"environment": env})
		if !isErr || !strings.Contains(payload["error"].(string), "confirm_production") {
			t.Errorf("env %q: expected refusal, got %v", env, payload)
		}
		if len(cli.calls) != 0 {
			t.Errorf("env %q: CLI must not run, got %v", env, cli.calls)
		}
	}
}

func TestMCPShipPreviewRunsCLI(t *testing.T) {
	cli := &fakeCLI{res: cliResult{ExitCode: 0, Stdout: `{"status":"success","live_url":"https://pr-7.example.workers.dev"}`}}
	payload, isErr := callTool(t, cli, "nextdeploy_ship", map[string]interface{}{
		"environment": "pr-7", "force": true, "canary": 10,
	})
	if isErr {
		t.Fatalf("unexpected error: %v", payload)
	}
	got := strings.Join(cli.lastArgs(), " ")
	want := "ship --json --verify --force --canary 10 --environment pr-7"
	if got != want {
		t.Errorf("argv = %q, want %q", got, want)
	}
	result, _ := payload["result"].(map[string]interface{})
	if result["live_url"] != "https://pr-7.example.workers.dev" {
		t.Errorf("ship report not passed through: %v", payload)
	}
	if _, ok := payload["log_tail"]; ok {
		t.Error("successful ship should not include log_tail")
	}
}

func TestMCPShipProductionWithConfirmation(t *testing.T) {
	cli := &fakeCLI{res: cliResult{
		ExitCode: 1,
		Stdout:   `{"status":"failed","stage":"build","error":"Build flow failed"}`,
		Stderr:   "app/page.tsx:42 Type error: x is not defined",
	}}
	payload, isErr := callTool(t, cli, "nextdeploy_ship", map[string]interface{}{
		"confirm_production": true, "verify": false,
	})
	if !isErr {
		t.Errorf("a failed ship must be reported as an error")
	}
	if got := strings.Join(cli.lastArgs(), " "); got != "ship --json" {
		t.Errorf("argv = %q, want %q", got, "ship --json")
	}
	result, _ := payload["result"].(map[string]interface{})
	if result["stage"] != "build" {
		t.Errorf("failed stage not passed through: %v", payload)
	}
	if !strings.Contains(payload["log_tail"].(string), "app/page.tsx:42") {
		t.Errorf("log_tail should carry the build error: %v", payload)
	}
}

func TestMCPShipWithoutReportFallsBack(t *testing.T) {
	cli := &fakeCLI{res: cliResult{ExitCode: 1, Stderr: "panic: something broke"}}
	payload, isErr := callTool(t, cli, "nextdeploy_ship", map[string]interface{}{"environment": "pr-1"})
	if !isErr || !strings.Contains(payload["stderr"].(string), "panic") {
		t.Errorf("expected raw output fallback, got %v", payload)
	}
}

func TestMCPRejectsFlagInjection(t *testing.T) {
	cases := []struct {
		tool string
		args map[string]interface{}
	}{
		{"nextdeploy_ship", map[string]interface{}{"environment": "--force"}},
		{"nextdeploy_status", map[string]interface{}{"environment": "-v"}},
		{"nextdeploy_rollback", map[string]interface{}{"environment": "pr-1", "to": "--steps=5"}},
		{"nextdeploy_plan", map[string]interface{}{"only": "--json"}},
		{"nextdeploy_logs", map[string]interface{}{"route": "--all"}},
		{"nextdeploy_logs", map[string]interface{}{"since": "--raw"}},
		{"nextdeploy_traffic", map[string]interface{}{"since": "--follow"}},
		{"nextdeploy_security_check", map[string]interface{}{"environment": "--accept"}},
	}
	for _, c := range cases {
		cli := &fakeCLI{}
		if _, isErr := callTool(t, cli, c.tool, c.args); !isErr {
			t.Errorf("%s %v: expected validation error", c.tool, c.args)
		}
		if len(cli.calls) != 0 {
			t.Errorf("%s %v: CLI must not run", c.tool, c.args)
		}
	}
}

func TestMCPRollback(t *testing.T) {
	cli := &fakeCLI{}
	if _, isErr := callTool(t, cli, "nextdeploy_rollback", map[string]interface{}{}); !isErr {
		t.Error("production rollback without confirmation must be refused")
	}
	if _, isErr := callTool(t, cli, "nextdeploy_rollback", map[string]interface{}{
		"environment": "staging", "steps": 2, "to": "abc1234",
	}); !isErr {
		t.Error("steps and to together must be refused")
	}
	if len(cli.calls) != 0 {
		t.Fatalf("CLI must not run for refused calls: %v", cli.calls)
	}

	_, isErr := callTool(t, cli, "nextdeploy_rollback", map[string]interface{}{"environment": "staging", "to": "abc1234"})
	if isErr {
		t.Error("valid rollback reported as error")
	}
	if got := strings.Join(cli.lastArgs(), " "); got != "rollback --to abc1234 --environment staging" {
		t.Errorf("argv = %q", got)
	}
}

func TestMCPStatusUnhealthyIsAnAnswer(t *testing.T) {
	cli := &fakeCLI{res: cliResult{
		ExitCode: 1,
		Stdout:   "📊 STATUS Querying status for app...\n{\n  \"status\": \"Degraded (HTTP 500)\"\n}\n",
	}}
	payload, isErr := callTool(t, cli, "nextdeploy_status", map[string]interface{}{"environment": "pr-3"})
	if isErr {
		t.Fatalf("degraded status should not be a tool error: %v", payload)
	}
	if payload["healthy"] != false {
		t.Errorf("expected healthy=false, got %v", payload["healthy"])
	}
	if !strings.Contains(strings.Join(cli.lastArgs(), " "), "--environment pr-3") {
		t.Errorf("environment not passed: %v", cli.lastArgs())
	}
}

func TestMCPStatusWithoutJSONIsAnError(t *testing.T) {
	cli := &fakeCLI{res: cliResult{ExitCode: 1, Stdout: "Failed to load config: no nextdeploy.yml"}}
	payload, isErr := callTool(t, cli, "nextdeploy_status", nil)
	if !isErr || !strings.Contains(payload["output"].(string), "nextdeploy.yml") {
		t.Errorf("expected error with CLI output, got %v", payload)
	}
}

func TestMCPPlanDrift(t *testing.T) {
	cli := &fakeCLI{res: cliResult{ExitCode: 2, Stdout: `{"items":[{"action":"drift"}]}`}}
	payload, isErr := callTool(t, cli, "nextdeploy_plan", map[string]interface{}{"only": "edge"})
	if isErr || payload["drift"] != true {
		t.Errorf("expected drift=true and no error, got %v (isErr=%v)", payload, isErr)
	}
	if got := strings.Join(cli.lastArgs(), " "); got != "plan --json --only edge" {
		t.Errorf("argv = %q", got)
	}
}

func TestMCPTraceAndTakeover(t *testing.T) {
	dir := t.TempDir()
	payload, isErr := callTool(t, nil, "nextdeploy_trace", map[string]interface{}{
		"project_dir":     dir,
		"objective":       "Add checkout Server Action",
		"unfinished_work": "Validate phone numbers",
		"agent":           "claude-code",
	})
	if isErr || payload["status"] != "saved" {
		t.Fatalf("trace failed: %v", payload)
	}

	cp, err := os.ReadFile(filepath.Join(dir, ".nextdeploy", "trace", "checkpoint.json"))
	if err != nil {
		t.Fatalf("checkpoint not written: %v", err)
	}
	if !strings.Contains(string(cp), "Validate phone numbers") {
		t.Errorf("unfinished_work not saved: %s", cp)
	}

	// Older clients send "message" instead of "objective".
	if _, isErr := callTool(t, nil, "nextdeploy_trace", map[string]interface{}{"project_dir": dir, "message": "legacy"}); isErr {
		t.Error("message should be accepted as objective")
	}
	if _, isErr := callTool(t, nil, "nextdeploy_trace", map[string]interface{}{"project_dir": dir}); !isErr {
		t.Error("missing objective must be an error")
	}

	payload, _ = callTool(t, nil, "nextdeploy_takeover", map[string]interface{}{"project_dir": dir})
	if brief, _ := payload["brief"].(string); !strings.Contains(brief, "legacy") {
		t.Errorf("takeover brief doesn't reflect the latest checkpoint: %q", brief)
	}
}

func TestMCPInspectUnbuilt(t *testing.T) {
	payload, isErr := callTool(t, nil, "nextdeploy_inspect", map[string]interface{}{"project_dir": t.TempDir()})
	if isErr || payload["status"] != "unbuilt" {
		t.Errorf("expected unbuilt, got %v", payload)
	}
}

// A long-running tool call must not block pings, and must stop when cancelled.
func TestMCPConcurrentPingAndCancel(t *testing.T) {
	cli := &fakeCLI{block: make(chan struct{})}
	inR, inW := io.Pipe()
	var out safeBuffer
	s := newMCPServer(&out)
	s.runCLI = cli.run

	done := make(chan struct{})
	go func() { s.serve(inR); close(done) }()

	write := func(msg string) { _, _ = inW.Write([]byte(msg + "\n")) }
	write(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"nextdeploy_ship","arguments":{"environment":"pr-1"}}}`)
	write(`{"jsonrpc":"2.0","id":2,"method":"ping"}`)

	waitFor(t, func() bool { return strings.Contains(out.String(), `"id":2`) })
	if strings.Contains(out.String(), `"id":1`) {
		t.Fatal("ship finished before it was released")
	}

	write(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`)
	waitFor(t, func() bool { return strings.Contains(out.String(), `"id":1`) })
	if !strings.Contains(out.String(), `canceled`) {
		t.Errorf("expected cancelled ship result, got %s", out.String())
	}

	_ = inW.Close()
	<-done
}

type safeBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *safeBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *safeBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for condition")
}

func TestExtractJSON(t *testing.T) {
	out := "\x1b[32m📋 PLAN\x1b[0m Loading config {weird}\n{\n  \"a\": 1\n}\n────\nNeed help?\n"
	raw, ok := extractJSON(out)
	if !ok || strings.TrimSpace(string(raw)) != "{\n  \"a\": 1\n}" {
		t.Errorf("got %q, ok=%v", raw, ok)
	}
	if _, ok := extractJSON("no json here"); ok {
		t.Error("expected no JSON")
	}
}

func TestMergeMCPConfigKeepsOtherServers(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".mcp.json")
	_ = os.WriteFile(path, []byte(`{"mcpServers":{"other":{"command":"x"}},"extra":true}`), 0o644)

	if err := mergeMCPConfig(path, mcpServerEntry("nextdeploy")); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	var doc struct {
		MCPServers map[string]interface{} `json:"mcpServers"`
		Extra      bool                   `json:"extra"`
	}
	_ = json.Unmarshal(data, &doc)
	if doc.MCPServers["other"] == nil || doc.MCPServers["nextdeploy"] == nil || !doc.Extra {
		t.Errorf("merge lost data: %s", data)
	}

	_ = os.WriteFile(path, []byte(`{broken`), 0o644)
	if err := mergeMCPConfig(path, mcpServerEntry("nextdeploy")); err == nil {
		t.Error("expected an error for invalid JSON instead of overwriting it")
	}
}

func TestMCPSecurityCheckCriticalIsAnAnswer(t *testing.T) {
	cli := &fakeCLI{res: cliResult{ExitCode: 3, Stdout: `{"verdict":"possible-compromise","findings":[{"severity":"critical","check":"processes","title":"miner"}]}`}}
	payload, isErr := callTool(t, cli, "nextdeploy_security_check", nil)
	if isErr || payload["verdict"] != "possible-compromise" {
		t.Errorf("critical findings must come back as a result, got %v (isErr=%v)", payload, isErr)
	}
	if args := strings.Join(cli.lastArgs(), " "); args != "security check --json" || strings.Contains(args, "--accept") {
		t.Errorf("args = %q (the tool must never accept the baseline)", args)
	}
}

func TestMCPTrafficPassesSinceAndTop(t *testing.T) {
	cli := &fakeCLI{res: cliResult{ExitCode: 0, Stdout: `{"requests":10}`}}
	if _, isErr := callTool(t, cli, "nextdeploy_traffic", map[string]interface{}{"since": "7d", "top": 5}); isErr {
		t.Fatal("unexpected tool error")
	}
	if args := strings.Join(cli.lastArgs(), " "); args != "logs traffic --since 7d --json --top 5" {
		t.Errorf("args = %q", args)
	}
	if _, isErr := callTool(t, &fakeCLI{}, "nextdeploy_traffic", map[string]interface{}{"top": 0}); !isErr {
		t.Errorf("top=0 should be rejected")
	}
}
