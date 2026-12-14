package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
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
	block chan struct{} // if set, calls wait until it's closed.
}

func (f *fakeCLI) run(ctx context.Context, _ string, _ time.Duration, args ...string) cliResult {
	f.mu.Lock()
	f.calls = append(f.calls, args)
	f.mu.Unlock()

	if f.block != nil {
		select {
		case <-f.block:
		case <-ctx.Done():
			res := mcpExitResult(-1, "", "")
			res.Canceled = true

			return res
		}
	}

	return f.res
}

// newMCPFakeCLI returns a fakeCLI whose every call exits with code and output.
func newMCPFakeCLI(code int, stdout, stderr string) *fakeCLI {
	return &fakeCLI{mu: sync.Mutex{}, calls: nil, res: mcpExitResult(code, stdout, stderr), block: nil}
}

// mcpExitResult is a finished CLI run with the given exit code and output.
func mcpExitResult(code int, stdout, stderr string) cliResult {
	return cliResult{
		Command:  "",
		ExitCode: code,
		Stdout:   stdout,
		Stderr:   stderr,
		TimedOut: false,
		Canceled: false,
		Err:      nil,
	}
}

// mcpPayloadString returns payload[key] if it is a string, else "".
func mcpPayloadString(payload map[string]any, key string) string {
	value, ok := payload[key].(string)
	if !ok {
		return ""
	}

	return value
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
func runServer(t *testing.T, msgs ...string) []rpcReply {
	t.Helper()

	return runServerWith(t, nil, false, msgs...)
}

// runServerWith is runServer for a server started with or without
// --trust-client-approval. The tests' client never declares elicitation, so
// without the flag every production change is refused.
func runServerWith(t *testing.T, cli *fakeCLI, trustClientApproval bool, msgs ...string) []rpcReply {
	t.Helper()

	var out bytes.Buffer

	server := newMCPServer(&out)
	server.trustClientApproval = trustClientApproval

	if cli != nil {
		server.runCLI = cli.run
	}

	server.serve(strings.NewReader(strings.Join(msgs, "\n") + "\n"))

	return parseReplies(t, out.String())
}

func parseReplies(t *testing.T, out string) []rpcReply {
	t.Helper()

	var replies []rpcReply

	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}

		var reply rpcReply

		err := json.Unmarshal([]byte(line), &reply)
		if err != nil {
			t.Fatalf("server wrote invalid JSON %q: %v", line, err)
		}

		replies = append(replies, reply)
	}

	return replies
}

// callTool runs one tools/call and returns the decoded tool payload and isError.
func callTool(t *testing.T, cli *fakeCLI, name string, args map[string]any) (map[string]any, bool) {
	t.Helper()

	return callToolWith(t, cli, false, name, args)
}

// callToolTrusted calls a tool on a server started with
// --trust-client-approval, for tests about what a production tool runs
// rather than about the confirmation step.
func callToolTrusted(t *testing.T, cli *fakeCLI, name string, args map[string]any) (map[string]any, bool) {
	t.Helper()

	return callToolWith(t, cli, true, name, args)
}

