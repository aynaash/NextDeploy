package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

var (
	errDiskFull    = errors.New("disk full")
	errHealthGate  = errors.New("health check failed after 5m: 500 from /api/health")
	errConnLost    = errors.New("ssh: connection lost")
	errRefused     = errors.New("dial tcp 127.0.0.1:2: connect: connection refused")
	errPermissions = errors.New("sudo: a password is required")
	errNotEnough   = errors.New("not enough releases")
)

// fakeNode is a server in memory: a live release, a history on disk, and a
// record of every call.
type fakeNode struct {
	name        string
	mu          sync.Mutex
	live        string
	history     []string // oldest first, all on disk.
	unreachable bool
	inspectErr  error
	failStage   bool
	failActive  bool
	failRevert  bool
	ignoreExact bool // an old daemon: RollbackTo "succeeds" without moving.
	staged      []string
	activations []string
	rollbacks   []string
}

func newFake(name, live string) *fakeNode {
	return fakeWith(name, live, "050-older", live)
}

// fakeWith is a fake whose release history (oldest first) is history.
func fakeWith(name, live string, history ...string) *fakeNode {
	fake := new(fakeNode)
	fake.name, fake.live, fake.history = name, live, history

	return fake
}

func (f *fakeNode) Name() string { return f.name }

func (f *fakeNode) ActiveRelease(context.Context, string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.unreachable {
		return "", fmt.Errorf("%w: %w", ErrUnreachable, errRefused)
	}

	if f.inspectErr != nil {
		return "", f.inspectErr
	}

	return f.live, nil
}

func (f *fakeNode) Stage(_ context.Context, _, releaseID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.failStage {
		return errDiskFull
	}

	f.staged = append(f.staged, releaseID)

	return nil
}

func (f *fakeNode) Activate(_ context.Context, _, releaseID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.activations = append(f.activations, releaseID)
	if f.failActive {
		return errHealthGate
	}

	f.live = releaseID

	return nil
}

func (f *fakeNode) RollbackTo(_ context.Context, _, releaseID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.rollbacks = append(f.rollbacks, releaseID)
	if f.failRevert {
		return errConnLost
	}

	if !f.ignoreExact {
		f.live = releaseID
	}

	return nil
}

func (f *fakeNode) RollbackBy(_ context.Context, _ string, steps int, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	steps = max(steps, 1)

	idx := slices.Index(f.history, f.live)
	if idx-steps < 0 {
		return errNotEnough
	}

	f.live = f.history[idx-steps]

	return nil
}

func three() []*fakeNode {
	return []*fakeNode{newFake("web-01", "100-old"), newFake("web-02", "100-old"), newFake("web-03", "100-old")}
}

func asNodes(fakes []*fakeNode) []Node {
	out := make([]Node, len(fakes))
	for i, f := range fakes {
		out[i] = f
	}

	return out
}

func testPlan() *Plan {
	return &Plan{
		App: "shop", Tarball: "app.tar.gz", ReleaseID: "200-new",
		BatchSize: 0, OnFailure: "", AllowPartial: false,
		Traffic: nil, DrainWait: 0, Sleep: nil,
	}
}

func lives(fakes []*fakeNode) string {
	out := make([]string, len(fakes))
	for i, f := range fakes {
		out[i] = f.live
	}

	return strings.Join(out, ",")
}

func states(rep *Report) string {
	out := make([]string, len(rep.Nodes))
	for i := range rep.Nodes {
		out[i] = rep.Nodes[i].State
	}

	return strings.Join(out, ",")
}

// deployOutcome is a Deploy call's report and error.
type deployOutcome struct {
	rep *Report
	err error
}

// runDeploy deploys plan to fakes.
func runDeploy(t *testing.T, fakes []*fakeNode, plan *Plan) deployOutcome {
	t.Helper()

	nodes := asNodes(fakes)
	rep := NewReport(nodes, plan)
	err := Deploy(context.Background(), nodes, plan, rep, nil)

	return deployOutcome{rep: rep, err: err}
}

