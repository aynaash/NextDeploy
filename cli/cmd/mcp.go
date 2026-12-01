package cmd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aynaash/nextdeploy/shared"
	"github.com/aynaash/nextdeploy/shared/agenttrace"
	"github.com/aynaash/nextdeploy/shared/nextcore"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

var mcpCmd = &cobra.Command{
	Use:   "mcp",
	Short: "Start the Model Context Protocol (MCP) server or configure clients",
	Long: "Runs the NextDeploy Model Context Protocol (MCP) server over stdio for AI coding agents " +
		"(Claude Code, Cursor, Antigravity IDE, Windsurf). Deploy tools run the real nextdeploy CLI " +
		"as a child process, so they do exactly what the matching CLI command does.",
	Run: func(cmd *cobra.Command, args []string) {
		// Run by hand, the server just waits for JSON-RPC on stdin and looks
		// frozen. Say so on stderr; stdout stays clean for the protocol.
		if term.IsTerminal(int(os.Stdin.Fd())) {
			fmt.Fprintln(os.Stderr, mcpTerminalHint)
		}
		newMCPServer(os.Stdout).serve(os.Stdin)
	},
}

const mcpTerminalHint = `NextDeploy MCP server is running and waiting for an AI client on stdin.
You don't run this by hand: Claude Code, Cursor or another MCP client starts it for you.
To set that up, run: nextdeploy mcp init
Press Ctrl+C to stop.`

var mcpInitCmd = &cobra.Command{
	Use:   "init",
	Short: "Scaffold MCP configuration for Claude Code, Cursor, Claude Desktop, or Antigravity IDE",
	Run: func(cmd *cobra.Command, args []string) {
		client, _ := cmd.Flags().GetString("client")
		scaffoldMCPConfig(client)
	},
}

func init() {
	mcpInitCmd.Flags().StringP("client", "c", "all", "Client to configure: claude-code, cursor, claude (Desktop), antigravity, or all")
	mcpCmd.AddCommand(mcpInitCmd)
	rootCmd.AddCommand(mcpCmd)
}

