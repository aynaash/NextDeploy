package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v3/cli/internal/bugreport"
	"github.com/aynaash/nextdeploy/v3/shared/sensitive"
)

var errReportFakeGH = errors.New("fake gh refused")

// Planted values that must never reach a draft, gh's argv or gh's stdin.
// Built from parts so secret scanners don't flag this file.
const (
	reportPlantedSecret = "planted-" + "stripe-secret-9931"
	reportPlantedToken  = "ghp_" + "Zz9yZz9yZz9yZz9yZz9yZz9yZz9yZz9yZz9y"
	reportPlantedIP     = "198.51.100.23"
	reportPlantedDomain = "shop.example.org"
)

// reportGHCall is one gh call the fake saw.
type reportGHCall struct {
	stdin string
	args  []string
}

// reportFakeGH stands in for gh. answers maps "issue create" style
// subcommand pairs to queued outputs; "!" fails that call.
type reportFakeGH struct {
	calls   []reportGHCall
	answers map[string][]string
}

func (f *reportFakeGH) run(_ context.Context, stdin string, args ...string) (string, error) {
	f.calls = append(f.calls, reportGHCall{stdin: stdin, args: args})

	key := strings.Join(args[:2], " ")

	queue := f.answers[key]
	if len(queue) == 0 {
		return "", nil
	}

	answer := queue[0]
	f.answers[key] = queue[1:]

	if answer == "!" {
		return "", errReportFakeGH
	}

	return answer, nil
}

// sent returns every argv and stdin gh received, joined.
func (f *reportFakeGH) sent() string {
	var all strings.Builder
	for _, call := range f.calls {
		all.WriteString(strings.Join(call.args, " ") + "\n" + call.stdin + "\n")
	}

	return all.String()
}

// newApprovingReportServer is newReportServer for a client that declared
// elicitation, whose user accepts every prompt.
func newApprovingReportServer(t *testing.T, fake *reportFakeGH) *mcpServer {
	t.Helper()

	server := newReportServer(t, fake)
	server.canElicit = true
	approveEveryPrompt(t, server)

	return server
}

// newReportServer is an MCP server whose gh is fake (nil: gh not installed)
// and whose client cannot be asked (no elicitation).
func newReportServer(t *testing.T, fake *reportFakeGH) *mcpServer {
	t.Helper()

	server := newMCPServer(new(safeBuffer))
	server.github = func() bugreport.GitHub {
		if fake == nil {
			return bugreport.GitHub{Run: nil}
		}

		return bugreport.GitHub{Run: fake.run}
	}

	return server
}

// mcpTestAccept is a user ticking the box and accepting the prompt.
const mcpTestAccept = `{"action":"accept","content":{"confirm":true}}`

// approveEveryPrompt answers each elicitation the server waits on with an
// accept, as a user clicking yes would, until the test ends.
func approveEveryPrompt(t *testing.T, server *mcpServer) {
	t.Helper()

	stop := make(chan struct{})
	done := make(chan struct{})

	go func() {
		defer close(done)

		answered := map[string]bool{}

		for {
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
			}

			server.pendingMu.Lock()
			for requestID, reply := range server.pending {
				if !answered[requestID] {
					answered[requestID] = true

					reply <- rpcInbound{Result: json.RawMessage(mcpTestAccept), Error: nil}
				}
			}
			server.pendingMu.Unlock()
		}
	}()

	t.Cleanup(func() { close(stop); <-done })
}

// reportProject is a project dir with a planted secret, domain and IP.
func reportProject(t *testing.T) string {
	t.Helper()

	sensitive.Clear()
	t.Cleanup(sensitive.Clear)

	dir := t.TempDir()
	files := map[string]string{
		"nextdeploy.yml": "target_type: vps\napp:\n  name: shop\n  domain: " + reportPlantedDomain +
			"\nservers:\n  - name: web-01\n    host: " + reportPlantedIP + "\n",
		".env": "STRIPE_SECRET_KEY=" + reportPlantedSecret + "\n",
	}

	for name, data := range files {
		err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}

	return dir
}

