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

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/aynaash/nextdeploy/v3/cli/internal/bugreport"
	"github.com/aynaash/nextdeploy/v3/cli/internal/fleet"
	"github.com/aynaash/nextdeploy/v3/shared"
	"github.com/aynaash/nextdeploy/v3/shared/agenttrace"
	"github.com/aynaash/nextdeploy/v3/shared/nextcore"
)

// newMCPCmd returns a fresh `mcp` command with its `init` subcommand.
func newMCPCmd() *cobra.Command {
	var trustClientApproval bool

	cmd := &cobra.Command{
		Use:   cmdMCP,
		Short: "Start the Model Context Protocol (MCP) server or configure clients",
		Long: "Runs the NextDeploy Model Context Protocol (MCP) server over stdio for AI coding agents " +
			"(Claude Code, Cursor, Antigravity IDE, Windsurf). Deploy tools run the real nextdeploy CLI " +
			"as a child process, so they do exactly what the matching CLI command does.",
		RunE: func(_ *cobra.Command, _ []string) error {
			// Run by hand, the server just waits for JSON-RPC on stdin and looks
			// frozen. Say so on stderr; stdout stays clean for the protocol.
			if term.IsTerminal(int(os.Stdin.Fd())) {
				fmt.Fprintln(os.Stderr, mcpTerminalHint)
			}

			server := newMCPServer(os.Stdout)
			server.trustClientApproval = trustClientApproval
			server.serve(os.Stdin)

			return nil
		},
	}

	cmd.Flags().BoolVar(&trustClientApproval, flagTrustClientApproval, false,
		"Allow production changes from clients that cannot show NextDeploy's confirmation prompt "+
			"(no MCP elicitation). Use only if your client asks you before every destructive tool.")

	cmd.AddCommand(newMCPInitCmd())

	return cmd
}

// flagTrustClientApproval is the `nextdeploy mcp` flag that lets production
// changes through from clients that cannot be asked (see confirmWithUser).
const flagTrustClientApproval = "trust-client-approval"

const mcpTerminalHint = `NextDeploy MCP server is running and waiting for an AI client on stdin.
You don't run this by hand: Claude Code, Cursor or another MCP client starts it for you.
To set that up, run: nextdeploy mcp init
Press Ctrl+C to stop.`

// Clients `nextdeploy mcp init --client` knows how to configure.
const (
	mcpClientAll         = "all"
	mcpClientClaudeCode  = "claude-code"
	mcpClientCursor      = "cursor"
	mcpClientAntigravity = "antigravity"
	mcpClientClaude      = "claude" // Claude Desktop.
)

// newMCPInitCmd returns a fresh `mcp init` command. Each call has its own
// --client value.
func newMCPInitCmd() *cobra.Command {
	var client string

	cmd := &cobra.Command{
		Use:   cmdInit,
		Short: "Scaffold MCP configuration for Claude Code, Cursor, Claude Desktop, or Antigravity IDE",
		RunE: func(_ *cobra.Command, _ []string) error {
			scaffoldMCPConfig(client)

			return nil
		},
	}

	cmd.Flags().StringVarP(&client, "client", "c", mcpClientAll,
		"Client to configure: claude-code, cursor, claude (Desktop), antigravity, or all")

	return cmd
}

// ─── JSON-RPC 2.0 types ──────────────────────────────────────────────────────.

// mcpJSONRPCVersion is the only JSON-RPC version MCP speaks.
const mcpJSONRPCVersion = "2.0"

// JSON-RPC 2.0 error codes.
const (
	mcpCodeParseError     = -32700
	mcpCodeMethodNotFound = -32601
	mcpCodeInvalidParams  = -32602
)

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
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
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
	InputSchema any                 `json:"inputSchema"`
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

// mcpSupportedProtocolVersions lists the protocol versions this server
// speaks, newest first. On initialize we echo the client's version if we
// support it, otherwise offer our newest.
func mcpSupportedProtocolVersions() []string {
	return []string{"2025-06-18", "2025-03-26", "2024-11-05"}
}

// ─── Server ──────────────────────────────────────────────────────────────────.

// mcpMaxLineBytes caps one message: a newline-delimited line, a framing
// header line, and a Content-Length framed body. Anything larger is refused
// with a parse error before it is buffered.
const mcpMaxLineBytes = 1 << 20

// mcpTooLargeMsg is the parse error for a message over mcpMaxLineBytes.
// skipErr, when set, says why the oversized body could not be skipped.
func mcpTooLargeMsg(skipErr error) string {
	msg := fmt.Sprintf("Parse error: message exceeds the %d-byte limit", mcpMaxLineBytes)
	if skipErr != nil {
		msg += " (skipping its body: " + skipErr.Error() + ")"
	}

	return msg
}

// mcpContentLengthHeader starts an LSP-style framed message.
const mcpContentLengthHeader = "Content-Length:"

// Keys of the JSON objects this server returns.
const (
	mcpKeyName    = "name"
	mcpKeyVersion = "version"
	mcpKeyTools   = "tools"
	mcpKeyStatus  = "status"
	mcpKeyHealthy = "healthy"
	mcpKeyBrief   = "brief"
	mcpKeyCommand = "command"
	mcpKeyPlan    = "plan"
	mcpKeyMessage = "message"
)

// mcpServerName is the server's name in serverInfo and in client configs.
const mcpServerName = "nextdeploy"

type mcpServer struct {
	outMu sync.Mutex
	out   io.Writer

	inflightMu sync.Mutex
	inflight   map[string]context.CancelFunc
	wg         sync.WaitGroup

	// pendingMu guards the requests the server sent the client and what the
	// client said it supports.
	pendingMu     sync.Mutex
	pending       map[string]chan rpcInbound
	nextRequestID int
	canElicit     bool
	clientGone    bool

	// trustClientApproval lets production changes through when the client
	// cannot be asked (no elicitation). Set only from the command line
	// (--trust-client-approval), never from a tool argument.
	trustClientApproval bool

	// runCLI runs a nextdeploy subcommand. Swapped out in tests.
	runCLI func(ctx context.Context, dir string, timeout time.Duration, args ...string) cliResult

	// github finds the user's gh CLI for nextdeploy_report_issue. Swapped
	// out in tests, which never run the real gh.
	github func() bugreport.GitHub
}

func newMCPServer(out io.Writer) *mcpServer {
	return &mcpServer{
		outMu:      sync.Mutex{},
		out:        out,
		inflightMu: sync.Mutex{},
		inflight:   map[string]context.CancelFunc{},
		wg:         sync.WaitGroup{},

		pendingMu:     sync.Mutex{},
		pending:       map[string]chan rpcInbound{},
		nextRequestID: 0,
		canElicit:     false,
		clientGone:    false,

		trustClientApproval: false,

		runCLI: runNextdeployCLI,
		github: mcpDefaultGitHub,
	}
}

func (s *mcpServer) serve(in io.Reader) {
	reader := bufio.NewReaderSize(in, mcpMaxLineBytes)
	for {
		line, tooLong, err := mcpReadLine(reader)
		if tooLong {
			s.sendError(nil, mcpCodeParseError, mcpTooLargeMsg(nil))
		} else if len(bytes.TrimSpace(line)) > 0 {
			s.handleLine(reader, line)
		}

		if err != nil {
			break
		}
	}
	// stdin closed: nobody can answer a question now, so wake any tool call
	// waiting for the user, then let running tool calls finish writing.
	s.clientClosed()
	s.wg.Wait()
}