// ─── JSON-RPC 2.0 types ──────────────────────────────────────────────────────

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// isNotification reports whether the message has no id. JSON-RPC forbids
// replying to notifications, including with an error.
func (r *rpcRequest) isNotification() bool {
	return len(r.ID) == 0 || string(r.ID) == "null"
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  interface{}     `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int         `json:"code"`
	Message string      `json:"message"`
	Data    interface{} `json:"data,omitempty"`
}

type mcpToolAnnotations struct {
	Title           string `json:"title,omitempty"`
	ReadOnlyHint    bool   `json:"readOnlyHint"`
	DestructiveHint bool   `json:"destructiveHint"`
	IdempotentHint  bool   `json:"idempotentHint"`
	OpenWorldHint   bool   `json:"openWorldHint"`
}

type mcpTool struct {
	Name        string              `json:"name"`
	Description string              `json:"description"`
	InputSchema interface{}         `json:"inputSchema"`
	Annotations *mcpToolAnnotations `json:"annotations,omitempty"`
}

type mcpContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type mcpToolResult struct {
	Content []mcpContent `json:"content"`
	IsError bool         `json:"isError,omitempty"`
}

// Protocol versions this server speaks, newest first. On initialize we echo
// the client's version if we support it, otherwise offer our newest.
var mcpSupportedProtocolVersions = []string{"2025-06-18", "2025-03-26", "2024-11-05"}

// ─── Server ──────────────────────────────────────────────────────────────────

type mcpServer struct {
	outMu sync.Mutex
	out   io.Writer

	inflightMu sync.Mutex
	inflight   map[string]context.CancelFunc
	wg         sync.WaitGroup

	// runCLI runs a nextdeploy subcommand. Swapped out in tests.
	runCLI func(ctx context.Context, dir string, timeout time.Duration, args ...string) cliResult
}

func newMCPServer(out io.Writer) *mcpServer {
	return &mcpServer{
		out:      out,
		inflight: map[string]context.CancelFunc{},
		runCLI:   runNextdeployCLI,
	}
}

func (s *mcpServer) serve(in io.Reader) {
	reader := bufio.NewReaderSize(in, 1<<20)
	for {
		line, err := reader.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			s.handleLine(reader, line)
		}
		if err != nil {
			break
		}
	}
	// stdin closed: let running tool calls finish writing their results.
	s.wg.Wait()
}

func (s *mcpServer) handleLine(reader *bufio.Reader, line []byte) {
	msg := bytes.TrimSpace(line)

	// Tolerate LSP-style Content-Length framing from older clients.
	if bytes.HasPrefix(msg, []byte("Content-Length:")) {
		n, convErr := strconv.Atoi(strings.TrimSpace(string(msg[len("Content-Length:"):])))
		for {
			header, err := reader.ReadString('\n')
			if err != nil || strings.TrimSpace(header) == "" {
				break
			}
		}
		if convErr != nil || n <= 0 {
			s.sendError(nil, -32700, "Parse error: bad Content-Length header")
			return
		}
		buf := make([]byte, n)
		if _, err := io.ReadFull(reader, buf); err != nil {
			s.sendError(nil, -32700, "Parse error: "+err.Error())
			return
		}
		msg = bytes.TrimSpace(buf)
	}

	var req rpcRequest
	if err := json.Unmarshal(msg, &req); err != nil {
		s.sendError(nil, -32700, "Parse error: "+err.Error())
		return
	}
	s.handleRequest(&req)
}

func (s *mcpServer) write(resp rpcResponse) {
	if resp.ID == nil {
		resp.ID = json.RawMessage("null")
	}
	data, err := json.Marshal(resp)
	if err != nil {
		return
	}
	s.outMu.Lock()
	defer s.outMu.Unlock()
	_, _ = s.out.Write(append(data, '\n'))
}

func (s *mcpServer) sendResult(id json.RawMessage, result interface{}) {
	s.write(rpcResponse{JSONRPC: "2.0", ID: id, Result: result})
}

func (s *mcpServer) sendError(id json.RawMessage, code int, message string) {
	s.write(rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: code, Message: message}})
}

func (s *mcpServer) handleRequest(req *rpcRequest) {
	if req.isNotification() {
		s.handleNotification(req)
		return
	}

	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
		version := mcpSupportedProtocolVersions[0]
		for _, v := range mcpSupportedProtocolVersions {
			if v == p.ProtocolVersion {
				version = v
				break
			}
		}
		s.sendResult(req.ID, map[string]interface{}{
			"protocolVersion": version,
			"capabilities": map[string]interface{}{
				"tools": map[string]interface{}{},
			},
			"serverInfo": map[string]interface{}{
				"name":    "nextdeploy",
				"version": shared.Version,
			},
			"instructions": "Use nextdeploy_plan before nextdeploy_ship. Ship to a named preview environment first. " +
				"Production ship and rollback need confirm_production=true, and only after the user has approved it. " +
				"Confirm every deploy with nextdeploy_status.",
		})

	case "ping":
		s.sendResult(req.ID, map[string]interface{}{})

	case "tools/list":
		s.sendResult(req.ID, map[string]interface{}{"tools": getMCPTools()})

	case "tools/call":
		// Run tool calls concurrently so a long ship doesn't block pings
		// or cancellation.
		ctx, cancel := context.WithCancel(context.Background())
		key := string(req.ID)
		s.inflightMu.Lock()
		s.inflight[key] = cancel
		s.inflightMu.Unlock()

		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer func() {
				s.inflightMu.Lock()
				delete(s.inflight, key)
				s.inflightMu.Unlock()
				cancel()
			}()
			s.handleToolCall(ctx, req)
		}()

	default:
		s.sendError(req.ID, -32601, fmt.Sprintf("Method '%s' not found", req.Method))
	}
}

func (s *mcpServer) handleNotification(req *rpcRequest) {
	if req.Method != "notifications/cancelled" {
		return // notifications/initialized and anything unknown: no reply, ever
	}
	var p struct {
		RequestID json.RawMessage `json:"requestId"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return
	}
	s.inflightMu.Lock()
	cancel := s.inflight[string(p.RequestID)]
	s.inflightMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// ─── Tool definitions ────────────────────────────────────────────────────────

func strProp(desc string) map[string]interface{} {
	return map[string]interface{}{"type": "string", "description": desc}
}

func boolProp(desc string) map[string]interface{} {
	return map[string]interface{}{"type": "boolean", "description": desc}
}

func intProp(desc string) map[string]interface{} {
	return map[string]interface{}{"type": "integer", "description": desc}
}

