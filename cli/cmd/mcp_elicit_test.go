package cmd

import (
	"encoding/json"
	"io"
	"strings"
	"testing"
)

// TestMCPProductionToolsAreMarkedDestructive: clients ask the human before a
// tool marked destructive, so every tool that changes production carries the
// hint, whatever arguments the agent passes.
func TestMCPProductionToolsAreMarkedDestructive(t *testing.T) {
	tools := map[string]mcpTool{}
	for _, tool := range getMCPTools() {
		tools[tool.Name] = tool
	}

	for _, name := range []string{mcpToolShip, mcpToolRollback, mcpToolDrain, mcpToolUndrain, mcpToolIngressApply} {
		ann := tools[name].Annotations
		if ann == nil || !ann.DestructiveHint || ann.ReadOnlyHint {
			t.Errorf("%s annotations = %+v, want destructiveHint true, readOnlyHint false", name, ann)
		}
	}
}

// mcpElicitSession drives a server over a pipe, as a client that may support
// elicitation.
type mcpElicitSession struct {
	t    *testing.T
	in   *io.PipeWriter
	out  *safeBuffer
	cli  *fakeCLI
	done chan struct{}
}

// Client capabilities for newMCPElicitSession.
const (
	mcpTestCapsElicit = `{"elicitation":{}}`
	mcpTestCapsNone   = `{}`
)

// newMCPElicitSession starts a server and initializes it as a client with
// the given capabilities JSON.
func newMCPElicitSession(t *testing.T, capabilities string) *mcpElicitSession {
	t.Helper()

	return newMCPElicitSessionWith(t, capabilities, false)
}

// newMCPElicitSessionWith is newMCPElicitSession for a server started with or
// without --trust-client-approval.
func newMCPElicitSessionWith(t *testing.T, capabilities string, trustClientApproval bool) *mcpElicitSession {
	t.Helper()

	return newMCPElicitSessionConfigured(t, capabilities, trustClientApproval, func(*mcpServer) {})
}

// newMCPElicitSessionConfigured is newMCPElicitSessionWith with configure
// run on the server before it starts serving.
func newMCPElicitSessionConfigured(
	t *testing.T, capabilities string, trustClientApproval bool, configure func(*mcpServer),
) *mcpElicitSession {
	t.Helper()

	inR, inW := io.Pipe()
	session := &mcpElicitSession{
		t: t, in: inW, out: new(safeBuffer), cli: newMCPFakeCLI(0, `{"server":"web-01","in_rotation":false}`, ""),
		done: make(chan struct{}),
	}

	server := newMCPServer(session.out)
	server.runCLI = session.cli.run
	server.trustClientApproval = trustClientApproval
	configure(server)

	go func() { server.serve(inR); close(session.done) }()

	session.write(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18",` +
		`"capabilities":` + capabilities + `}}`)
	waitFor(t, func() bool { return strings.Contains(session.out.String(), `"id":1`) })

	return session
}

func (s *mcpElicitSession) write(msg string) {
	_, err := s.in.Write([]byte(msg + "\n"))
	if err != nil {
		s.t.Errorf("write to server: %v", err)
	}
}

// drain asks to drain web-01 with confirm_production=true.
func (s *mcpElicitSession) drain() {
	s.write(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"` + mcpToolDrain +
		`","arguments":{"server":"web-01","confirm_production":true}}}`)
}

// mcpTestElicitParams is the part of elicitation/create params tests read.
type mcpTestElicitParams struct {
	Message string `json:"message"`
}

// mcpTestOutbound is a request the server sent the client.
type mcpTestOutbound struct {
	ID     json.RawMessage     `json:"id"`
	Method string              `json:"method"`
	Params mcpTestElicitParams `json:"params"`
}

// elicitation waits for the server's elicitation/create request and returns
// its id and message.
func (s *mcpElicitSession) elicitation() (requestID json.RawMessage, message string) {
	s.t.Helper()

	waitFor(s.t, func() bool { return strings.Contains(s.out.String(), mcpElicitMethod) })

	for line := range strings.SplitSeq(s.out.String(), "\n") {
		var req mcpTestOutbound
		if json.Unmarshal([]byte(line), &req) == nil && req.Method == mcpElicitMethod {
			return req.ID, req.Params.Message
		}
	}

	s.t.Fatal("no elicitation request")

	return nil, ""
}

// result waits for the reply to the tool call and returns whether it is a
// tool error.
func (s *mcpElicitSession) result() (text string, isErr bool) {
	s.t.Helper()

	waitFor(s.t, func() bool { return strings.Contains(s.out.String(), `"id":2`) })

	for _, reply := range parseReplies(s.t, s.out.String()) {
		if string(reply.ID) != "2" {
			continue
		}

		var res mcpToolResult

		err := json.Unmarshal(reply.Result, &res)
		if err != nil || len(res.Content) == 0 {
			s.t.Fatalf("bad tool result %s: %v", reply.Result, err)
		}

		return res.Content[0].Text, res.IsError
	}

	s.t.Fatal("no tool result")

	return "", false
}

func (s *mcpElicitSession) close() {
	err := s.in.Close()
	if err != nil {
		s.t.Errorf("close server input: %v", err)
	}

	<-s.done
}