// mcpReadLine reads one line of at most mcpMaxLineBytes (the reader's buffer
// size), newline included. A longer line is consumed up to and including its
// newline without being kept, and reported with tooLong. err is the read
// error that ended the line, io.EOF at the end of input.
func mcpReadLine(reader *bufio.Reader) (line []byte, tooLong bool, err error) {
	chunk, err := reader.ReadSlice('\n')
	if !errors.Is(err, bufio.ErrBufferFull) {
		// ReadSlice's result is only valid until the next read: copy it.
		return bytes.Clone(chunk), false, err
	}

	for errors.Is(err, bufio.ErrBufferFull) {
		_, err = reader.ReadSlice('\n')
	}

	return nil, true, err //nolint:wrapcheck // io.EOF must stay unwrapped for callers.
}

func (s *mcpServer) handleLine(reader *bufio.Reader, line []byte) {
	msg := bytes.TrimSpace(line)

	// Tolerate LSP-style Content-Length framing from older clients.
	if bytes.HasPrefix(msg, []byte(mcpContentLengthHeader)) {
		framed, ok := s.readFramedMessage(reader, msg)
		if !ok {
			return
		}

		msg = framed
	}

	// A response to a request the server sent (an elicitation).
	if s.deliverResponse(msg) {
		return
	}

	var req rpcRequest

	err := json.Unmarshal(msg, &req)
	if err != nil {
		s.sendError(nil, mcpCodeParseError, "Parse error: "+err.Error())

		return
	}

	s.handleRequest(&req)
}

// readFramedMessage reads the body of a Content-Length framed message whose
// first header line is header. On failure it has already replied with a
// parse error and returns false.
func (s *mcpServer) readFramedMessage(reader *bufio.Reader, header []byte) ([]byte, bool) {
	length, convErr := strconv.Atoi(strings.TrimSpace(string(header[len(mcpContentLengthHeader):])))

	mcpSkipHeaders(reader)

	if convErr != nil || length <= 0 {
		s.sendError(nil, mcpCodeParseError, "Parse error: bad Content-Length header")

		return nil, false
	}

	if length > mcpMaxLineBytes {
		// Skip the body without buffering it, so the next message starts
		// where the client meant it to.
		_, err := io.CopyN(io.Discard, reader, int64(length))
		s.sendError(nil, mcpCodeParseError, mcpTooLargeMsg(err))

		return nil, false
	}

	// Read through a LimitReader instead of allocating length bytes up
	// front: even under the cap, the header is client input, and memory
	// should only grow with bytes that actually arrive.
	buf, err := io.ReadAll(io.LimitReader(reader, int64(length)))
	if err == nil && len(buf) < length {
		err = io.ErrUnexpectedEOF
		if len(buf) == 0 {
			err = io.EOF
		}
	}

	if err != nil {
		s.sendError(nil, mcpCodeParseError, "Parse error: "+err.Error())

		return nil, false
	}

	return bytes.TrimSpace(buf), true
}

// mcpSkipHeaders consumes the remaining header lines, up to and including the
// blank line that ends them.
func mcpSkipHeaders(reader *bufio.Reader) {
	for {
		header, tooLong, err := mcpReadLine(reader)
		if err != nil || (!tooLong && len(bytes.TrimSpace(header)) == 0) {
			return
		}
	}
}

func (s *mcpServer) write(resp rpcResponse) {
	if resp.ID == nil {
		resp.ID = json.RawMessage("null")
	}

	s.writeMessage(resp)
}

// writeMessage writes one JSON-RPC message as a line.
func (s *mcpServer) writeMessage(msg any) {
	data, err := json.Marshal(msg)
	if err != nil {
		return
	}

	s.outMu.Lock()
	defer s.outMu.Unlock()

	_, err = s.out.Write(append(data, '\n'))
	if err != nil {
		// stdout is the protocol channel, so the failure can only be reported
		// on stderr, which MCP clients show as the server log.
		fmt.Fprintf(os.Stderr, "nextdeploy mcp: write response: %v\n", err)
	}
}

func (s *mcpServer) sendResult(id json.RawMessage, result any) {
	s.write(rpcResponse{JSONRPC: mcpJSONRPCVersion, ID: id, Result: result, Error: nil})
}

func (s *mcpServer) sendError(id json.RawMessage, code int, message string) {
	s.write(rpcResponse{
		JSONRPC: mcpJSONRPCVersion,
		ID:      id,
		Result:  nil,
		Error:   &rpcError{Code: code, Message: message, Data: nil},
	})
}

func (s *mcpServer) handleRequest(req *rpcRequest) {
	if req.isNotification() {
		s.handleNotification(req)

		return
	}

	switch req.Method {
	case "initialize":
		s.handleInitialize(req)

	case "ping":
		s.sendResult(req.ID, map[string]any{})

	case "tools/list":
		s.sendResult(req.ID, map[string]any{mcpKeyTools: getMCPTools()})

	case "tools/call":
		s.startToolCall(req)

	default:
		s.sendError(req.ID, mcpCodeMethodNotFound, fmt.Sprintf("Method '%s' not found", req.Method))
	}
}

func (s *mcpServer) handleInitialize(req *rpcRequest) {
	s.pendingMu.Lock()
	s.canElicit = mcpClientCanElicit(req.Params)
	s.pendingMu.Unlock()

	s.sendResult(req.ID, map[string]any{
		"protocolVersion": mcpNegotiateVersion(req.Params),
		"capabilities": map[string]any{
			mcpKeyTools: map[string]any{},
		},
		"serverInfo": map[string]any{
			mcpKeyName:    mcpServerName,
			mcpKeyVersion: shared.Version,
		},
		"instructions": "Use nextdeploy_plan, and on Cloudflare nextdeploy_ship with dry_run=true, before " +
			"nextdeploy_ship. Ship to a named preview environment first. " +
			"Production ship and rollback, drain, undrain and ingress apply need the user's approval first: " +
			"pass confirm_production=true (confirm=true for ingress apply) only after they said yes. " +
			"The server also asks the user itself through elicitation; a client without elicitation gets " +
			"production refused unless the user started the server with --trust-client-approval. " +
			"Confirm every deploy with nextdeploy_status. " +
			"nextdeploy_report_issue is only for bugs in NextDeploy's own logic (a crash in nextdeploy, a " +
			"wrong generated config, a step that breaks on a valid nextdeploy.yml), never for missing " +
			"secrets or credentials, bad DNS, network or provider outages, or the app's own build errors. " +
			"Reproduce the failure or run nextdeploy_plan first, always show the user the draft, and pass " +
			"confirm=true only after they approve it. Filing always needs the server's own prompt: without " +
			"elicitation it returns needs_manual_filing and a prefilled_url for the user.",
	})
}

// mcpNegotiateVersion returns the client's protocol version if we support
// it, otherwise our newest. Params we can't decode name no version.
func mcpNegotiateVersion(rawParams json.RawMessage) string {
	var params struct {
		ProtocolVersion string `json:"protocolVersion"`
	}

	supported := mcpSupportedProtocolVersions()

	err := json.Unmarshal(rawParams, &params)
	if err != nil {
		return supported[0]
	}

	for _, version := range supported {
		if version == params.ProtocolVersion {
			return version
		}
	}

	return supported[0]
}

// startToolCall runs a tool call in the background so a long ship doesn't
// block pings or cancellation.
func (s *mcpServer) startToolCall(req *rpcRequest) {
	ctx, cancel := context.WithCancel(context.Background())
	key := string(req.ID)

	s.inflightMu.Lock()
	s.inflight[key] = cancel
	s.inflightMu.Unlock()

	s.wg.Go(func() {
		defer func() {
			s.inflightMu.Lock()
			delete(s.inflight, key)
			s.inflightMu.Unlock()
			cancel()
		}()

		s.handleToolCall(ctx, req)
	})
}