func objSchema(props map[string]interface{}, required ...string) map[string]interface{} {
	s := map[string]interface{}{"type": "object", "properties": props}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

const (
	envDesc        = "Named environment, e.g. 'staging' or 'pr-42'. Leave empty for production."
	confirmProdDsc = "Must be true to act on production (no environment, or 'production'). Only set it after the user has explicitly approved a production change."
	projectDirDesc = "Path to the Next.js project (the folder with nextdeploy.yml). Defaults to the server's working directory."
)

func getMCPTools() []mcpTool {
	return []mcpTool{
		{
			Name:        "nextdeploy_inspect",
			Description: "Returns the compiled Next.js metadata from the last `nextdeploy build`: routes and how each one renders, Server Actions, middleware matchers, and detected integrations. Returns status 'unbuilt' if the app hasn't been built yet.",
			InputSchema: objSchema(map[string]interface{}{"project_dir": strProp(projectDirDesc)}),
			Annotations: &mcpToolAnnotations{Title: "Inspect Next.js build", ReadOnlyHint: true, IdempotentHint: true},
		},
		{
			Name:        "nextdeploy_plan",
			Description: "Dry run: compares the Cloudflare resources declared in nextdeploy.yml with what exists in the account and returns the diff. Changes nothing. Cloudflare targets only. drift=true means an immutable resource differs and needs a human decision.",
			InputSchema: objSchema(map[string]interface{}{
				"environment": strProp(envDesc),
				"only":        strProp("Limit the plan to modules: 'dataplane', 'edge', or 'dataplane,edge'."),
				"project_dir": strProp(projectDirDesc),
			}),
			Annotations: &mcpToolAnnotations{Title: "Plan infrastructure changes", ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: true},
		},
		{
			Name:        "nextdeploy_ship",
			Description: "Builds and deploys the app to the target in nextdeploy.yml (VPS, Cloudflare Workers, or AWS) by running `nextdeploy ship --json`. Can take several minutes. Returns {result: {status, stage, error, live_url, preview_url, verified, build, git_commit, ...}} and, on failure, log_tail with the build or deploy output. Deploy to a named environment first; production requires confirm_production=true.",
			InputSchema: objSchema(map[string]interface{}{
				"environment":        strProp(envDesc),
				"confirm_production": boolProp(confirmProdDsc),
				"verify":             boolProp("Fail the deploy if the post-deploy smoke check fails. Defaults to true."),
				"force":              boolProp("Full rebuild even if the incremental build cache matches."),
				"canary":             intProp("Cloudflare only: percentage (1-99) of traffic to send to the new version."),
				"project_dir":        strProp(projectDirDesc),
			}),
			Annotations: &mcpToolAnnotations{Title: "Deploy", DestructiveHint: true, OpenWorldHint: true},
		},
		{
			Name:        "nextdeploy_status",
			Description: "Runs `nextdeploy status --json`: queries the provider (or the VPS daemon) and probes the live URL. healthy=false means the app is degraded, unreachable, or not deployed.",
			InputSchema: objSchema(map[string]interface{}{
				"environment": strProp(envDesc),
				"project_dir": strProp(projectDirDesc),
			}),
			Annotations: &mcpToolAnnotations{Title: "Deployment status", ReadOnlyHint: true, OpenWorldHint: true},
		},
		{
			Name:        "nextdeploy_logs",
			Description: "Returns recent error logs as a grouped triage summary by running `nextdeploy logs --errors --since <since> --json`. The historical query works for Cloudflare Workers; on other targets the stream is cut off after about 45 seconds.",
			InputSchema: objSchema(map[string]interface{}{
				"since":       strProp("How far back to look, as a Go duration: '15m', '1h', '24h'. Defaults to '15m'."),
				"route":       strProp("Only show logs for this route, e.g. '/api/checkout'."),
				"all":         boolProp("Include non-error events too."),
				"environment": strProp(envDesc),
				"project_dir": strProp(projectDirDesc),
			}),
			Annotations: &mcpToolAnnotations{Title: "Recent logs", ReadOnlyHint: true, OpenWorldHint: true},
		},
		{
			Name:        "nextdeploy_traffic",
			Description: "VPS only. Who is hitting the app, from the Caddy access log, by running `nextdeploy logs traffic --since <since> --json`: requests per visitor class (human, verified-bot, declared-bot, fake-bot, scanner, automation), per country, per serving layer (caddy-static, go-sidecar with HIT/STALE, node with the sidecar's fallback reason), crawler verification, and the IPs of fake bots and scanners.",
			InputSchema: objSchema(map[string]interface{}{
				"since":       strProp("How far back to analyze: '1h', '24h', '7d'. Defaults to '24h'."),
				"top":         intProp("Rows per section (default 10)."),
				"environment": strProp(envDesc),
				"project_dir": strProp(projectDirDesc),
			}),
			Annotations: &mcpToolAnnotations{Title: "VPS traffic & bots", ReadOnlyHint: true, OpenWorldHint: true},
		},
		{
			Name:        "nextdeploy_security_check",
			Description: "VPS only. Looks for signs the server was hacked, by running `nextdeploy security check --json`: crypto-miners, programs running from /tmp, extra UID-0 accounts, an SSH login that succeeded after password guessing, app files changed after deploy, and new SSH keys/users/sudo rules/cron jobs/services since the baseline; plus open doors (password SSH, no firewall, updates off). Returns findings sorted by severity and a verdict. Read-only: it never accepts changes into the baseline.",
			InputSchema: objSchema(map[string]interface{}{
				"environment": strProp(envDesc),
				"project_dir": strProp(projectDirDesc),
			}),
			Annotations: &mcpToolAnnotations{Title: "VPS security check", ReadOnlyHint: true, OpenWorldHint: true},
		},
		{
			Name:        "nextdeploy_rollback",
			Description: "Switches traffic back to an earlier release by running `nextdeploy rollback`. No rebuild. Production requires confirm_production=true.",
			InputSchema: objSchema(map[string]interface{}{
				"steps":              intProp("How many releases to go back (default 1, at most the retention limit of 5)."),
				"to":                 strProp("Git commit SHA (full or short) of the release to restore. Can't be combined with steps."),
				"environment":        strProp(envDesc),
				"confirm_production": boolProp(confirmProdDsc),
				"project_dir":        strProp(projectDirDesc),
			}),
			Annotations: &mcpToolAnnotations{Title: "Roll back", DestructiveHint: true, OpenWorldHint: true},
		},
		{
			Name:        "nextdeploy_trace",
			Description: "Records an agent checkpoint (objective, unfinished work, and git-modified files) in .nextdeploy/trace/ so a person or another agent can take over.",
			InputSchema: objSchema(map[string]interface{}{
				"objective":       strProp("What you're working on and what you've finished."),
				"unfinished_work": strProp("What's left, or what's blocking you."),
				"agent":           strProp("Agent name, e.g. 'claude-code', 'cursor', 'antigravity'."),
				"model":           strProp("Model identifier."),
				"project_dir":     strProp(projectDirDesc),
			}, "objective"),
			Annotations: &mcpToolAnnotations{Title: "Save checkpoint", IdempotentHint: false},
		},
		{
			Name:        "nextdeploy_takeover",
			Description: "Returns the Developer Takeover Brief built from the latest checkpoint and deploy events in .nextdeploy/trace/.",
			InputSchema: objSchema(map[string]interface{}{"project_dir": strProp(projectDirDesc)}),
			Annotations: &mcpToolAnnotations{Title: "Takeover brief", ReadOnlyHint: true, IdempotentHint: true},
		},
	}
}

// ─── Tool execution ──────────────────────────────────────────────────────────

var (
	mcpCommitPattern = regexp.MustCompile(`^[0-9a-fA-F]{4,40}$`)
	mcpOnlyPattern   = regexp.MustCompile(`^(dataplane|edge)(,(dataplane|edge))?$`)
)

const (
	mcpShipTimeout     = 30 * time.Minute
	mcpRollbackTimeout = 5 * time.Minute
	mcpQueryTimeout    = 2 * time.Minute
	mcpLogsTimeout     = 45 * time.Second
	// DNS-verifying crawler claims over a week of logs can take a while.
	mcpTrafficTimeout  = 3 * time.Minute
	mcpOutputTailBytes = 12000
)

type toolArgs map[string]interface{}

func (a toolArgs) str(k string) string {
	v, _ := a[k].(string)
	return strings.TrimSpace(v)
}

func (a toolArgs) boolean(k string, def bool) bool {
	if v, ok := a[k].(bool); ok {
		return v
	}
	return def
}

// integer accepts JSON numbers (float64) and numeric strings.
func (a toolArgs) integer(k string) (n int, present bool, err error) {
	switch v := a[k].(type) {
	case nil:
		return 0, false, nil
	case float64:
		if v != float64(int(v)) {
			return 0, true, fmt.Errorf("%s must be a whole number", k)
		}
		return int(v), true, nil
	case string:
		n, err = strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return 0, true, fmt.Errorf("%s must be an integer", k)
		}
		return n, true, nil
	default:
		return 0, true, fmt.Errorf("%s must be an integer", k)
	}
}