func TestDeployHappyPath(t *testing.T) {
	t.Parallel()

	fakes := three()

	result := runDeploy(t, fakes, testPlan())

	rep, err := result.rep, result.err
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}

	if got := lives(fakes); got != "200-new,200-new,200-new" {
		t.Errorf("live = %s", got)
	}

	if got := states(rep); got != "live,live,live" || rep.FailedPhase != "" || rep.Partial {
		t.Errorf("states = %s, phase = %q, partial = %v", got, rep.FailedPhase, rep.Partial)
	}

	for _, node := range rep.Nodes {
		if !node.Staged || node.Previous != "100-old" {
			t.Errorf("%+v", node)
		}
	}
}

func TestDeployStagesEverywhereBeforeAnySwitch(t *testing.T) {
	t.Parallel()

	fakes := three()
	plan := testPlan()

	rep := NewReport(asNodes(fakes), plan)

	var order []string

	logf := func(format string, args ...any) { order = append(order, fmt.Sprintf(format, args...)) }

	err := Deploy(context.Background(), asNodes(fakes), plan, rep, logf)
	if err != nil {
		t.Fatal(err)
	}

	lastStaged, firstSwitch := -1, -1

	for idx, line := range order {
		if strings.HasSuffix(line, ": staged") {
			lastStaged = idx
		}

		if strings.HasPrefix(line, "Switching") && firstSwitch < 0 {
			firstSwitch = idx
		}
	}

	if lastStaged < 0 || firstSwitch < lastStaged {
		t.Errorf("a server switched before every server was staged:\n%s", strings.Join(order, "\n"))
	}
}

func TestDeployStageFailureSwitchesNobody(t *testing.T) {
	t.Parallel()

	fakes := three()
	fakes[2].failStage = true

	result := runDeploy(t, fakes, testPlan())

	rep, err := result.rep, result.err
	if !errors.Is(err, ErrStage) || rep.FailedPhase != PhaseStage {
		t.Fatalf("err = %v, phase = %q, want a stage failure", err, rep.FailedPhase)
	}

	for _, f := range fakes {
		if len(f.activations) != 0 {
			t.Errorf("%s was activated after a stage failure", f.name)
		}
	}

	if got := states(rep); got != "staged,staged,failed" {
		t.Errorf("states = %s", got)
	}

	if !strings.Contains(rep.Nodes[2].Error, "disk full") {
		t.Errorf("web-03 error not recorded: %+v", rep.Nodes[2])
	}
}

func TestDeployActivationFailureRollsBackSwitchedServers(t *testing.T) {
	t.Parallel()

	// web-01 switches, web-02 fails its gate. web-01 must go back to 100-old
	// and web-03 must never be switched.
	fakes := three()
	fakes[1].failActive = true

	result := runDeploy(t, fakes, testPlan())

	rep, err := result.rep, result.err
	if !errors.Is(err, ErrActivate) || rep.FailedPhase != PhaseActivate {
		t.Fatalf("err = %v, phase = %q", err, rep.FailedPhase)
	}

	if got := lives(fakes); got != "100-old,100-old,100-old" {
		t.Errorf("live = %s, want every server back on 100-old", got)
	}

	if !slices.Equal(fakes[0].rollbacks, []string{"100-old"}) {
		t.Errorf("web-01 rollbacks = %v", fakes[0].rollbacks)
	}

	if len(fakes[1].rollbacks) != 0 {
		t.Error("the daemon already restored web-02; the CLI must not roll it back again")
	}

	if len(fakes[2].activations) != 0 {
		t.Error("web-03 was activated after an earlier batch failed")
	}

	if got := states(rep); got != "rolled_back,failed,staged" {
		t.Errorf("states = %s", got)
	}
}

func TestDeployBatchOfTwoRollsBackTheGoodHalfOfTheBatch(t *testing.T) {
	t.Parallel()

	fakes := three()
	fakes[1].failActive = true
	plan := testPlan()
	plan.BatchSize = 2

	result := runDeploy(t, fakes, plan)

	rep, err := result.rep, result.err
	if err == nil {
		t.Fatal("want an error")
	}

	if got := lives(fakes); got != "100-old,100-old,100-old" {
		t.Errorf("live = %s", got)
	}

	if rep.BatchSize != 2 {
		t.Errorf("report batch_size = %d", rep.BatchSize)
	}
}