func (s *mcpServer) handleNotification(req *rpcRequest) {
	if req.Method != mcpCancelledMethod {
		return // notifications/initialized and anything unknown: no reply, ever.
	}

	var params struct {
		RequestID json.RawMessage `json:"requestId"`
	}

	err := json.Unmarshal(req.Params, &params)
	if err != nil {
		return
	}

	s.inflightMu.Lock()
	cancel := s.inflight[string(params.RequestID)]
	s.inflightMu.Unlock()

	if cancel != nil {
		cancel()
	}
}

// ─── Tool definitions ────────────────────────────────────────────────────────.

// Keys of a tool's JSON input schema.
const (
	mcpSchemaType        = "type"
	mcpSchemaDescription = "description"
)

func strProp(desc string) map[string]any {
	return map[string]any{mcpSchemaType: "string", mcpSchemaDescription: desc}
}

func boolProp(desc string) map[string]any {
	return map[string]any{mcpSchemaType: "boolean", mcpSchemaDescription: desc}
}

func intProp(desc string) map[string]any {
	return map[string]any{mcpSchemaType: "integer", mcpSchemaDescription: desc}
}

func objSchema(props map[string]any, required ...string) map[string]any {
	s := map[string]any{mcpSchemaType: "object", "properties": props}
	if len(required) > 0 {
		s["required"] = required
	}

	return s
}

// Tool names, as listed by tools/list and dispatched by tools/call.
const (
	mcpToolInspect       = "nextdeploy_inspect"
	mcpToolPlan          = "nextdeploy_plan"
	mcpToolShip          = "nextdeploy_ship"
	mcpToolStatus        = "nextdeploy_status"
	mcpToolLogs          = "nextdeploy_logs"
	mcpToolTraffic       = "nextdeploy_traffic"
	mcpToolSecurityCheck = "nextdeploy_security_check"
	mcpToolRollback      = "nextdeploy_rollback"
	mcpToolTrace         = "nextdeploy_trace"
	mcpToolTakeover      = "nextdeploy_takeover"
)

// Tool argument names shared by several tools, or by a schema and its handler.
const (
	mcpArgProjectDir        = "project_dir"
	mcpArgEnvironment       = "environment"
	mcpArgServer            = "server"
	mcpArgConfirmProduction = "confirm_production"
	mcpArgSince             = "since"
	mcpArgAll               = "all"
	mcpArgObjective         = "objective"
	mcpArgUnfinishedWork    = "unfinished_work"
	mcpArgAllServers        = "all_servers"
	mcpArgAllowPartial      = "allow_partial"
	mcpArgRelease           = "release"
)

const (
	envDesc    = "Named environment, e.g. 'staging' or 'pr-42'. Leave empty for production."
	serverDesc = "VPS only: the server to act on, by its name or host in nextdeploy.yml. " +
		"Required when nextdeploy.yml lists more than one server; leave empty when it lists one."
	allServersDesc = "VPS only: act on every server in nextdeploy.yml (--all). Can't be combined with server."
	confirmProdDsc = "Must be true to act on production (no environment, or 'production'). " +
		"Only set it after the user has explicitly approved a production change."
	projectDirDesc = "Path to the Next.js project (the folder with nextdeploy.yml). " +
		"Defaults to the server's working directory."
)

func getMCPTools() []mcpTool {
	return []mcpTool{
		mcpInspectTool(),
		mcpPlanTool(),
		mcpShipTool(),
		mcpStatusTool(),
		mcpLogsTool(),
		mcpTrafficTool(),
		mcpSecurityCheckTool(),
		mcpRollbackTool(),
		mcpTraceTool(),
		mcpTakeoverTool(),
		mcpIngressStatusTool(),
		mcpIngressApplyTool(),
		mcpDrainTool(),
		mcpUndrainTool(),
		mcpReportIssueTool(),
	}
}

func mcpInspectTool() mcpTool {
	return mcpTool{
		Name: mcpToolInspect,
		Description: "Returns the compiled Next.js metadata from the last `nextdeploy build`: " +
			"routes and how each one renders, Server Actions, middleware matchers, and detected integrations. " +
			"Returns status 'unbuilt' if the app hasn't been built yet.",
		InputSchema: objSchema(map[string]any{mcpArgProjectDir: strProp(projectDirDesc)}),
		Annotations: &mcpToolAnnotations{
			Title:           "Inspect Next.js build",
			ReadOnlyHint:    true,
			DestructiveHint: false,
			IdempotentHint:  true,
			OpenWorldHint:   false,
		},
	}
}

func mcpPlanTool() mcpTool {
	return mcpTool{
		Name: mcpToolPlan,
		Description: "Dry run: compares the Cloudflare resources declared in nextdeploy.yml " +
			"with what exists in the account and returns the diff. Changes nothing. Cloudflare targets only. " +
			"drift=true means an immutable resource differs and needs a human decision.",
		InputSchema: objSchema(map[string]any{
			mcpArgEnvironment: strProp(envDesc),
			"only":            strProp("Limit the plan to modules: 'dataplane', 'edge', or 'dataplane,edge'."),
			mcpArgProjectDir:  strProp(projectDirDesc),
		}),
		Annotations: &mcpToolAnnotations{
			Title:           "Plan infrastructure changes",
			ReadOnlyHint:    true,
			DestructiveHint: false,
			IdempotentHint:  true,
			OpenWorldHint:   true,
		},
	}
}

func mcpShipTool() mcpTool {
	return mcpTool{
		Name: mcpToolShip,
		Description: "Builds and deploys the app to the target in nextdeploy.yml (VPS, Cloudflare Workers, or AWS) " +
			"by running `nextdeploy ship --json`. Can take several minutes. " +
			"Returns {result: {status, stage, error, live_url, preview_url, verified, build, git_commit, ...}} " +
			"and, on failure, log_tail with the build or deploy output. " +
			"With all_servers=true it deploys one release to every VPS server (stage all, switch in batches, " +
			"roll the fleet back on a failed health gate) and result.fleet has one entry per server " +
			"{server, state, previous_release, drained, manually_drained, error}. " +
			"Unreachable servers refuse the deploy unless " +
			"allow_partial=true, which skips and reports them; only pass it when the user approved a partial deploy. " +
			"all_servers first checks the app can run on several servers: result.readiness lists " +
			"{level, code, message, fix}; an error (e.g. CACHE_NOT_SHARED) refuses with stage config. " +
			"Report it to the user; don't set deployment.shared_cache: none on your own. " +
			"On a VPS, result.actions_key says where the pinned Server Actions key came from " +
			"(env, server, generated, none), and result.waf_mode is the WAF mode (detect logs attacks " +
			"without blocking; don't change app.waf.mode without the user). " +
			"Deploy to a named environment first; production requires confirm_production=true. " +
			"dry_run=true (Cloudflare only) builds and bundles but uploads and changes nothing: " +
			"result.status is \"planned\" and result.plan diffs the ship against the live state " +
			"{secrets, bindings, crons, custom_domains, routes: {added, removed, unchanged, removed_action, " +
			"known, note}; d1_migrations; resources; assets {upload_count, unchanged, prune_releases}; " +
			"bundle {size_kb, live_size_kb, unchanged}}. Secrets are names only. Use it before a production " +
			"ship to show the user what will change; it needs no confirm_production.",
		InputSchema: objSchema(map[string]any{
			mcpArgEnvironment: strProp(envDesc),
			mcpArgServer:      strProp(serverDesc),
			mcpArgDryRun: boolProp("Cloudflare only: build and bundle, then report what the ship would change " +
				"against the live state in result.plan. Uploads and changes nothing."),
			mcpArgAllServers: boolProp(allServersDesc),
			mcpArgAllowPartial: boolProp("With all_servers: skip servers that are unreachable at the start " +
				"(reported in result.fleet) instead of refusing. Only with the user's approval."),
			mcpArgConfirmProduction: boolProp(confirmProdDsc),
			"verify":                boolProp("Fail the deploy if the post-deploy smoke check fails. Defaults to true."),
			"force":                 boolProp("Full rebuild even if the incremental build cache matches."),
			"canary":                intProp("Cloudflare only: percentage (1-99) of traffic to send to the new version."),
			mcpArgProjectDir:        strProp(projectDirDesc),
		}),
		Annotations: &mcpToolAnnotations{
			Title:           "Deploy",
			ReadOnlyHint:    false,
			DestructiveHint: true,
			IdempotentHint:  false,
			OpenWorldHint:   true,
		},
	}
}