// environmentArg validates the environment name before it reaches argv, so a
// value like "--force" can't be smuggled in as a flag.
func environmentArg(a toolArgs) (string, error) {
	env := a.str("environment")
	if env == "" {
		return "", nil
	}
	if !environmentPattern.MatchString(env) {
		return "", fmt.Errorf("invalid environment %q: use lowercase letters, digits and hyphens, e.g. pr-42 or staging", env)
	}
	return env, nil
}

func isProduction(env string) bool {
	return env == "" || env == "production"
}

// projectDir resolves project_dir, defaulting to the working directory.
func projectDir(a toolArgs) (string, error) {
	dir := a.str("project_dir")
	if dir == "" {
		return os.Getwd()
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(abs)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("project_dir %q is not a directory", dir)
	}
	return abs, nil
}

func (s *mcpServer) handleToolCall(ctx context.Context, req *rpcRequest) {
	var params struct {
		Name      string   `json:"name"`
		Arguments toolArgs `json:"arguments"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil {
		s.sendError(req.ID, -32602, "Invalid params: "+err.Error())
		return
	}
	if params.Arguments == nil {
		params.Arguments = toolArgs{}
	}

	payload, isErr, rpcErr := s.callTool(ctx, params.Name, params.Arguments)
	if rpcErr != nil {
		s.sendError(req.ID, rpcErr.Code, rpcErr.Message)
		return
	}
	s.sendToolResult(req.ID, payload, isErr)
}

func toolError(msg string) (payload interface{}, isErr bool, rpcErr *rpcError) {
	return map[string]interface{}{"error": msg}, true, nil
}

// callTool is the dispatcher for every MCP tool: one flat switch arm per tool,
// each validating its own args and mapping to one CLI invocation.
//
//nolint:gocognit,gocyclo,cyclop,funlen,maintidx // a flat per-tool switch; splitting it would scatter the tool table.
func (s *mcpServer) callTool(ctx context.Context, name string, a toolArgs) (result interface{}, isErr bool, rpcErr *rpcError) {
	known := false
	for _, t := range getMCPTools() {
		if t.Name == name {
			known = true
			break
		}
	}
	if !known {
		return nil, false, &rpcError{Code: -32602, Message: fmt.Sprintf("Unknown tool '%s'", name)}
	}

	dir, err := projectDir(a)
	if err != nil {
		return toolError(err.Error())
	}

	switch name {
	case "nextdeploy_inspect":
		payload, err := loadMetadataIn(dir)
		if err != nil {
			return map[string]interface{}{
				"status":  "unbuilt",
				"message": "No compiled metadata found. Run `nextdeploy build` (or ship) first.",
				"dir":     dir,
			}, false, nil
		}
		return payload, false, nil

	case "nextdeploy_plan":
		env, err := environmentArg(a)
		if err != nil {
			return toolError(err.Error())
		}
		args := []string{"plan", "--json"}
		if env != "" {
			args = append(args, "--environment", env)
		}
		if only := a.str("only"); only != "" {
			if !mcpOnlyPattern.MatchString(only) {
				return toolError("only must be 'dataplane', 'edge', or 'dataplane,edge'")
			}
			args = append(args, "--only", only)
		}
		res := s.runCLI(ctx, dir, mcpQueryTimeout, args...)
		// Exit codes: 0 clean, 2 immutable drift (still a valid plan), anything else a failure.
		if res.ExitCode == 0 || res.ExitCode == 2 {
			if plan, ok := extractJSON(res.Stdout); ok {
				return map[string]interface{}{"drift": res.ExitCode == 2, "plan": plan}, false, nil
			}
		}
		return res.toPayload(), true, nil

	case "nextdeploy_status":
		env, err := environmentArg(a)
		if err != nil {
			return toolError(err.Error())
		}
		args := []string{"status", "--json"}
		if env != "" {
			args = append(args, "--environment", env)
		}
		res := s.runCLI(ctx, dir, mcpQueryTimeout, args...)
		if status, ok := extractJSON(res.Stdout); ok {
			// status exits 1 when the probe fails or nothing is deployed but
			// still prints JSON. That's an answer, not a tool failure.
			return map[string]interface{}{"healthy": res.ExitCode == 0, "status": status}, false, nil
		}
		return res.toPayload(), true, nil

	case "nextdeploy_logs":
		env, err := environmentArg(a)
		if err != nil {
			return toolError(err.Error())
		}
		since := a.str("since")
		if since == "" {
			since = "15m"
		}
		if d, err := time.ParseDuration(since); err != nil || d <= 0 {
			return toolError("since must be a positive duration like '15m' or '1h'")
		}
		args := []string{"logs", "--errors", "--since", since, "--json"}
		if route := a.str("route"); route != "" {
			if !strings.HasPrefix(route, "/") {
				return toolError("route must start with '/'")
			}
			args = append(args, "--route", route)
		}
		if a.boolean("all", false) {
			args = append(args, "--all")
		}
		if env != "" {
			args = append(args, "--environment", env)
		}
		res := s.runCLI(ctx, dir, mcpLogsTimeout, args...)
		if res.ExitCode == 0 {
			if logs, ok := extractJSON(res.Stdout); ok {
				return logs, false, nil
			}
		}
		// A timed-out stream still carries useful lines.
		return res.toPayload(), res.ExitCode != 0 && !res.TimedOut, nil

	case "nextdeploy_traffic":
		env, err := environmentArg(a)
		if err != nil {
			return toolError(err.Error())
		}
		since := a.str("since")
		if since == "" {
			since = "24h"
		}
		if _, err := parseSince(since); err != nil {
			return toolError("since must be a positive duration like '1h', '24h' or '7d'")
		}
		args := []string{"logs", "traffic", "--since", since, "--json"}
		top, hasTop, err := a.integer("top")
		if err != nil {
			return toolError(err.Error())
		}
		if hasTop {
			if top < 1 || top > 200 {
				return toolError("top must be between 1 and 200")
			}
			args = append(args, "--top", strconv.Itoa(top))
		}
		if env != "" {
			args = append(args, "--environment", env)
		}
		res := s.runCLI(ctx, dir, mcpTrafficTimeout, args...)
		if res.ExitCode == 0 {
			if rep, ok := extractJSON(res.Stdout); ok {
				return rep, false, nil
			}
		}
		return res.toPayload(), true, nil

	case "nextdeploy_security_check":
		env, err := environmentArg(a)
		if err != nil {
			return toolError(err.Error())
		}
		args := []string{"security", "check", "--json"}
		if env != "" {
			args = append(args, "--environment", env)
		}
		res := s.runCLI(ctx, dir, mcpQueryTimeout, args...)
		// Exit 2/3 mean high/critical findings: that's the answer, not a
		// tool failure.
		if res.ExitCode == 0 || res.ExitCode == 2 || res.ExitCode == 3 {
			if rep, ok := extractJSON(res.Stdout); ok {
				return rep, false, nil
			}
		}
		return res.toPayload(), true, nil

	case "nextdeploy_ship":
		env, err := environmentArg(a)
		if err != nil {
			return toolError(err.Error())
		}
		if isProduction(env) && !a.boolean("confirm_production", false) {
			return toolError("Refusing to deploy to production without confirm_production=true. " +
				"Deploy to a preview environment (e.g. environment='pr-42') or ask the user to approve production.")
		}
		args := []string{"ship", "--json"}
		if a.boolean("verify", true) {
			args = append(args, "--verify")
		}
		if a.boolean("force", false) {
			args = append(args, "--force")
		}
		if canary, set, err := a.integer("canary"); err != nil {
			return toolError(err.Error())
		} else if set {
			if canary < 1 || canary > 99 {
				return toolError("canary must be between 1 and 99")
			}
			args = append(args, "--canary", strconv.Itoa(canary))
		}
		if env != "" {
			args = append(args, "--environment", env)
		}
		res := s.runCLI(ctx, dir, mcpShipTimeout, args...)
		report, ok := extractJSON(res.Stdout)
		if !ok {
			return res.toPayload(), true, nil
		}
		out := map[string]interface{}{"result": report}
		if res.ExitCode != 0 {
			// The report names the failed stage; the log tail has the details
			// (for a build failure, the Next.js compiler output).
			out["log_tail"] = tail(stripANSI(res.Stderr), mcpOutputTailBytes)
		}
		return out, res.ExitCode != 0, nil

	case "nextdeploy_rollback":
		env, err := environmentArg(a)
		if err != nil {
			return toolError(err.Error())
		}
		if isProduction(env) && !a.boolean("confirm_production", false) {
			return toolError("Refusing to roll back production without confirm_production=true. Ask the user to approve it first.")
		}
		args := []string{"rollback"}
		steps, stepsSet, err := a.integer("steps")
		if err != nil {
			return toolError(err.Error())
		}
		to := a.str("to")
		switch {
		case to != "" && stepsSet:
			return toolError("use either steps or to, not both")
		case to != "":
			if !mcpCommitPattern.MatchString(to) {
				return toolError("to must be a git commit SHA (4-40 hex characters)")
			}
			args = append(args, "--to", to)
		case stepsSet:
			if steps < 1 || steps > 5 {
				return toolError("steps must be between 1 and 5")
			}
			args = append(args, "--steps", strconv.Itoa(steps))
		}
		if env != "" {
			args = append(args, "--environment", env)
		}
		res := s.runCLI(ctx, dir, mcpRollbackTimeout, args...)
		return res.toPayload(), res.ExitCode != 0, nil

	case "nextdeploy_trace":
		objective := a.str("objective")
		if objective == "" {
			objective = a.str("message") // accepted for older clients
		}
		if objective == "" {
			return toolError("objective is required")
		}
		agent := a.str("agent")
		if agent == "" {
			agent = "ai-coding-agent"
		}
		modified, _ := agenttrace.GetGitModifiedFiles(dir)
		cp := agenttrace.HandoffCheckpoint{
			SessionID:      fmt.Sprintf("session-%d", time.Now().Unix()),
			Agent:          agent,
			Model:          a.str("model"),
			Objective:      objective,
			Timestamp:      time.Now().UTC(),
			ModifiedFiles:  modified,
			UnfinishedWork: a.str("unfinished_work"),
		}
		if err := agenttrace.SaveCheckpoint(dir, cp); err != nil {
			return toolError(err.Error())
		}
		return map[string]interface{}{
			"status":          "saved",
			"objective":       cp.Objective,
			"unfinished_work": cp.UnfinishedWork,
			"modified_files":  cp.ModifiedFiles,
			"trace_dir":       agenttrace.GetTraceDir(dir),
		}, false, nil

	case "nextdeploy_takeover":
		brief, err := agenttrace.GenerateTakeoverBrief(dir)
		if err != nil {
			return map[string]interface{}{
				"brief": "No agent trace found in .nextdeploy/trace/. Save one with nextdeploy_trace.",
			}, false, nil
		}
		return map[string]interface{}{"brief": brief}, false, nil
	}

	return nil, false, &rpcError{Code: -32602, Message: fmt.Sprintf("Unknown tool '%s'", name)}
}

// loadMetadataIn reads the compiled metadata relative to dir without
// changing the process working directory (other tool calls run concurrently).
func loadMetadataIn(dir string) (nextcore.NextCorePayload, error) {
	var payload nextcore.NextCorePayload
	path := nextcore.MetadataFileName
	if !filepath.IsAbs(path) {
		path = filepath.Join(dir, path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return payload, err
	}
	err = json.Unmarshal(data, &payload)
	return payload, err
}

func (s *mcpServer) sendToolResult(id json.RawMessage, payload interface{}, isError bool) {
	data, err := json.MarshalIndent(payload, "", "  ")
	text := string(data)
	if err != nil {
		text = fmt.Sprintf("failed to encode result: %v", err)
		isError = true
	}
	s.sendResult(id, mcpToolResult{
		Content: []mcpContent{{Type: "text", Text: text}},
		IsError: isError,
	})
}

// ─── Running the CLI ─────────────────────────────────────────────────────────

type cliResult struct {
	Command  string
	ExitCode int
	Stdout   string
	Stderr   string
	TimedOut bool
	Canceled bool
	Err      error
}

func (r *cliResult) toPayload() map[string]interface{} {
	out := map[string]interface{}{
		"command":   r.Command,
		"exit_code": r.ExitCode,
		"output":    tail(stripANSI(r.Stdout), mcpOutputTailBytes),
	}
	// Logs and errors go to stderr, so that's usually where the answer is.
	if errOut := strings.TrimSpace(stripANSI(r.Stderr)); errOut != "" {
		out["stderr"] = tail(errOut, mcpOutputTailBytes)
	}
	if r.TimedOut {
		out["timed_out"] = true
	}
	if r.Canceled {
		out["canceled"] = true
	}
	if r.Err != nil && !r.TimedOut && !r.Canceled {
		out["error"] = r.Err.Error()
	}
	return out
}

// mcpChildEnv marks a CLI process started by the MCP server, so it skips the
// update check and the help footer.
const mcpChildEnv = "NEXTDEPLOY_MCP_CHILD"

func runNextdeployCLI(ctx context.Context, dir string, timeout time.Duration, args ...string) cliResult {
	res := cliResult{Command: "nextdeploy " + strings.Join(args, " ")}

	exe, err := os.Executable()
	if err != nil {
		res.ExitCode, res.Err = -1, fmt.Errorf("cannot locate nextdeploy binary: %w", err)
		return res
	}

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, exe, args...) // #nosec G204 -- re-executes our own binary with validated args
	cmd.Dir = dir
	// No stdin: anything that tries to prompt gets EOF and fails instead of hanging.
	cmd.Stdin = nil
	cmd.Env = append(os.Environ(), "NO_COLOR=1", mcpChildEnv+"=1")
	cmd.WaitDelay = 5 * time.Second

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err = cmd.Run()
	res.Stdout, res.Stderr = stdout.String(), stderr.String()

	switch {
	case errors.Is(runCtx.Err(), context.DeadlineExceeded):
		res.TimedOut, res.ExitCode = true, -1
	case ctx.Err() != nil:
		res.Canceled, res.ExitCode = true, -1
	case err != nil:
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			res.ExitCode = exitErr.ExitCode()
		} else {
			res.ExitCode, res.Err = -1, err
		}
	}
	return res
}

var ansiPattern = regexp.MustCompile(`\x1b\[[0-9;?]*[\x20-\x2f]*[\x40-\x7e]`)

func stripANSI(s string) string { return ansiPattern.ReplaceAllString(s, "") }

func tail(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return "…(earlier output truncated)…\n" + s[len(s)-n:]
}

// extractJSON finds the JSON document in CLI output. The CLI's logger also
// writes to stdout, so we look for the first line that starts with '{' or '['
// and decode one value from there.
func extractJSON(out string) (json.RawMessage, bool) {
	out = stripANSI(out)
	offset := 0
	for _, line := range strings.SplitAfter(out, "\n") {
		trimmed := strings.TrimLeft(line, " \t")
		if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
			dec := json.NewDecoder(strings.NewReader(out[offset:]))
			var raw json.RawMessage
			if err := dec.Decode(&raw); err == nil {
				return raw, true
			}
		}
		offset += len(line)
	}
	return nil, false
}

// ─── mcp init ────────────────────────────────────────────────────────────────

func mcpServerEntry(execPath string) map[string]interface{} {
	return map[string]interface{}{"command": execPath, "args": []string{"mcp"}}
}

// mergeMCPConfig adds or replaces the "nextdeploy" server in an mcpServers
// JSON file, keeping any other servers already configured there.
func mergeMCPConfig(path string, entry map[string]interface{}) error {
	doc := map[string]interface{}{}
	if data, err := os.ReadFile(path); err == nil && len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, &doc); err != nil {
			return fmt.Errorf("%s is not valid JSON; not touching it: %w", path, err)
		}
	}
	servers, _ := doc["mcpServers"].(map[string]interface{})
	if servers == nil {
		servers = map[string]interface{}{}
	}
	servers["nextdeploy"] = entry
	doc["mcpServers"] = servers

	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o600)
}

func scaffoldMCPConfig(client string) {
	cwd, err := os.Getwd()
	if err != nil {
		fmt.Printf("✗ Error: %v\n", err)
		return
	}

	// Project-level files are usually committed, so write the plain command
	// name rather than this machine's absolute binary path.
	const projectCmd = "nextdeploy"
	client = strings.ToLower(client)
	known := false

	write := func(label, path string) {
		if err := mergeMCPConfig(path, mcpServerEntry(projectCmd)); err != nil {
			fmt.Printf("✗ %s: %v\n", label, err)
			return
		}
		fmt.Printf("✓ %s MCP config: %s\n", label, path)
	}

	if client == "all" || client == "claude-code" {
		known = true
		write("Claude Code", filepath.Join(cwd, ".mcp.json"))
	}
	if client == "all" || client == "cursor" {
		known = true
		write("Cursor", filepath.Join(cwd, ".cursor", "mcp.json"))
	}
	if client == "all" || client == "antigravity" {
		known = true
		write("Antigravity", filepath.Join(cwd, ".antigravity", "mcp_servers.json"))
	}
	if client == "all" || client == "claude" {
		known = true
		// Claude Desktop doesn't inherit your shell PATH, so use the absolute path.
		execPath, err := os.Executable()
		if err != nil {
			execPath = "nextdeploy"
		}
		home, _ := os.UserHomeDir()
		claudeFile := filepath.Join(home, "Library", "Application Support", "Claude", "claude_desktop_config.json")
		entry, _ := json.MarshalIndent(map[string]interface{}{"nextdeploy": mcpServerEntry(execPath)}, "  ", "  ")
		fmt.Printf("ℹ Claude Desktop: add this under \"mcpServers\" in %s, then restart Claude Desktop:\n  %s\n", claudeFile, entry)
	}

	if !known {
		fmt.Printf("✗ Unknown client %q. Use claude-code, cursor, claude, antigravity, or all.\n", client)
	}
}