func TestMCPElicitationConfirmsProductionChange(t *testing.T) {
	for _, testCase := range []struct {
		name, reply string
		wantRun     bool
	}{
		{name: "accept", reply: `{"action":"accept","content":{"confirm":true}}`, wantRun: true},
		{name: "accept unticked", reply: `{"action":"accept","content":{"confirm":false}}`, wantRun: false},
		{name: "decline", reply: `{"action":"decline"}`, wantRun: false},
		{name: "cancel", reply: `{"action":"cancel"}`, wantRun: false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			session := newMCPElicitSession(t, mcpTestCapsElicit)
			session.drain()

			requestID, message := session.elicitation()
			if !strings.Contains(message, "web-01") {
				t.Errorf("elicitation message %q does not name the server", message)
			}

			if session.cli.lastArgs() != nil {
				t.Fatal("the drain ran before the user answered")
			}

			session.write(`{"jsonrpc":"2.0","id":` + string(requestID) + `,"result":` + testCase.reply + `}`)

			text, isErr := session.result()
			ran := session.cli.lastArgs() != nil

			if ran != testCase.wantRun || isErr == testCase.wantRun {
				t.Errorf("ran = %v, isErr = %v, want ran %v: %s", ran, isErr, testCase.wantRun, text)
			}

			if !testCase.wantRun && !strings.Contains(text, "declined") {
				t.Errorf("refusal should say the user declined: %s", text)
			}

			session.close()
		})
	}
}

// TestMCPElicitationErrorReplyRefuses: a client that answers the elicitation
// with an error has not approved anything.
func TestMCPElicitationErrorReplyRefuses(t *testing.T) {
	session := newMCPElicitSession(t, mcpTestCapsElicit)
	session.drain()

	requestID, _ := session.elicitation()
	session.write(`{"jsonrpc":"2.0","id":` + string(requestID) + `,"error":{"code":-32601,"message":"nope"}}`)

	text, isErr := session.result()
	if !isErr || session.cli.lastArgs() != nil {
		t.Errorf("isErr = %v, calls = %q: %s", isErr, session.cli.lastArgs(), text)
	}

	session.close()
}

// TestMCPElicitationEndsWhenInputCloses: a client that goes away mid-question
// must not leave the tool call waiting forever.
func TestMCPElicitationEndsWhenInputCloses(t *testing.T) {
	session := newMCPElicitSession(t, mcpTestCapsElicit)
	session.drain()
	session.elicitation()
	session.close()

	text, isErr := session.result()
	if !isErr || session.cli.lastArgs() != nil {
		t.Errorf("isErr = %v, calls = %q: %s", isErr, session.cli.lastArgs(), text)
	}
}

// TestMCPWithoutElicitationRefusesProduction: a client that cannot show the
// confirmation prompt gets the production change refused, with a message
// that says how to go on, and nothing runs. confirm_production alone is the
// agent's word, not the user's.
func TestMCPWithoutElicitationRefusesProduction(t *testing.T) {
	session := newMCPElicitSession(t, mcpTestCapsNone)
	session.drain()

	text, isErr := session.result()
	if !isErr || session.cli.lastArgs() != nil {
		t.Errorf("isErr = %v, calls = %q: %s", isErr, session.cli.lastArgs(), text)
	}

	for _, want := range []string{"cannot show", "environment='pr-42'", "--" + flagTrustClientApproval} {
		if !strings.Contains(text, want) {
			t.Errorf("refusal %q does not mention %q", text, want)
		}
	}

	if strings.Contains(session.out.String(), mcpElicitMethod) {
		t.Error("the server sent an elicitation request to a client that never declared elicitation")
	}

	session.close()
}

// TestMCPTrustClientApprovalWithoutElicitation: started with
// --trust-client-approval, the server lets the change through for a client
// without elicitation; that client's own prompt is the human step.
func TestMCPTrustClientApprovalWithoutElicitation(t *testing.T) {
	session := newMCPElicitSessionWith(t, mcpTestCapsNone, true)
	session.drain()

	text, isErr := session.result()
	if isErr || session.cli.lastArgs() == nil || strings.Contains(session.out.String(), mcpElicitMethod) {
		t.Errorf("isErr = %v, calls = %q, out = %s: %s", isErr, session.cli.lastArgs(), session.out.String(), text)
	}

	session.close()
}

// TestMCPTrustClientApprovalStillAsksWhenItCan: the flag only covers clients
// that cannot be asked. A client with elicitation still gets the prompt, and
// a decline still refuses.
func TestMCPTrustClientApprovalStillAsksWhenItCan(t *testing.T) {
	session := newMCPElicitSessionWith(t, mcpTestCapsElicit, true)
	session.drain()

	requestID, _ := session.elicitation()
	session.write(`{"jsonrpc":"2.0","id":` + string(requestID) + `,"result":{"action":"decline"}}`)

	text, isErr := session.result()
	if !isErr || session.cli.lastArgs() != nil {
		t.Errorf("isErr = %v, calls = %q: %s", isErr, session.cli.lastArgs(), text)
	}

	session.close()
}

// TestMCPProductionShipAndRollbackRefusedWhenClientCannotAsk: the agent
// passing confirm_production=true is not enough on its own.
func TestMCPProductionShipAndRollbackRefusedWhenClientCannotAsk(t *testing.T) {
	for _, tool := range []string{"nextdeploy_ship", "nextdeploy_rollback"} {
		cli := newMCPFakeCLI(0, `{"status":"success"}`, "")

		payload, isErr := callTool(t, cli, tool, map[string]any{mcpArgConfirmProduction: true})
		if !isErr || cli.lastArgs() != nil {
			t.Errorf("%s: isErr = %v, calls = %q: %v", tool, isErr, cli.lastArgs(), payload)
		}

		if !strings.Contains(payloadText(payload), "cannot show") {
			t.Errorf("%s: refusal does not explain why: %v", tool, payload)
		}
	}
}