func mcpStatusTool() mcpTool {
	return mcpTool{
		Name: mcpToolStatus,
		Description: "Runs `nextdeploy status --json`: queries the provider (or the VPS daemon) and probes the live URL. " +
			"healthy=false means the app is degraded, unreachable, or not deployed. " +
			"With all_servers=true the status has one row per server (servers[]: server, reachable, release, " +
			"service) plus releases and mixed_releases; healthy needs every server online on one release.",
		InputSchema: objSchema(map[string]any{
			mcpArgEnvironment: strProp(envDesc),
			mcpArgServer:      strProp(serverDesc),
			mcpArgAllServers:  boolProp(allServersDesc),
			mcpArgProjectDir:  strProp(projectDirDesc),
		}),
		Annotations: &mcpToolAnnotations{
			Title:           "Deployment status",
			ReadOnlyHint:    true,
			DestructiveHint: false,
			IdempotentHint:  false,
			OpenWorldHint:   true,
		},
	}
}

func mcpLogsTool() mcpTool {
	return mcpTool{
		Name: mcpToolLogs,
		Description: "Returns recent error logs as a grouped triage summary " +
			"by running `nextdeploy logs --errors --since <since> --json`. " +
			"The historical query works for Cloudflare Workers; " +
			"on other targets the stream is cut off after about 45 seconds.",
		InputSchema: objSchema(map[string]any{
			mcpArgSince:       strProp("How far back to look, as a Go duration: '15m', '1h', '24h'. Defaults to '15m'."),
			"route":           strProp("Only show logs for this route, e.g. '/api/checkout'."),
			mcpArgAll:         boolProp("Include non-error events too."),
			mcpArgEnvironment: strProp(envDesc),
			mcpArgServer:      strProp(serverDesc),
			mcpArgProjectDir:  strProp(projectDirDesc),
		}),
		Annotations: &mcpToolAnnotations{
			Title:           "Recent logs",
			ReadOnlyHint:    true,
			DestructiveHint: false,
			IdempotentHint:  false,
			OpenWorldHint:   true,
		},
	}
}

func mcpTrafficTool() mcpTool {
	return mcpTool{
		Name: mcpToolTraffic,
		Description: "VPS only. Who is hitting the app, from the Caddy access log, " +
			"by running `nextdeploy logs traffic --since <since> --json`: " +
			"requests per visitor class (human, verified-bot, declared-bot, fake-bot, scanner, automation), " +
			"per country, per serving layer (caddy-static, go-sidecar with HIT/STALE, " +
			"node with the sidecar's fallback reason), crawler verification, and the IPs of fake bots and scanners.",
		InputSchema: objSchema(map[string]any{
			mcpArgSince:       strProp("How far back to analyze: '1h', '24h', '7d'. Defaults to '24h'."),
			"top":             intProp("Rows per section (default 10)."),
			mcpArgEnvironment: strProp(envDesc),
			mcpArgServer:      strProp(serverDesc),
			mcpArgProjectDir:  strProp(projectDirDesc),
		}),
		Annotations: &mcpToolAnnotations{
			Title:           "VPS traffic & bots",
			ReadOnlyHint:    true,
			DestructiveHint: false,
			IdempotentHint:  false,
			OpenWorldHint:   true,
		},
	}
}

func mcpSecurityCheckTool() mcpTool {
	return mcpTool{
		Name: mcpToolSecurityCheck,
		Description: "VPS only. Looks for signs the server was hacked, by running `nextdeploy security check --json`: " +
			"crypto-miners, programs running from /tmp, extra UID-0 accounts, " +
			"an SSH login that succeeded after password guessing, app files changed after deploy, " +
			"and new SSH keys/users/sudo rules/cron jobs/services since the baseline; " +
			"plus open doors (password SSH, no firewall, updates off, 80/443 open to everyone behind Cloudflare) " +
			"and each app's WAF mode (waf: detect is medium, off or no rules is high). " +
			"Returns findings sorted by severity and a verdict. Read-only: it never accepts changes into the baseline.",
		InputSchema: objSchema(map[string]any{
			mcpArgEnvironment: strProp(envDesc),
			mcpArgServer:      strProp(serverDesc),
			mcpArgProjectDir:  strProp(projectDirDesc),
		}),
		Annotations: &mcpToolAnnotations{
			Title:           "VPS security check",
			ReadOnlyHint:    true,
			DestructiveHint: false,
			IdempotentHint:  false,
			OpenWorldHint:   true,
		},
	}
}

func mcpRollbackTool() mcpTool {
	return mcpTool{
		Name: mcpToolRollback,
		Description: "Switches traffic back to an earlier release by running `nextdeploy rollback`. No rebuild. " +
			"With all_servers=true every VPS server goes back to the same release, one at a time; " +
			"it refuses servers on different releases unless release names the target. " +
			"Production requires confirm_production=true.",
		InputSchema: objSchema(map[string]any{
			"steps": intProp("How many releases to go back (default 1, at most the retention limit of 5)."),
			"to": strProp("Git commit SHA (full or short) of the release to restore. " +
				"Can't be combined with steps."),
			mcpArgRelease: strProp("VPS only: exact release id to restore, e.g. 1765000000-abc1234 " +
				"(from nextdeploy_status with all_servers). Can't be combined with steps or to."),
			mcpArgEnvironment:       strProp(envDesc),
			mcpArgServer:            strProp(serverDesc),
			mcpArgAllServers:        boolProp(allServersDesc),
			mcpArgConfirmProduction: boolProp(confirmProdDsc),
			mcpArgProjectDir:        strProp(projectDirDesc),
		}),
		Annotations: &mcpToolAnnotations{
			Title:           "Roll back",
			ReadOnlyHint:    false,
			DestructiveHint: true,
			IdempotentHint:  false,
			OpenWorldHint:   true,
		},
	}
}

func mcpTraceTool() mcpTool {
	return mcpTool{
		Name: mcpToolTrace,
		Description: "Records an agent checkpoint (objective, unfinished work, and git-modified files) " +
			"in .nextdeploy/trace/ so a person or another agent can take over.",
		InputSchema: objSchema(map[string]any{
			mcpArgObjective:      strProp("What you're working on and what you've finished."),
			mcpArgUnfinishedWork: strProp("What's left, or what's blocking you."),
			"agent":              strProp("Agent name, e.g. 'claude-code', 'cursor', 'antigravity'."),
			"model":              strProp("Model identifier."),
			mcpArgProjectDir:     strProp(projectDirDesc),
		}, mcpArgObjective),
		Annotations: &mcpToolAnnotations{
			Title:           "Save checkpoint",
			ReadOnlyHint:    false,
			DestructiveHint: false,
			IdempotentHint:  false,
			OpenWorldHint:   false,
		},
	}
}