// reportArgs is a full report whose excerpt carries every planted value.
func reportArgs(confirm bool) toolArgs {
	return toolArgs{
		mcpArgSummary:    "ship panics after upload",
		mcpArgFailedStep: "nextdeploy_ship/activate",
		mcpArgErrorExcerpt: "panic: nil map writing release for https://" + reportPlantedDomain + " on " +
			reportPlantedIP + " key " + reportPlantedSecret + " token " + reportPlantedToken,
		mcpArgWhyNextDeploy: "nextdeploy_plan passes, the server is reachable, the panic is inside nextdeploy",
		mcpArgReproduced:    true,
		mcpArgExpected:      "the release activates",
		mcpArgSteps:         "nextdeploy ship",
		mcpArgConfirm:       confirm,
	}
}

// assertNoPlanted fails if text holds any planted value.
func assertNoPlanted(t *testing.T, where, text string) {
	t.Helper()

	for _, leak := range []string{reportPlantedSecret, reportPlantedToken, reportPlantedIP, reportPlantedDomain} {
		if strings.Contains(text, leak) {
			t.Errorf("%s leaked %q:\n%s", where, leak, text)
		}
	}
}

// payloadMap returns a tool payload as a map, and its JSON text.
func payloadMap(t *testing.T, payload any) (out map[string]any, text string) {
	t.Helper()

	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}

	out = map[string]any{}

	err = json.Unmarshal(data, &out)
	if err != nil {
		t.Fatal(err)
	}

	return out, string(data)
}

func TestMCPReportIssueToolSchema(t *testing.T) {
	tool := mcpReportIssueTool()
	ann := tool.Annotations

	if ann.ReadOnlyHint || ann.DestructiveHint || ann.IdempotentHint || !ann.OpenWorldHint {
		t.Errorf("annotations = %+v", ann)
	}

	schema, isMap := tool.InputSchema.(map[string]any)
	if !isMap {
		t.Fatalf("schema = %T", tool.InputSchema)
	}

	required, isList := schema["required"].([]string)
	if !isList || !slices.Equal(required, []string{
		mcpArgSummary, mcpArgFailedStep, mcpArgErrorExcerpt, mcpArgWhyNextDeploy, mcpArgReproduced,
	}) {
		t.Errorf("required = %v", schema["required"])
	}

	if _, listed := newMCPServer(new(safeBuffer)).toolHandlers()[mcpToolReportIssue]; !listed {
		t.Error("no handler for nextdeploy_report_issue")
	}

	// mcpDefaultGitHub only looks gh up on PATH; it never runs it.
	if github := mcpDefaultGitHub(); github.Run != nil {
		t.Log("gh is on PATH (not run)")
	}
}

func TestMCPReportArgs(t *testing.T) {
	args := reportArgs(false)
	delete(args, mcpArgSummary)

	_, err := mcpReportArgs(args)
	if !errors.Is(err, bugreport.ErrMissingField) {
		t.Errorf("without summary = %v", err)
	}

	args = reportArgs(false)
	args[mcpArgReproduced] = "yes"

	_, err = mcpReportArgs(args)
	if !errors.Is(err, errMCPReportReproduced) {
		t.Errorf("reproduced as a string = %v", err)
	}
}

func TestMCPReportIssueDraftIsScrubbed(t *testing.T) {
	dir := reportProject(t)
	fake := &reportFakeGH{calls: nil, answers: map[string][]string{
		"issue list": {`[{"number":3,"title":"bug(x)","url":"https://github.com/aynaash/nextdeploy/issues/3"}]`},
	}}

	payload, isErr := newReportServer(t, fake).runReportIssueTool(t.Context(), dir, reportArgs(false))
	if isErr {
		t.Fatalf("draft failed: %v", payload)
	}

	out, text := payloadMap(t, payload)
	assertNoPlanted(t, "draft", text)
	assertNoPlanted(t, "gh calls", fake.sent())

	if out[mcpKeyStatus] != mcpReportDraft || out["possible_duplicates"] == nil ||
		!strings.Contains(text, "redacted-host") {
		t.Errorf("draft = %s", text)
	}

	for _, call := range fake.calls {
		if call.args[1] != "list" {
			t.Errorf("a draft made gh call %v; drafts only search", call.args)
		}
	}
}

func TestMCPReportIssueDraftWithoutGH(t *testing.T) {
	payload, isErr := newReportServer(t, nil).runReportIssueTool(t.Context(), reportProject(t), reportArgs(false))

	out, text := payloadMap(t, payload)
	if isErr || out["duplicate_search"] == nil || !strings.Contains(text, "not installed") {
		t.Errorf("draft without gh = %s", text)
	}
}