func TestDeployHaltLeavesSwitchedServersAlone(t *testing.T) {
	t.Parallel()

	fakes := three()
	fakes[1].failActive = true
	plan := testPlan()
	plan.OnFailure = config.OnFailureHalt

	result := runDeploy(t, fakes, plan)

	rep, err := result.rep, result.err
	if err == nil || !strings.Contains(err.Error(), "halted (on_failure: halt) with 1 server(s)") {
		t.Fatalf("err = %v", err)
	}

	if got := lives(fakes); got != "200-new,100-old,100-old" {
		t.Errorf("live = %s", got)
	}

	if got := states(rep); got != "live,failed,staged" || rep.OnFailure != config.OnFailureHalt {
		t.Errorf("states = %s, on_failure = %q", got, rep.OnFailure)
	}
}

func TestDeployFirstDeployCannotRollBackAndSaysSo(t *testing.T) {
	t.Parallel()

	fakes := three()
	for _, f := range fakes {
		f.live = ""
	}

	fakes[1].failActive = true

	result := runDeploy(t, fakes, testPlan())

	err := result.err
	if !errors.Is(err, ErrNoPrevious) || !errors.Is(err, ErrRollbackIncomplete) {
		t.Fatalf("err = %v, want it to say web-01 has nothing to return to", err)
	}
}

func TestDeployFailedRollbackIsReported(t *testing.T) {
	t.Parallel()

	fakes := three()
	fakes[0].failRevert = true
	fakes[1].failActive = true

	result := runDeploy(t, fakes, testPlan())

	rep, err := result.rep, result.err
	if !errors.Is(err, ErrRollbackIncomplete) || !strings.Contains(err.Error(), "web-01") {
		t.Fatalf("err = %v", err)
	}

	if rep.Nodes[0].State != StateLive || !strings.HasPrefix(rep.Nodes[0].Error, "rollback: ") {
		t.Errorf("web-01 = %+v, want live with the rollback error", rep.Nodes[0])
	}
}

func TestDeployRefusesAnUnreachableServer(t *testing.T) {
	t.Parallel()

	fakes := three()
	fakes[1].unreachable = true

	result := runDeploy(t, fakes, testPlan())

	rep, err := result.rep, result.err
	if !errors.Is(err, ErrInspect) || rep.FailedPhase != PhaseInspect {
		t.Fatalf("err = %v, phase = %q", err, rep.FailedPhase)
	}

	for _, f := range fakes {
		if len(f.staged)+len(f.activations) != 0 {
			t.Errorf("%s was touched although the fleet was refused", f.name)
		}
	}

	if rep.Nodes[1].State != StateFailed || !strings.Contains(rep.Nodes[1].Error, "connection refused") {
		t.Errorf("web-02 = %+v", rep.Nodes[1])
	}
}

func TestDeployAllowPartialSkipsAndReportsUnreachableServers(t *testing.T) {
	t.Parallel()

	fakes := three()
	fakes[1].unreachable = true
	plan := testPlan()
	plan.AllowPartial = true

	result := runDeploy(t, fakes, plan)

	rep, err := result.rep, result.err
	if err != nil {
		t.Fatal(err)
	}

	if got := lives(fakes); got != "200-new,100-old,200-new" {
		t.Errorf("live = %s", got)
	}

	if got := states(rep); got != "live,skipped,live" || !rep.Partial || !rep.AllowPartial {
		t.Errorf("states = %s, partial = %v", got, rep.Partial)
	}

	if !rep.Nodes[1].Skipped || !strings.Contains(rep.Nodes[1].Error, "connection refused") {
		t.Errorf("web-02 = %+v, want skipped with the reason", rep.Nodes[1])
	}
}