func mcpTakeoverTool() mcpTool {
	return mcpTool{
		Name: mcpToolTakeover,
		Description: "Returns the Developer Takeover Brief built from the latest checkpoint " +
			"and deploy events in .nextdeploy/trace/.",
		InputSchema: objSchema(map[string]any{mcpArgProjectDir: strProp(projectDirDesc)}),
		Annotations: &mcpToolAnnotations{
			Title:           "Takeover brief",
			ReadOnlyHint:    true,
			DestructiveHint: false,
			IdempotentHint:  true,
			OpenWorldHint:   false,
		},
	}
}

// ─── Tool execution ──────────────────────────────────────────────────────────.

var (
	mcpCommitPattern = regexp.MustCompile(`^[0-9a-fA-F]{4,40}$`)
	mcpOnlyPattern   = regexp.MustCompile(`^(dataplane|edge)(,(dataplane|edge))?$`)
	// mcpServerPattern matches the names and hosts servers[] can hold: names
	// like web-01, hostnames, IPv4 and IPv6 (bare or bracketed). It never
	// starts with '-', so a value cannot become a CLI flag.
	mcpServerPattern = regexp.MustCompile(`^[A-Za-z0-9:\[][A-Za-z0-9._:\[\]-]{0,252}$`)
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

// Exit codes of child commands that still carry a valid JSON answer.
const (
	mcpExitPlanDrift        = 2 // plan: an immutable resource drifted.
	mcpExitSecurityHigh     = 2 // security check: high findings.
	mcpExitSecurityCritical = 3 // security check: critical findings.
)

// Limits on numeric tool arguments.
const (
	mcpCanaryMin       = 1
	mcpCanaryMax       = 99
	mcpTrafficTopMin   = 1
	mcpTrafficTopMax   = 200
	mcpRollbackStepMin = 1
	mcpRollbackStepMax = 5
)

// Flags the MCP server passes to child commands.
const (
	mcpFlagEnvironment = "--environment"
	mcpFlagServer      = "--server"
	mcpFlagAll         = "--all"
	mcpFlagSince       = "--since"
)

var (
	errMCPNotWholeNumber     = errors.New("must be a whole number")
	errMCPNotInteger         = errors.New("must be an integer")
	errMCPInvalidEnv         = errors.New("invalid environment")
	errMCPInvalidServer      = errors.New("invalid server")
	errMCPNotDirectory       = errors.New("is not a directory")
	errMCPPlanOnly           = errors.New("only must be 'dataplane', 'edge', or 'dataplane,edge'")
	errMCPLogsSince          = errors.New("since must be a positive duration like '15m' or '1h'")
	errMCPLogsRoute          = errors.New("route must start with '/'")
	errMCPTrafficSince       = errors.New("since must be a positive duration like '1h', '24h' or '7d'")
	errMCPTrafficTop         = errors.New("top must be between 1 and 200")
	errMCPCanaryRange        = errors.New("canary must be between 1 and 99")
	errMCPRollbackStepsAndTo = errors.New("use either steps or to, not both")
	errMCPRollbackCommit     = errors.New("to must be a git commit SHA (4-40 hex characters)")
	errMCPRollbackSteps      = errors.New("steps must be between 1 and 5")
	errMCPAllWithServer      = errors.New("use either server or all_servers, not both")
	errMCPAllowPartial       = errors.New("allow_partial only applies with all_servers=true")
	errMCPRollbackRelease    = errors.New("use release on its own, not with steps or to")
)

type toolArgs map[string]any

func (a toolArgs) str(k string) string {
	v, ok := a[k].(string)
	if !ok {
		return ""
	}

	return strings.TrimSpace(v)
}

func (a toolArgs) boolean(k string, def bool) bool {
	if v, ok := a[k].(bool); ok {
		return v
	}

	return def
}

// integer accepts JSON numbers (float64) and numeric strings.
func (a toolArgs) integer(key string) (n int, present bool, err error) {
	switch value := a[key].(type) {
	case nil:
		return 0, false, nil
	case float64:
		if value != float64(int(value)) {
			return 0, true, fmt.Errorf("%s %w", key, errMCPNotWholeNumber)
		}

		return int(value), true, nil
	case string:
		n, err = strconv.Atoi(strings.TrimSpace(value))
		if err != nil {
			return 0, true, fmt.Errorf("%s %w", key, errMCPNotInteger)
		}

		return n, true, nil
	default:
		return 0, true, fmt.Errorf("%s %w", key, errMCPNotInteger)
	}
}

// environmentArg validates the environment name before it reaches argv, so a
// value like "--force" can't be smuggled in as a flag.
func environmentArg(a toolArgs) (string, error) {
	env := a.str(mcpArgEnvironment)
	if env == "" {
		return "", nil
	}

	if !environmentPattern.MatchString(env) {
		return "", fmt.Errorf("%w %q: use lowercase letters, digits and hyphens, e.g. pr-42 or staging",
			errMCPInvalidEnv, env)
	}

	return env, nil
}

func isProduction(env string) bool {
	return env == "" || env == envProduction
}

// mcpAppendEnv adds --environment env to argv when env is set.
func mcpAppendEnv(argv []string, env string) []string {
	if env == "" {
		return argv
	}

	return append(argv, mcpFlagEnvironment, env)
}

// mcpScope is where a tool acts: a named environment and, on a VPS whose
// nextdeploy.yml lists several servers, which server.
type mcpScope struct {
	env    string
	server string
	// all is all_servers (ship, status and rollback only): --all.
	all bool
}

// mcpFleetScopeArgs is mcpScopeArgs plus all_servers, for the tools whose
// command has --all. all_servers and server can't be combined.
func mcpFleetScopeArgs(args toolArgs) (mcpScope, error) {
	scope, err := mcpScopeArgs(args)
	if err != nil {
		return scope, err
	}

	scope.all = args.boolean(mcpArgAllServers, false)
	if scope.all && scope.server != "" {
		return scope, errMCPAllWithServer
	}

	return scope, nil
}

// mcpScopeArgs validates the environment and server arguments.
func mcpScopeArgs(args toolArgs) (mcpScope, error) {
	env, err := environmentArg(args)
	if err != nil {
		return mcpScope{env: "", server: "", all: false}, err
	}

	srv, err := serverArg(args)
	if err != nil {
		return mcpScope{env: "", server: "", all: false}, err
	}

	return mcpScope{env: env, server: srv, all: false}, nil
}

// appendTo adds --environment and --server to argv for the values that are set.
func (s mcpScope) appendTo(argv []string) []string {
	argv = mcpAppendEnv(argv, s.env)
	if s.all {
		argv = append(argv, mcpFlagAll)
	}

	if s.server == "" {
		return argv
	}

	return append(argv, mcpFlagServer, s.server)
}

// serverArg validates the server name before it reaches argv. Names, IPv4/IPv6
// addresses and hostnames pass; anything starting with '-' (a smuggled flag
// such as "--all") or holding spaces or shell characters does not.
func serverArg(a toolArgs) (string, error) {
	srv := a.str(mcpArgServer)
	if srv == "" {
		return "", nil
	}

	if !mcpServerPattern.MatchString(srv) {
		return "", fmt.Errorf("%w %q: use the server's name or host from nextdeploy.yml", errMCPInvalidServer, srv)
	}

	return srv, nil
}

// projectDir resolves project_dir, defaulting to the working directory.
func projectDir(a toolArgs) (string, error) {
	dir := a.str(mcpArgProjectDir)
	if dir == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return "", fmt.Errorf("resolve working directory: %w", err)
		}

		return cwd, nil
	}

	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("resolve project_dir %q: %w", dir, err)
	}

	info, err := os.Stat(abs)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("project_dir %q %w", dir, errMCPNotDirectory)
	}

	return abs, nil
}