func TestMCPReportIssueRefusals(t *testing.T) {
	server := newReportServer(t, &reportFakeGH{calls: nil, answers: map[string][]string{}})

	payload, isErr := server.runReportIssueTool(t.Context(), t.TempDir(), toolArgs{})
	if !isErr {
		t.Errorf("empty args = %v", payload)
	}

	args := reportArgs(true)
	args[mcpArgReproduced] = false

	payload, isErr = server.runReportIssueTool(t.Context(), reportProject(t), args)
	if _, text := payloadMap(t, payload); !isErr || !strings.Contains(text, "nobody reproduced") ||
		!strings.Contains(text, mcpKeyPrefilledURL) {
		t.Errorf("unreproduced confirm = %s", text)
	}

	dir := reportProject(t)
	writeReportLedger(t, dir, "{broken")

	payload, isErr = server.runReportIssueTool(t.Context(), dir, reportArgs(true))
	if _, text := payloadMap(t, payload); !isErr || !strings.Contains(text, "fix or delete it") {
		t.Errorf("broken ledger = %s", text)
	}
}

// writeReportLedger writes the project's reported.json.
func writeReportLedger(t *testing.T, dir, data string) {
	t.Helper()

	path := filepath.Join(dir, bugreport.LedgerFile)

	err := os.MkdirAll(filepath.Dir(path), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(path, []byte(data), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

func TestMCPReportIssueWithoutGHGivesTheLink(t *testing.T) {
	payload, isErr := newApprovingReportServer(t, nil).runReportIssueTool(t.Context(), reportProject(t), reportArgs(true))

	out, text := payloadMap(t, payload)
	if isErr || out[mcpKeyStatus] != mcpReportGHUnavailable ||
		!strings.Contains(text, `"prefilled_url":"https://github.com/aynaash/nextdeploy/issues/new?`) {
		t.Errorf("without gh = %s", text)
	}

	assertNoPlanted(t, "prefilled link", text)
}

// TestMCPReportIssueNeedsElicitation: filing always needs the server's own
// prompt. A client without elicitation gets the link to file by hand, even
// when the server was started with --trust-client-approval, and gh never runs.
func TestMCPReportIssueNeedsElicitation(t *testing.T) {
	for _, trusted := range []bool{false, true} {
		fake := &reportFakeGH{calls: nil, answers: map[string][]string{}}
		server := newReportServer(t, fake)
		server.trustClientApproval = trusted

		payload, isErr := server.runReportIssueTool(t.Context(), reportProject(t), reportArgs(true))

		out, text := payloadMap(t, payload)
		if isErr || out[mcpKeyStatus] != mcpReportManualFiling ||
			!strings.Contains(text, `"prefilled_url":"https://github.com/aynaash/nextdeploy/issues/new?`) {
			t.Errorf("trusted=%v, client without elicitation = %s", trusted, text)
		}

		if len(fake.calls) != 0 {
			t.Errorf("trusted=%v: gh ran without the user's approval: %+v", trusted, fake.calls)
		}
	}
}

func TestMCPReportIssueFilesOnce(t *testing.T) {
	dir := reportProject(t)
	fake := &reportFakeGH{calls: nil, answers: map[string][]string{
		"issue list":   {"[]"},
		"issue create": {"https://github.com/aynaash/nextdeploy/issues/41\n"},
	}}
	server := newApprovingReportServer(t, fake)

	payload, isErr := server.runReportIssueTool(t.Context(), dir, reportArgs(true))

	out, text := payloadMap(t, payload)
	if isErr || out[mcpKeyStatus] != mcpReportFiled || out[mcpKeyIssueURL] != "https://github.com/aynaash/nextdeploy/issues/41" ||
		out["labeled"] != any(true) {
		t.Fatalf("file = %s", text)
	}

	assertNoPlanted(t, "gh argv and stdin", fake.sent())

	create := fake.calls[len(fake.calls)-1]
	if !strings.Contains(create.stdin, "Fingerprint: `nd-fp-") || slices.Contains(create.args, create.stdin) ||
		!slices.Contains(create.args, "--body-file") {
		t.Errorf("create call = %+v", create)
	}

	calls := len(fake.calls)

	payload, isErr = server.runReportIssueTool(t.Context(), dir, reportArgs(true))

	out, text = payloadMap(t, payload)
	if isErr || out[mcpKeyStatus] != mcpReportAlreadyReported || out[mcpKeyIssueURL] != "https://github.com/aynaash/nextdeploy/issues/41" ||
		len(fake.calls) != calls {
		t.Errorf("second confirm = %s (gh calls %d -> %d)", text, calls, len(fake.calls))
	}
}

func TestMCPReportIssueCommentsOnDuplicate(t *testing.T) {
	fake := &reportFakeGH{calls: nil, answers: map[string][]string{
		"issue list":    {`[{"number":12,"title":"bug","url":"https://github.com/aynaash/nextdeploy/issues/12"}]`},
		"issue comment": {"https://github.com/aynaash/nextdeploy/issues/12#issuecomment-5\n"},
	}}

	payload, isErr := newApprovingReportServer(t, fake).runReportIssueTool(t.Context(), reportProject(t), reportArgs(true))

	out, text := payloadMap(t, payload)
	if isErr || out[mcpKeyStatus] != mcpReportCommented {
		t.Fatalf("duplicate = %s", text)
	}

	for _, call := range fake.calls {
		if call.args[1] == "create" {
			t.Errorf("filed a duplicate: %v", call.args)
		}
	}

	assertNoPlanted(t, "comment", fake.sent())
}

func TestMCPReportIssueCreateFails(t *testing.T) {
	fake := &reportFakeGH{calls: nil, answers: map[string][]string{"issue create": {"!", "!"}}}

	payload, isErr := newApprovingReportServer(t, fake).runReportIssueTool(t.Context(), reportProject(t), reportArgs(true))

	_, text := payloadMap(t, payload)
	if !isErr || !strings.Contains(text, "fake gh refused") || !strings.Contains(text, mcpKeyPrefilledURL) {
		t.Errorf("failed create = %s", text)
	}
}

func TestMCPReportIssueFiledButNotRecorded(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}

	dir := reportProject(t)
	nextdeployDir := filepath.Join(dir, ".nextdeploy")

	err := os.Mkdir(nextdeployDir, 0o500)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		chmodErr := os.Chmod(nextdeployDir, 0o700) //nolint:gosec // G302: undo the read-only mode so TempDir can clean up.
		if chmodErr != nil {
			t.Log(chmodErr)
		}
	})

	fake := &reportFakeGH{calls: nil, answers: map[string][]string{
		"issue create": {"https://github.com/aynaash/nextdeploy/issues/50"},
	}}

	payload, isErr := newApprovingReportServer(t, fake).runReportIssueTool(t.Context(), dir, reportArgs(true))

	out, text := payloadMap(t, payload)
	if isErr || out[mcpKeyStatus] != mcpReportFiled || out[mcpKeyWarnings] == nil {
		t.Errorf("unrecorded file = %s", text)
	}
}