func callToolWith(
	t *testing.T, cli *fakeCLI, trustClientApproval bool, name string, args map[string]any,
) (map[string]any, bool) {
	t.Helper()

	params, err := json.Marshal(map[string]any{"name": name, "arguments": args})
	if err != nil {
		t.Fatalf("encode params: %v", err)
	}

	replies := runServerWith(t, cli, trustClientApproval,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":`+string(params)+`}`)
	if len(replies) != 1 {
		t.Fatalf("expected 1 reply, got %d", len(replies))
	}

	if replies[0].Error != nil {
		t.Fatalf("unexpected RPC error: %+v", replies[0].Error)
	}

	var res mcpToolResult

	err = json.Unmarshal(replies[0].Result, &res)
	if err != nil {
		t.Fatalf("bad tool result: %v", err)
	}

	var payload map[string]any

	err = json.Unmarshal([]byte(res.Content[0].Text), &payload)
	if err != nil {
		t.Fatalf("tool text is not a JSON object: %q", res.Content[0].Text)
	}

	return payload, res.IsError
}

func TestMCPToolsList(t *testing.T) {
	want := []string{
		"nextdeploy_inspect", "nextdeploy_plan", "nextdeploy_ship", "nextdeploy_status",
		"nextdeploy_logs", "nextdeploy_traffic", "nextdeploy_security_check", "nextdeploy_rollback", "nextdeploy_trace", "nextdeploy_takeover",
		"nextdeploy_ingress_status", "nextdeploy_ingress_apply", "nextdeploy_drain", "nextdeploy_undrain",
		"nextdeploy_report_issue",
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
		"1999-01-01": mcpSupportedProtocolVersions()[0],
	}
	for asked, want := range cases {
		replies := runServer(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"`+asked+`"}}`)

		var res struct {
			ProtocolVersion string `json:"protocolVersion"`
		}

		err := json.Unmarshal(replies[0].Result, &res)
		if err != nil {
			t.Fatalf("bad initialize result: %v", err)
		}

		if res.ProtocolVersion != want {
			t.Errorf("client asked %s: got %s, want %s", asked, res.ProtocolVersion, want)
		}
	}
}

func TestMCPNotificationsGetNoReply(t *testing.T) {
	replies := runServer(t,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","method":"`+mcpCancelledMethod+`","params":{"requestId":99}}`,
		`{"jsonrpc":"2.0","method":"notifications/something_new"}`,
		`{"jsonrpc":"2.0","id":7,"method":"ping"}`,
	)
	if len(replies) != 1 || string(replies[0].ID) != "7" {
		t.Fatalf("expected only the ping reply, got %+v", replies)
	}
}