func (s *mcpServer) handleToolCall(ctx context.Context, req *rpcRequest) {
	var params struct {
		Name      string   `json:"name"`
		Arguments toolArgs `json:"arguments"`
	}

	err := json.Unmarshal(req.Params, &params)
	if err != nil {
		s.sendError(req.ID, mcpCodeInvalidParams, "Invalid params: "+err.Error())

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

// toolError is the payload of a tool call that failed validation or setup.
func toolError(msg string) (payload any, isErr bool) {
	return map[string]any{"error": msg}, true
}

// mcpToolHandler runs one tool in the resolved project dir and returns its
// payload and whether it is a tool error.
type mcpToolHandler func(ctx context.Context, dir string, args toolArgs) (payload any, isErr bool)

// toolHandlers maps every tool in getMCPTools to the function that runs it.
func (s *mcpServer) toolHandlers() map[string]mcpToolHandler {
	return map[string]mcpToolHandler{
		mcpToolInspect:       mcpRunInspect,
		mcpToolPlan:          s.runPlanTool,
		mcpToolStatus:        s.runStatusTool,
		mcpToolLogs:          s.runLogsTool,
		mcpToolTraffic:       s.runTrafficTool,
		mcpToolSecurityCheck: s.runSecurityCheckTool,
		mcpToolShip:          s.runShipTool,
		mcpToolRollback:      s.runRollbackTool,
		mcpToolTrace:         mcpRunTrace,
		mcpToolTakeover:      mcpRunTakeover,
		mcpToolIngressStatus: s.runIngressStatusTool,
		mcpToolIngressApply:  s.runIngressApplyTool,
		mcpToolDrain:         s.runDrainTool,
		mcpToolUndrain:       s.runUndrainTool,
		mcpToolReportIssue:   s.runReportIssueTool,
	}
}

// callTool is the dispatcher for every MCP tool: each handler validates its
// own args and maps to one CLI invocation.
func (s *mcpServer) callTool(
	ctx context.Context, name string, args toolArgs,
) (result any, isErr bool, rpcErr *rpcError) {
	handler, known := s.toolHandlers()[name]
	if !known {
		return nil, false, &rpcError{Code: mcpCodeInvalidParams, Message: fmt.Sprintf("Unknown tool '%s'", name), Data: nil}
	}

	dir, err := projectDir(args)
	if err != nil {
		result, isErr = toolError(err.Error())

		return result, isErr, nil
	}

	result, isErr = handler(ctx, dir, args)

	return result, isErr, nil
}

func mcpRunInspect(_ context.Context, dir string, _ toolArgs) (payload any, isErr bool) {
	meta, err := loadMetadataIn(dir)
	if err != nil {
		return map[string]any{
			mcpKeyStatus:  "unbuilt",
			mcpKeyMessage: "No compiled metadata found. Run `nextdeploy build` (or ship) first.",
			"dir":         dir,
		}, false
	}

	return meta, false
}

func (s *mcpServer) runPlanTool(ctx context.Context, dir string, args toolArgs) (payload any, isErr bool) {
	env, err := environmentArg(args)
	if err != nil {
		return toolError(err.Error())
	}

	argv := mcpAppendEnv([]string{cmdPlan, flagJSON}, env)

	if only := args.str("only"); only != "" {
		if !mcpOnlyPattern.MatchString(only) {
			return toolError(errMCPPlanOnly.Error())
		}

		argv = append(argv, "--only", only)
	}

	res := s.runCLI(ctx, dir, mcpQueryTimeout, argv...)
	// Exit codes: 0 clean, 2 immutable drift (still a valid plan), anything else a failure.
	if res.ExitCode == 0 || res.ExitCode == mcpExitPlanDrift {
		if plan, ok := extractJSON(res.Stdout); ok {
			return map[string]any{"drift": res.ExitCode == mcpExitPlanDrift, mcpKeyPlan: plan}, false
		}
	}

	return res.toPayload(), true
}

func (s *mcpServer) runStatusTool(ctx context.Context, dir string, args toolArgs) (payload any, isErr bool) {
	scope, err := mcpFleetScopeArgs(args)
	if err != nil {
		return toolError(err.Error())
	}

	res := s.runCLI(ctx, dir, mcpQueryTimeout, scope.appendTo([]string{cmdStatus, flagJSON})...)
	if status, ok := extractJSON(res.Stdout); ok {
		// status exits 1 when the probe fails or nothing is deployed but
		// still prints JSON. That's an answer, not a tool failure.
		return map[string]any{mcpKeyHealthy: res.ExitCode == 0, mcpKeyStatus: status}, false
	}

	return res.toPayload(), true
}

func (s *mcpServer) runLogsTool(ctx context.Context, dir string, args toolArgs) (payload any, isErr bool) {
	scope, err := mcpScopeArgs(args)
	if err != nil {
		return toolError(err.Error())
	}

	argv, err := mcpLogsArgv(args, scope)
	if err != nil {
		return toolError(err.Error())
	}

	res := s.runCLI(ctx, dir, mcpLogsTimeout, argv...)
	if res.ExitCode == 0 {
		if logs, ok := extractJSON(res.Stdout); ok {
			return logs, false
		}
	}
	// A timed-out stream still carries useful lines.
	return res.toPayload(), res.ExitCode != 0 && !res.TimedOut
}

// mcpLogsArgv validates the logs tool's arguments and builds its argv.
func mcpLogsArgv(args toolArgs, scope mcpScope) ([]string, error) {
	since := args.str(mcpArgSince)
	if since == "" {
		since = "15m"
	}

	dur, err := time.ParseDuration(since)
	if err != nil || dur <= 0 {
		return nil, errMCPLogsSince
	}

	argv := []string{cmdLogs, "--errors", mcpFlagSince, since, flagJSON}

	if route := args.str("route"); route != "" {
		if !strings.HasPrefix(route, "/") {
			return nil, errMCPLogsRoute
		}

		argv = append(argv, "--route", route)
	}

	if args.boolean(mcpArgAll, false) {
		argv = append(argv, "--all")
	}

	return scope.appendTo(argv), nil
}

func (s *mcpServer) runTrafficTool(ctx context.Context, dir string, args toolArgs) (payload any, isErr bool) {
	scope, err := mcpScopeArgs(args)
	if err != nil {
		return toolError(err.Error())
	}

	argv, err := mcpTrafficArgv(args, scope)
	if err != nil {
		return toolError(err.Error())
	}

	res := s.runCLI(ctx, dir, mcpTrafficTimeout, argv...)
	if res.ExitCode == 0 {
		if rep, ok := extractJSON(res.Stdout); ok {
			return rep, false
		}
	}

	return res.toPayload(), true
}

// mcpTrafficArgv validates the traffic tool's arguments and builds its argv.
func mcpTrafficArgv(args toolArgs, scope mcpScope) ([]string, error) {
	since := args.str(mcpArgSince)
	if since == "" {
		since = "24h"
	}

	_, err := parseSince(since)
	if err != nil {
		return nil, errMCPTrafficSince
	}

	argv := []string{cmdLogs, cmdTraffic, mcpFlagSince, since, flagJSON}

	top, hasTop, err := args.integer("top")
	if err != nil {
		return nil, err
	}

	if hasTop {
		if top < mcpTrafficTopMin || top > mcpTrafficTopMax {
			return nil, errMCPTrafficTop
		}

		argv = append(argv, "--top", strconv.Itoa(top))
	}

	return scope.appendTo(argv), nil
}

func (s *mcpServer) runSecurityCheckTool(ctx context.Context, dir string, args toolArgs) (payload any, isErr bool) {
	scope, err := mcpScopeArgs(args)
	if err != nil {
		return toolError(err.Error())
	}

	res := s.runCLI(ctx, dir, mcpQueryTimeout, scope.appendTo([]string{cmdSecurity, cmdCheck, flagJSON})...)
	// Exit 2/3 mean high/critical findings: that's the answer, not a
	// tool failure.
	if res.ExitCode == 0 || res.ExitCode == mcpExitSecurityHigh || res.ExitCode == mcpExitSecurityCritical {
		if rep, ok := extractJSON(res.Stdout); ok {
			return rep, false
		}
	}

	return res.toPayload(), true
}

func (s *mcpServer) runShipTool(ctx context.Context, dir string, args toolArgs) (payload any, isErr bool) {
	scope, err := mcpFleetScopeArgs(args)
	if err != nil {
		return toolError(err.Error())
	}

	if refusal := s.shipRefusal(ctx, dir, scope, args); refusal != "" {
		return toolError(refusal)
	}

	argv, err := mcpShipArgv(args, scope)
	if err != nil {
		return toolError(err.Error())
	}

	res := s.runCLI(ctx, dir, mcpShipTimeout, argv...)

	report, ok := extractJSON(res.Stdout)
	if !ok {
		return res.toPayload(), true
	}

	out := map[string]any{"result": report}
	if res.ExitCode != 0 {
		// The report names the failed stage; the log tail has the details
		// (for a build failure, the Next.js compiler output).
		out["log_tail"] = tail(stripANSI(res.Stderr), mcpOutputTailBytes)
	}

	return out, res.ExitCode != 0
}

// shipRefusal returns why a ship is refused, or "" to go ahead: a
// production ship needs confirm_production and the user's yes. A dry run
// changes nothing, so it needs no approval.
func (s *mcpServer) shipRefusal(ctx context.Context, dir string, scope mcpScope, args toolArgs) string {
	if args.boolean(mcpArgDryRun, false) || !isProduction(scope.env) {
		return ""
	}

	if !args.boolean(mcpArgConfirmProduction, false) {
		return "Refusing to deploy to production without confirm_production=true. " +
			"Deploy to a preview environment (e.g. environment='pr-42') or ask the user to approve production."
	}

	err := s.confirmWithUser(ctx,
		"An agent wants to ship this app to PRODUCTION ("+mcpScopeWhere(dir, scope)+"). Allow it?")
	if err != nil {
		return err.Error()
	}

	return ""
}

// mcpShipArgv validates the ship tool's flags and builds its argv.
func mcpShipArgv(args toolArgs, scope mcpScope) ([]string, error) {
	argv := []string{cmdShip, flagJSON}

	// A dry run deploys nothing, so there is nothing to verify.
	if args.boolean(mcpArgDryRun, false) {
		argv = append(argv, "--dry-run")
	} else if args.boolean("verify", true) {
		argv = append(argv, "--verify")
	}

	if args.boolean("force", false) {
		argv = append(argv, "--force")
	}

	if args.boolean(mcpArgAllowPartial, false) {
		if !scope.all {
			return nil, errMCPAllowPartial
		}

		argv = append(argv, "--allow-partial")
	}

	canary, set, err := args.integer("canary")
	if err != nil {
		return nil, err
	}

	if set {
		if canary < mcpCanaryMin || canary > mcpCanaryMax {
			return nil, errMCPCanaryRange
		}

		argv = append(argv, "--canary", strconv.Itoa(canary))
	}

	return scope.appendTo(argv), nil
}

func (s *mcpServer) runRollbackTool(ctx context.Context, dir string, args toolArgs) (payload any, isErr bool) {
	scope, err := mcpFleetScopeArgs(args)
	if err != nil {
		return toolError(err.Error())
	}

	if isProduction(scope.env) && !args.boolean(mcpArgConfirmProduction, false) {
		return toolError("Refusing to roll back production without confirm_production=true. " +
			"Ask the user to approve it first.")
	}

	if isProduction(scope.env) {
		err = s.confirmWithUser(ctx,
			"An agent wants to roll back PRODUCTION ("+mcpScopeWhere(dir, scope)+"). Allow it?")
		if err != nil {
			return toolError(err.Error())
		}
	}

	argv, err := mcpRollbackArgv(args, scope)
	if err != nil {
		return toolError(err.Error())
	}

	res := s.runCLI(ctx, dir, mcpRollbackTimeout, argv...)

	return res.toPayload(), res.ExitCode != 0
}

// mcpRollbackArgv validates steps/to/release and builds the rollback argv.
func mcpRollbackArgv(args toolArgs, scope mcpScope) ([]string, error) {
	if args.str(mcpArgRelease) != "" {
		return mcpRollbackReleaseArgv(args, scope)
	}

	argv, err := mcpRollbackSelector(args)
	if err != nil {
		return nil, err
	}

	return scope.appendTo(argv), nil
}

// mcpRollbackSelector is `rollback` plus --to or --steps from the arguments.
func mcpRollbackSelector(args toolArgs) ([]string, error) {
	argv := []string{cmdRollback}

	steps, stepsSet, err := args.integer("steps")
	if err != nil {
		return nil, err
	}

	commit := args.str("to")
	switch {
	case commit != "" && stepsSet:
		return nil, errMCPRollbackStepsAndTo
	case commit != "":
		if !mcpCommitPattern.MatchString(commit) {
			return nil, errMCPRollbackCommit
		}

		argv = append(argv, "--to", commit)
	case stepsSet:
		if steps < mcpRollbackStepMin || steps > mcpRollbackStepMax {
			return nil, errMCPRollbackSteps
		}

		argv = append(argv, "--steps", strconv.Itoa(steps))
	default:
		// Neither: the CLI rolls back one release.
	}

	return argv, nil
}

// mcpRollbackReleaseArgv is the rollback argv for an exact release id. The
// id is validated here too, so nothing that isn't a release id reaches argv.
func mcpRollbackReleaseArgv(args toolArgs, scope mcpScope) ([]string, error) {
	if args.str("to") != "" || args["steps"] != nil {
		return nil, errMCPRollbackRelease
	}

	release := args.str(mcpArgRelease)

	err := fleet.ValidateReleaseID(release)
	if err != nil {
		return nil, fmt.Errorf("release: %w", err)
	}

	return scope.appendTo([]string{cmdRollback, "--release", release}), nil
}

func mcpRunTrace(ctx context.Context, dir string, args toolArgs) (payload any, isErr bool) {
	objective := args.str(mcpArgObjective)
	if objective == "" {
		objective = args.str("message") // accepted for older clients.
	}

	if objective == "" {
		return toolError("objective is required")
	}

	agent := args.str("agent")
	if agent == "" {
		agent = "ai-coding-agent"
	}

	modified, err := agenttrace.GetGitModifiedFiles(ctx, dir)
	if err != nil {
		// Not a git repo (or no git): save the checkpoint without a file list.
		modified = nil
	}

	checkpoint := agenttrace.HandoffCheckpoint{
		SessionID:      fmt.Sprintf("session-%d", time.Now().Unix()),
		Agent:          agent,
		Model:          args.str("model"),
		Objective:      objective,
		Timestamp:      time.Now().UTC(),
		ModifiedFiles:  modified,
		LastCommand:    "",
		LastExitCode:   0,
		UnfinishedWork: args.str(mcpArgUnfinishedWork),
	}

	err = agenttrace.SaveCheckpoint(ctx, dir, &checkpoint)
	if err != nil {
		return toolError(err.Error())
	}

	return map[string]any{
		mcpKeyStatus:         "saved",
		mcpArgObjective:      checkpoint.Objective,
		mcpArgUnfinishedWork: checkpoint.UnfinishedWork,
		"modified_files":     checkpoint.ModifiedFiles,
		"trace_dir":          agenttrace.GetTraceDir(dir),
	}, false
}

func mcpRunTakeover(ctx context.Context, dir string, _ toolArgs) (payload any, isErr bool) {
	brief, err := agenttrace.GenerateTakeoverBrief(ctx, dir)
	if err != nil {
		return map[string]any{
			mcpKeyBrief: "No agent trace found in .nextdeploy/trace/. Save one with nextdeploy_trace.",
		}, false
	}

	return map[string]any{mcpKeyBrief: brief}, false
}

// loadMetadataIn reads the compiled metadata relative to dir without
// changing the process working directory (other tool calls run concurrently).
func loadMetadataIn(dir string) (nextcore.NextCorePayload, error) {
	var payload nextcore.NextCorePayload

	path := nextcore.MetadataFileName
	if !filepath.IsAbs(path) {
		path = filepath.Join(dir, path)
	}

	// dir is the project the MCP client asked about; the server already runs
	// the CLI there with the user's own permissions.
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return payload, fmt.Errorf("read %s: %w", path, err)
	}

	err = json.Unmarshal(data, &payload)
	if err != nil {
		return payload, fmt.Errorf("parse %s: %w", path, err)
	}

	return payload, nil
}

func (s *mcpServer) sendToolResult(requestID json.RawMessage, payload any, isError bool) {
	data, err := json.MarshalIndent(payload, "", "  ")

	text := string(data)
	if err != nil {
		text = fmt.Sprintf("failed to encode result: %v", err)
		isError = true
	}

	s.sendResult(requestID, mcpToolResult{
		Content: []mcpContent{{Type: "text", Text: text}},
		IsError: isError,
	})
}

// ─── Running the CLI ─────────────────────────────────────────────────────────.

type cliResult struct {
	Command  string
	ExitCode int
	Stdout   string
	Stderr   string
	TimedOut bool
	Canceled bool
	Err      error
}

func (r *cliResult) toPayload() map[string]any {
	out := map[string]any{
		mcpKeyCommand: r.Command,
		"exit_code":   r.ExitCode,
		"output":      tail(stripANSI(r.Stdout), mcpOutputTailBytes),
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

// mcpCancelledMethod is the MCP cancel notification. The spec spells it with
// two l's; a client sending this exact string is what stops a running tool.
const mcpCancelledMethod = "notifications/cancelled" //nolint:misspell // MCP protocol method name, not prose

// mcpChildWaitDelay is how long a canceled child gets to exit after its
// output pipes are closed.
const mcpChildWaitDelay = 5 * time.Second

func runNextdeployCLI(ctx context.Context, dir string, timeout time.Duration, args ...string) cliResult {
	res := cliResult{
		Command:  "nextdeploy " + strings.Join(args, " "),
		ExitCode: 0,
		Stdout:   "",
		Stderr:   "",
		TimedOut: false,
		Canceled: false,
		Err:      nil,
	}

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
	cmd.WaitDelay = mcpChildWaitDelay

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
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			res.ExitCode = exitErr.ExitCode()
		} else {
			res.ExitCode, res.Err = -1, err
		}
	default:
		// Exited 0.
	}

	return res
}

var ansiPattern = regexp.MustCompile(`\x1b\[[0-9;?]*[\x20-\x2f]*[\x40-\x7e]`)

func stripANSI(s string) string { return ansiPattern.ReplaceAllString(s, "") }

func tail(text string, maxBytes int) string {
	text = strings.TrimSpace(text)
	if len(text) <= maxBytes {
		return text
	}

	return "…(earlier output truncated)…\n" + text[len(text)-maxBytes:]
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

			err := dec.Decode(&raw)
			if err == nil {
				return raw, true
			}
		}

		offset += len(line)
	}

	return nil, false
}

