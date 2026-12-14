package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
)

// The human step before a tool changes production.
//
// confirm_production is an argument the agent sets, so on its own it proves
// nothing about the user. The server itself makes sure a person said yes:
//
//  1. When the client declared the elicitation capability, the server asks
//     the user (elicitation/create) and runs nothing unless they accept.
//  2. When it did not, the server cannot ask, so it refuses. Clients differ
//     in whether they prompt before a tool annotated destructiveHint: true,
//     and the server cannot tell whether this one did. A person who knows
//     their client asks before destructive tools can start the server with
//     --trust-client-approval; that flag lives in the client's config, which
//     the agent's tool arguments cannot reach.

// mcpElicitMethod is the server-to-client request that asks the user.
const mcpElicitMethod = "elicitation/create"

// mcpElicitConfirmField is the checkbox the user ticks to approve.
const mcpElicitConfirmField = "confirm"

// mcpElicitAccept is the action a client returns when the user submitted.
const mcpElicitAccept = "accept"

var (
	errMCPUserDeclined = errors.New("the user declined this production change in the confirmation prompt; " +
		"nothing was run")
	errMCPCannotAsk = errors.New("refusing this production change: this MCP client cannot show " +
		"NextDeploy's confirmation prompt (it did not declare elicitation), so nothing proves a person " +
		"approved it. Ship to a preview environment (e.g. environment='pr-42'), run the nextdeploy " +
		"command yourself in a terminal, or, if your client asks you before every destructive tool, " +
		"start the server with `nextdeploy mcp --trust-client-approval`")
	errMCPClientGone  = errors.New("the client closed the connection before the user answered")
	errMCPClientError = errors.New("client error")
)

// rpcInbound is a response from the client to a request the server sent.
type rpcInbound struct {
	Result json.RawMessage `json:"result"`
	Error  *rpcError       `json:"error"`
}

// mcpOutbound is a request the server sends to the client.
type mcpOutbound struct {
	JSONRPC string `json:"jsonrpc"`
	ID      string `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params"`
}

// mcpElicitResult is the client's answer to elicitation/create.
type mcpElicitResult struct {
	Action  string         `json:"action"`
	Content map[string]any `json:"content"`
}

// mcpClientCanElicit reports whether initialize params declare the
// elicitation capability.
func mcpClientCanElicit(rawParams json.RawMessage) bool {
	var params struct {
		Capabilities map[string]json.RawMessage `json:"capabilities"`
	}

	err := json.Unmarshal(rawParams, &params)
	if err != nil {
		return false
	}

	_, ok := params.Capabilities["elicitation"]

	return ok
}

// mcpApproval is what one kind of confirmation prompt says: the checkbox
// title, and the errors for a user who declined and a client that cannot ask.
type mcpApproval struct {
	checkbox  string
	declined  error
	cannotAsk error
}

// mcpProductionApproval is the prompt before a production change.
func mcpProductionApproval() mcpApproval {
	return mcpApproval{
		checkbox:  "Yes, make this production change",
		declined:  errMCPUserDeclined,
		cannotAsk: errMCPCannotAsk,
	}
}

// confirmWithUser asks the user to approve a production change described by
// message and returns an error unless they accept with the box ticked. A
// client without elicitation cannot be asked, so the change is refused,
// unless the server was started with --trust-client-approval.
func (s *mcpServer) confirmWithUser(ctx context.Context, message string) error {
	return s.askUser(ctx, message, mcpProductionApproval())
}

// askUser is confirmWithUser for any kind of approval.
func (s *mcpServer) askUser(ctx context.Context, message string, approval mcpApproval) error {
	s.pendingMu.Lock()
	canElicit := s.canElicit
	s.pendingMu.Unlock()

	if !canElicit {
		if s.trustClientApproval {
			return nil
		}

		return approval.cannotAsk
	}

	raw, err := s.requestClient(ctx, mcpElicitMethod, map[string]any{
		mcpKeyMessage: message,
		"requestedSchema": objSchema(map[string]any{
			mcpElicitConfirmField: mcpElicitConfirmProp(approval.checkbox),
		}, mcpElicitConfirmField),
	})
	if err != nil {
		return fmt.Errorf("%w (%w)", approval.declined, err)
	}

	var answer mcpElicitResult

	err = json.Unmarshal(raw, &answer)
	if err != nil || answer.Action != mcpElicitAccept {
		return approval.declined
	}

	confirmed, isBool := answer.Content[mcpElicitConfirmField].(bool)
	if !isBool || !confirmed {
		return approval.declined
	}

	return nil
}

// mcpElicitConfirmProp is the one checkbox of the confirmation prompt.
func mcpElicitConfirmProp(title string) map[string]any {
	prop := boolProp("Tick to let the agent run it.")
	prop["title"] = title

	return prop
}

// requestClient sends a request to the client and waits for its response,
// for ctx to end, or for the client to go away.
func (s *mcpServer) requestClient(ctx context.Context, method string, params any) (json.RawMessage, error) {
	reply := make(chan rpcInbound, 1)

	s.pendingMu.Lock()
	if s.clientGone {
		s.pendingMu.Unlock()

		return nil, errMCPClientGone
	}

	s.nextRequestID++
	requestID := "nextdeploy-" + strconv.Itoa(s.nextRequestID)
	s.pending[requestID] = reply
	s.pendingMu.Unlock()

	defer func() {
		s.pendingMu.Lock()
		delete(s.pending, requestID)
		s.pendingMu.Unlock()
	}()

	s.writeMessage(mcpOutbound{JSONRPC: mcpJSONRPCVersion, ID: requestID, Method: method, Params: params})

	select {
	case <-ctx.Done():
		return nil, fmt.Errorf("waiting for the user: %w", ctx.Err())
	case inbound, ok := <-reply:
		if !ok {
			return nil, errMCPClientGone
		}

		if inbound.Error != nil {
			return nil, fmt.Errorf("%w %d: %s", errMCPClientError, inbound.Error.Code, inbound.Error.Message)
		}

		return inbound.Result, nil
	}
}

// deliverResponse hands a client response to the request waiting for it. It
// reports whether msg was a response at all (an id and no method).
func (s *mcpServer) deliverResponse(msg []byte) bool {
	var envelope struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Result json.RawMessage `json:"result"`
		Error  *rpcError       `json:"error"`
	}

	err := json.Unmarshal(msg, &envelope)
	if err != nil || envelope.Method != "" || len(envelope.ID) == 0 {
		return false
	}

	var requestID string

	err = json.Unmarshal(envelope.ID, &requestID)
	if err != nil {
		return true // not one of ours (ours are strings): ignore it.
	}

	s.pendingMu.Lock()
	reply := s.pending[requestID]
	s.pendingMu.Unlock()

	if reply != nil {
		reply <- rpcInbound{Result: envelope.Result, Error: envelope.Error}
	}

	return true
}

// clientClosed wakes every request still waiting for the client.
func (s *mcpServer) clientClosed() {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()

	s.clientGone = true
	for requestID, reply := range s.pending {
		close(reply)
		delete(s.pending, requestID)
	}
}

// mcpScopeWhere describes where a production change lands, for the prompt.
func mcpScopeWhere(dir string, scope mcpScope) string {
	where := "project " + dir

	switch {
	case scope.all:
		where += ", every server"
	case scope.server != "":
		where += ", server " + scope.server
	default:
	}

	return where
}