func TestMCPUnknownMethodAndTool(t *testing.T) {
	replies := runServer(t,
		`{"jsonrpc":"2.0","id":"a","method":"resources/list"}`,
		`{"jsonrpc":"2.0","id":"b","method":"tools/call","params":{"name":"nextdeploy_nope","arguments":{}}}`,
	)
	if len(replies) != 2 {
		t.Fatalf("expected 2 replies, got %d", len(replies))
	}

	for _, reply := range replies {
		if reply.Error == nil {
			t.Errorf("reply %s: expected an error", reply.ID)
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
		cli := newMCPFakeCLI(0, "", "")

		payload, isErr := callTool(t, cli, "nextdeploy_ship", map[string]any{"environment": env})
		if !isErr || !strings.Contains(mcpPayloadString(payload, "error"), "confirm_production") {
			t.Errorf("env %q: expected refusal, got %v", env, payload)
		}

		if len(cli.calls) != 0 {
			t.Errorf("env %q: CLI must not run, got %v", env, cli.calls)
		}
	}
}

func TestMCPShipPreviewRunsCLI(t *testing.T) {
	cli := newMCPFakeCLI(0, `{"status":"success","live_url":"https://pr-7.example.workers.dev"}`, "")

	payload, isErr := callTool(t, cli, "nextdeploy_ship", map[string]any{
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

	result, ok := payload["result"].(map[string]any)
	if !ok || result["live_url"] != "https://pr-7.example.workers.dev" {
		t.Errorf("ship report not passed through: %v", payload)
	}

	if _, ok = payload["log_tail"]; ok {
		t.Error("successful ship should not include log_tail")
	}
}

func TestMCPShipProductionWithConfirmation(t *testing.T) {
	cli := newMCPFakeCLI(1,
		`{"status":"failed","stage":"build","error":"Build flow failed"}`,
		"app/page.tsx:42 Type error: x is not defined",
	)

	payload, isErr := callToolTrusted(t, cli, "nextdeploy_ship", map[string]any{
		"confirm_production": true, "verify": false,
	})
	if !isErr {
		t.Error("a failed ship must be reported as an error")
	}

	if got := strings.Join(cli.lastArgs(), " "); got != "ship --json" {
		t.Errorf("argv = %q, want %q", got, "ship --json")
	}

	result, ok := payload["result"].(map[string]any)
	if !ok || result["stage"] != "build" {
		t.Errorf("failed stage not passed through: %v", payload)
	}

	if !strings.Contains(mcpPayloadString(payload, "log_tail"), "app/page.tsx:42") {
		t.Errorf("log_tail should carry the build error: %v", payload)
	}
}

func TestMCPShipWithoutReportFallsBack(t *testing.T) {
	cli := newMCPFakeCLI(1, "", "panic: something broke")

	payload, isErr := callTool(t, cli, "nextdeploy_ship", map[string]any{"environment": "pr-1"})
	if !isErr || !strings.Contains(mcpPayloadString(payload, "stderr"), "panic") {
		t.Errorf("expected raw output fallback, got %v", payload)
	}
}

func TestMCPRejectsFlagInjection(t *testing.T) {
	cases := []struct {
		tool string
		args map[string]any
	}{
		{"nextdeploy_ship", map[string]any{"environment": "--force"}},
		{"nextdeploy_status", map[string]any{"environment": "-v"}},
		{"nextdeploy_rollback", map[string]any{"environment": "pr-1", "to": "--steps=5"}},
		{"nextdeploy_plan", map[string]any{"only": "--json"}},
		{"nextdeploy_logs", map[string]any{"route": "--all"}},
		{"nextdeploy_logs", map[string]any{"since": "--raw"}},
		{"nextdeploy_traffic", map[string]any{"since": "--follow"}},
		{"nextdeploy_security_check", map[string]any{"environment": "--accept"}},
	}
	for _, testCase := range cases {
		cli := newMCPFakeCLI(0, "", "")
		if _, isErr := callTool(t, cli, testCase.tool, testCase.args); !isErr {
			t.Errorf("%s %v: expected validation error", testCase.tool, testCase.args)
		}

		if len(cli.calls) != 0 {
			t.Errorf("%s %v: CLI must not run", testCase.tool, testCase.args)
		}
	}
}

func TestMCPRollback(t *testing.T) {
	cli := newMCPFakeCLI(0, "", "")
	if _, isErr := callTool(t, cli, "nextdeploy_rollback", map[string]any{}); !isErr {
		t.Error("production rollback without confirmation must be refused")
	}

	_, isErr := callTool(t, cli, "nextdeploy_rollback", map[string]any{
		"environment": "staging", "steps": 2, "to": "abc1234",
	})
	if !isErr {
		t.Error("steps and to together must be refused")
	}

	if len(cli.calls) != 0 {
		t.Fatalf("CLI must not run for refused calls: %v", cli.calls)
	}

	_, isErr = callTool(t, cli, "nextdeploy_rollback", map[string]any{"environment": "staging", "to": "abc1234"})
	if isErr {
		t.Error("valid rollback reported as error")
	}

	if got := strings.Join(cli.lastArgs(), " "); got != "rollback --to abc1234 --environment staging" {
		t.Errorf("argv = %q", got)
	}
}

func TestMCPStatusUnhealthyIsAnAnswer(t *testing.T) {
	cli := newMCPFakeCLI(1,
		"📊 STATUS Querying status for app...\n{\n  \"status\": \"Degraded (HTTP 500)\"\n}\n", "")

	payload, isErr := callTool(t, cli, "nextdeploy_status", map[string]any{"environment": "pr-3"})
	if isErr {
		t.Fatalf("degraded status should not be a tool error: %v", payload)
	}

	if healthy, ok := payload["healthy"].(bool); !ok || healthy {
		t.Errorf("expected healthy=false, got %v", payload["healthy"])
	}

	if !strings.Contains(strings.Join(cli.lastArgs(), " "), "--environment pr-3") {
		t.Errorf("environment not passed: %v", cli.lastArgs())
	}
}

func TestMCPStatusWithoutJSONIsAnError(t *testing.T) {
	cli := newMCPFakeCLI(1, "Failed to load config: no nextdeploy.yml", "")

	payload, isErr := callTool(t, cli, "nextdeploy_status", nil)
	if !isErr || !strings.Contains(mcpPayloadString(payload, "output"), "nextdeploy.yml") {
		t.Errorf("expected error with CLI output, got %v", payload)
	}
}

func TestMCPPlanDrift(t *testing.T) {
	cli := newMCPFakeCLI(2, `{"items":[{"action":"drift"}]}`, "")

	payload, isErr := callTool(t, cli, "nextdeploy_plan", map[string]any{"only": "edge"})
	if drift, ok := payload["drift"].(bool); isErr || !ok || !drift {
		t.Errorf("expected drift=true and no error, got %v (isErr=%v)", payload, isErr)
	}

	if got := strings.Join(cli.lastArgs(), " "); got != "plan --json --only edge" {
		t.Errorf("argv = %q", got)
	}
}

func TestMCPTraceAndTakeover(t *testing.T) {
	dir := t.TempDir()

	payload, isErr := callTool(t, nil, "nextdeploy_trace", map[string]any{
		"project_dir":     dir,
		"objective":       "Add checkout Server Action",
		"unfinished_work": "Validate phone numbers",
		"agent":           "claude-code",
	})
	if isErr || payload["status"] != "saved" {
		t.Fatalf("trace failed: %v", payload)
	}

	checkpoint, err := fs.ReadFile(os.DirFS(dir), ".nextdeploy/trace/checkpoint.json")
	if err != nil {
		t.Fatalf("checkpoint not written: %v", err)
	}

	if !strings.Contains(string(checkpoint), "Validate phone numbers") {
		t.Errorf("unfinished_work not saved: %s", checkpoint)
	}

	// Older clients send "message" instead of "objective".
	_, isErr = callTool(t, nil, "nextdeploy_trace", map[string]any{"project_dir": dir, "message": "legacy"})
	if isErr {
		t.Error("message should be accepted as objective")
	}

	_, isErr = callTool(t, nil, "nextdeploy_trace", map[string]any{"project_dir": dir})
	if !isErr {
		t.Error("missing objective must be an error")
	}

	payload, _ = callTool(t, nil, "nextdeploy_takeover", map[string]any{"project_dir": dir})
	if brief := mcpPayloadString(payload, "brief"); !strings.Contains(brief, "legacy") {
		t.Errorf("takeover brief doesn't reflect the latest checkpoint: %q", brief)
	}
}

func TestMCPInspectUnbuilt(t *testing.T) {
	payload, isErr := callTool(t, nil, "nextdeploy_inspect", map[string]any{"project_dir": t.TempDir()})
	if isErr || payload["status"] != "unbuilt" {
		t.Errorf("expected unbuilt, got %v", payload)
	}
}

// A long-running tool call must not block pings, and must stop when canceled.
func TestMCPConcurrentPingAndCancel(t *testing.T) {
	cli := newMCPFakeCLI(0, "", "")
	cli.block = make(chan struct{})
	inR, inW := io.Pipe()

	var out safeBuffer

	s := newMCPServer(&out)
	s.runCLI = cli.run

	done := make(chan struct{})

	go func() { s.serve(inR); close(done) }()

	write := func(msg string) {
		_, err := inW.Write([]byte(msg + "\n"))
		if err != nil {
			t.Errorf("write to server: %v", err)
		}
	}
	write(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"nextdeploy_ship","arguments":{"environment":"pr-1"}}}`)
	write(`{"jsonrpc":"2.0","id":2,"method":"ping"}`)

	waitFor(t, func() bool { return strings.Contains(out.String(), `"id":2`) })

	if strings.Contains(out.String(), `"id":1`) {
		t.Fatal("ship finished before it was released")
	}

	write(`{"jsonrpc":"2.0","method":"` + mcpCancelledMethod + `","params":{"requestId":1}}`)
	waitFor(t, func() bool { return strings.Contains(out.String(), `"id":1`) })

	if !strings.Contains(out.String(), `canceled`) {
		t.Errorf("expected canceled ship result, got %s", out.String())
	}

	err := inW.Close()
	if err != nil {
		t.Errorf("close server input: %v", err)
	}

	<-done
}

type safeBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *safeBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	n, err := s.b.Write(p)
	if err != nil {
		return n, fmt.Errorf("buffer write: %w", err)
	}

	return n, nil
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

	if _, ok = extractJSON("no json here"); ok {
		t.Error("expected no JSON")
	}
}

func TestMergeMCPConfigKeepsOtherServers(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".mcp.json")

	err := os.WriteFile(path, []byte(`{"mcpServers":{"other":{"command":"x"}},"extra":true}`), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = mergeMCPConfig(path, mcpServerEntry("nextdeploy"))
	if err != nil {
		t.Fatal(err)
	}

	data, err := fs.ReadFile(os.DirFS(dir), ".mcp.json")
	if err != nil {
		t.Fatal(err)
	}

	var doc struct {
		MCPServers map[string]any `json:"mcpServers"`
		Extra      bool           `json:"extra"`
	}

	err = json.Unmarshal(data, &doc)
	if err != nil {
		t.Fatalf("merged config is not JSON: %v", err)
	}

	if doc.MCPServers["other"] == nil || doc.MCPServers["nextdeploy"] == nil || !doc.Extra {
		t.Errorf("merge lost data: %s", data)
	}

	err = os.WriteFile(path, []byte(`{broken`), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = mergeMCPConfig(path, mcpServerEntry("nextdeploy"))
	if err == nil {
		t.Error("expected an error for invalid JSON instead of overwriting it")
	}
}

func TestMCPSecurityCheckCriticalIsAnAnswer(t *testing.T) {
	cli := newMCPFakeCLI(3,
		`{"verdict":"possible-compromise","findings":[{"severity":"critical","check":"processes","title":"miner"}]}`, "")

	payload, isErr := callTool(t, cli, "nextdeploy_security_check", nil)
	if isErr || payload["verdict"] != "possible-compromise" {
		t.Errorf("critical findings must come back as a result, got %v (isErr=%v)", payload, isErr)
	}

	if args := strings.Join(cli.lastArgs(), " "); args != "security check --json" || strings.Contains(args, "--accept") {
		t.Errorf("args = %q (the tool must never accept the baseline)", args)
	}
}

func TestMCPTrafficPassesSinceAndTop(t *testing.T) {
	cli := newMCPFakeCLI(0, `{"requests":10}`, "")
	if _, isErr := callTool(t, cli, "nextdeploy_traffic", map[string]any{"since": "7d", "top": 5}); isErr {
		t.Fatal("unexpected tool error")
	}

	if args := strings.Join(cli.lastArgs(), " "); args != "logs traffic --since 7d --json --top 5" {
		t.Errorf("args = %q", args)
	}

	if _, isErr := callTool(t, newMCPFakeCLI(0, "", ""), "nextdeploy_traffic", map[string]any{"top": 0}); !isErr {
		t.Error("top=0 should be rejected")
	}
}

// Every listed tool must be dispatchable, and nothing unlisted.
func TestMCPEveryToolHasHandler(t *testing.T) {
	handlers := newMCPServer(io.Discard).toolHandlers()

	tools := getMCPTools()
	if len(handlers) != len(tools) {
		t.Errorf("%d handlers for %d tools", len(handlers), len(tools))
	}

	for _, tool := range tools {
		if _, ok := handlers[tool.Name]; !ok {
			t.Errorf("tool %s has no handler", tool.Name)
		}
	}
}

func TestMCPCommandShape(t *testing.T) {
	mcp := newMCPCmd()
	if mcp.Use != cmdMCP || mcp.RunE == nil {
		t.Fatalf("mcp command: Use=%q RunE set=%v", mcp.Use, mcp.RunE != nil)
	}

	initSub, _, err := mcp.Find([]string{cmdInit})
	if err != nil || initSub.Use != cmdInit {
		t.Fatalf("mcp init not found: %v", err)
	}

	flag := initSub.Flags().Lookup("client")
	if flag == nil || flag.Shorthand != "c" || flag.DefValue != "all" {
		t.Errorf("--client flag = %+v", flag)
	}
}