// ─── mcp init ────────────────────────────────────────────────────────────────.

// File modes for the MCP config files `mcp init` writes.
const (
	mcpConfigDirPerm  = 0o750
	mcpConfigFilePerm = 0o600
)

func mcpServerEntry(execPath string) map[string]any {
	return map[string]any{mcpKeyCommand: execPath, "args": []string{cmdMCP}}
}

// mergeMCPConfig adds or replaces the "nextdeploy" server in an mcpServers
// JSON file, keeping any other servers already configured there.
func mergeMCPConfig(path string, entry map[string]any) error {
	// path is one of the fixed config locations scaffoldMCPConfig builds
	// under the working directory.
	path = filepath.Clean(path)
	doc := map[string]any{}

	data, readErr := os.ReadFile(path)
	if readErr == nil && len(bytes.TrimSpace(data)) > 0 {
		err := json.Unmarshal(data, &doc)
		if err != nil {
			return fmt.Errorf("%s is not valid JSON; not touching it: %w", path, err)
		}
	}

	servers, ok := doc["mcpServers"].(map[string]any)
	if !ok || servers == nil {
		servers = map[string]any{}
	}

	servers[mcpServerName] = entry
	doc["mcpServers"] = servers

	err := os.MkdirAll(filepath.Dir(path), mcpConfigDirPerm)
	if err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(path), err)
	}

	data, err = json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return fmt.Errorf("encode %s: %w", path, err)
	}

	err = os.WriteFile(path, append(data, '\n'), mcpConfigFilePerm)
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}

	return nil
}