// TestMCPReportIssueAsksThroughElicitation files a report over a real
// session: the server asks the user, and gh runs only after they accept.
func TestMCPReportIssueAsksThroughElicitation(t *testing.T) {
	for _, testCase := range []struct {
		name, reply string
		wantFiled   bool
	}{
		{name: "accept", reply: `{"action":"accept","content":{"confirm":true}}`, wantFiled: true},
		{name: "decline", reply: `{"action":"decline"}`, wantFiled: false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			dir := reportProject(t)
			fake := &reportFakeGH{calls: nil, answers: map[string][]string{
				"issue create": {"https://github.com/aynaash/nextdeploy/issues/77"},
			}}
			session := newMCPElicitSessionConfigured(t, mcpTestCapsElicit, false, func(server *mcpServer) {
				server.github = func() bugreport.GitHub { return bugreport.GitHub{Run: fake.run} }
			})

			args, err := json.Marshal(reportArgs(true))
			if err != nil {
				t.Fatal(err)
			}

			session.write(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"` + mcpToolReportIssue +
				`","arguments":` + strings.TrimSuffix(string(args), "}") + `,"project_dir":` + strconv.Quote(dir) + `}}}`)

			requestID, message := session.elicitation()
			if !strings.Contains(message, "ship panics after upload") {
				t.Errorf("elicitation message %q does not show the title", message)
			}

			session.write(`{"jsonrpc":"2.0","id":` + string(requestID) + `,"result":` + testCase.reply + `}`)

			text, isErr := session.result()
			session.close()

			filed := strings.Contains(fake.sent(), "issue create")
			if filed != testCase.wantFiled || isErr == testCase.wantFiled {
				t.Errorf("filed = %v, isErr = %v: %s", filed, isErr, text)
			}

			if !testCase.wantFiled && !strings.Contains(text, "declined filing") {
				t.Errorf("refusal should say the user declined: %s", text)
			}
		})
	}
}