func TestDeployAllowPartialStillRefusesOtherFailures(t *testing.T) {
	t.Parallel()

	fakes := three()
	fakes[2].inspectErr = errPermissions
	plan := testPlan()
	plan.AllowPartial = true

	result := runDeploy(t, fakes, plan)

	err := result.err
	if !errors.Is(err, ErrInspect) {
		t.Fatalf("err = %v: only unreachable servers may be skipped", err)
	}

	// The cause stays reachable, so a caller can tell why (a local SSH
	// config error is reported as a config problem), and the message lists
	// the server.
	if !errors.Is(err, errPermissions) || !strings.Contains(err.Error(), "web-03: "+errPermissions.Error()) {
		t.Errorf("err = %v", err)
	}
}

func TestNodeFailuresKeepCausesInOrder(t *testing.T) {
	t.Parallel()

	failures := joinFailures([]error{nil, fmt.Errorf("web-02: %w", errDiskFull), nil, errConnLost})
	if failures.Error() != "web-02: disk full; ssh: connection lost" ||
		!errors.Is(failures, errDiskFull) || !errors.Is(failures, errConnLost) || errors.Is(failures, errRefused) {
		t.Errorf("failures = %v", failures)
	}
}

func TestDeployAllowPartialWithNobodyReachable(t *testing.T) {
	t.Parallel()

	fakes := three()
	for _, f := range fakes {
		f.unreachable = true
	}

	plan := testPlan()
	plan.AllowPartial = true

	result := runDeploy(t, fakes, plan)

	rep, err := result.rep, result.err
	if !errors.Is(err, ErrNoReachableServers) || rep.FailedPhase != PhaseInspect {
		t.Fatalf("err = %v, phase = %q", err, rep.FailedPhase)
	}

	if got := states(rep); got != "skipped,skipped,skipped" {
		t.Errorf("states = %s", got)
	}
}

func TestDeployRefusesEmptyAndDuplicateFleets(t *testing.T) {
	t.Parallel()

	result := runDeploy(t, nil, testPlan())

	err := result.err
	if !errors.Is(err, ErrNoServers) {
		t.Errorf("empty fleet err = %v", err)
	}

	result = runDeploy(t, []*fakeNode{newFake("web-01", "1"), newFake("web-01", "1")}, testPlan())

	err = result.err
	if !errors.Is(err, ErrDuplicateServer) {
		t.Errorf("duplicate names err = %v", err)
	}
}

// TestReportJSONShape pins the keys of the `fleet` object in `ship --all
// --json`. Agents, the MCP server and the simulation harness read them.
func TestReportJSONShape(t *testing.T) {
	t.Parallel()

	fakes := three()
	fakes[1].failActive = true

	result := runDeploy(t, fakes, testPlan())

	rep, deployErr := result.rep, result.err
	if !errors.Is(deployErr, ErrActivate) {
		t.Fatalf("Deploy = %v", deployErr)
	}

	data, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}

	want := `{"release_id":"200-new","batch_size":1,"on_failure":"rollback_fleet","allow_partial":false,` +
		`"partial":false,"failed_phase":"activate","nodes":[` +
		`{"server":"web-01","state":"rolled_back","previous_release":"100-old","staged":true,"activated":false,` +
		`"rolled_back":true,"skipped":false},` +
		`{"server":"web-02","state":"failed","previous_release":"100-old","staged":true,"activated":false,` +
		`"rolled_back":false,"skipped":false,"error":"health check failed after 5m: 500 from /api/health"},` +
		`{"server":"web-03","state":"staged","previous_release":"100-old","staged":true,"activated":false,` +
		`"rolled_back":false,"skipped":false}]}`
	if string(data) != want {
		t.Errorf("report JSON =\n%s\nwant\n%s", data, want)
	}

	// Behind a load balancer each switched server also reports drained.
	var waits []time.Duration

	drained := runDeploy(t, three(), lbPlan(newLB(), 1, &waits))
	if drained.err != nil {
		t.Fatal(drained.err)
	}

	data, err = json.Marshal(drained.rep.Nodes[0])
	if err != nil {
		t.Fatal(err)
	}

	want = `{"server":"web-01","state":"live","previous_release":"100-old","staged":true,"activated":true,` +
		`"rolled_back":false,"skipped":false,"drained":true}`
	if string(data) != want {
		t.Errorf("drained node JSON =\n%s\nwant\n%s", data, want)
	}
}