// mcpWantsClient reports whether the --client value selects name.
func mcpWantsClient(client, name string) bool {
	return client == mcpClientAll || client == name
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
		mergeErr := mergeMCPConfig(path, mcpServerEntry(projectCmd))
		if mergeErr != nil {
			fmt.Printf("✗ %s: %v\n", label, mergeErr)

			return
		}

		fmt.Printf("✓ %s MCP config: %s\n", label, path)
	}

	if mcpWantsClient(client, mcpClientClaudeCode) {
		known = true

		write("Claude Code", filepath.Join(cwd, ".mcp.json"))
	}

	if mcpWantsClient(client, mcpClientCursor) {
		known = true

		write("Cursor", filepath.Join(cwd, ".cursor", "mcp.json"))
	}

	if mcpWantsClient(client, mcpClientAntigravity) {
		known = true

		write("Antigravity", filepath.Join(cwd, ".antigravity", "mcp_servers.json"))
	}

	if mcpWantsClient(client, mcpClientClaude) {
		known = true

		mcpPrintClaudeDesktopConfig(projectCmd)
	}

	if !known {
		fmt.Printf("✗ Unknown client %q. Use claude-code, cursor, claude, antigravity, or all.\n", client)
	}
}

// mcpPrintClaudeDesktopConfig prints the entry to paste into Claude Desktop's
// config. fallbackCmd is used when this binary's path can't be found.
func mcpPrintClaudeDesktopConfig(fallbackCmd string) {
	// Claude Desktop doesn't inherit your shell PATH, so use the absolute path.
	execPath, err := os.Executable()
	if err != nil {
		execPath = fallbackCmd
	}

	home, err := os.UserHomeDir()
	if err != nil {
		home = "" // the printed path is then relative, as before.
	}

	claudeFile := filepath.Join(home, "Library", "Application Support", "Claude", "claude_desktop_config.json")

	entry, err := json.MarshalIndent(map[string]any{mcpServerName: mcpServerEntry(execPath)}, "  ", "  ")
	if err != nil {
		fmt.Printf("✗ Claude Desktop: %v\n", err)

		return
	}

	fmt.Printf("ℹ Claude Desktop: add this under \"mcpServers\" in %s, then restart Claude Desktop:\n  %s\n",
		claudeFile, entry)
}
