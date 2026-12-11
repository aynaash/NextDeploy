// Package fleet rolls one release across several servers: build once, stage
// everywhere, then switch traffic in health-gated batches, and put servers
// back on their previous release if a batch fails.
//
// The orchestration is written against the Node interface, not SSH, so every
// failure path is tested with in-memory fakes. cli/cmd wires real servers in.
//
// The Report it returns is the `fleet` object of `nextdeploy ship --all
// --json`. Its keys and state values are a stable contract: agents, the MCP
// server and the docker simulation harness assert on them.
package fleet

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// Sentinel errors. Callers match them with errors.Is.
var (
	// ErrUnreachable marks a node the CLI could not connect to. Only these
	// nodes may be skipped, and only with Plan.AllowPartial.
	ErrUnreachable = errors.New("server unreachable")
	// ErrNoServers means the fleet is empty.
	ErrNoServers = errors.New("no servers to deploy to")
	// ErrDuplicateServer means two servers[] entries share a name, so the
	// report could not tell them apart.
	ErrDuplicateServer = errors.New("two servers in nextdeploy.yml share a name; give each a unique name")
	// ErrNoReachableServers means every server was skipped as unreachable.
	ErrNoReachableServers = errors.New("no server is reachable")
	// ErrInspect means the live release could not be read on every server.
	ErrInspect = errors.New("could not read the live release on every server")
	// ErrStage means staging failed; no server was switched.
	ErrStage = errors.New("staging failed, no server was switched")
	// ErrActivate means a server failed its health gate (or could not be
	// switched).
	ErrActivate = errors.New("activation failed")
	// ErrRollbackIncomplete means a server that took the new release could
	// not be put back.
	ErrRollbackIncomplete = errors.New("rollback was incomplete")
	// ErrNoPrevious means a switched server had no release to go back to
	// (its first deploy).
	ErrNoPrevious = errors.New("first deploy, no previous release to return to")
)

// Node is one server, as the orchestrator sees it.
type Node interface {
	// Name is the server's name in nextdeploy.yml (its host when unnamed).
	Name() string
	// ActiveRelease returns the live release id, or "" when nothing is
	// deployed. A connection failure wraps ErrUnreachable.
	ActiveRelease(ctx context.Context, app string) (string, error)
	// Stage uploads the tarball and unpacks it as releaseID. Traffic does
	// not move.
	Stage(ctx context.Context, tarball, releaseID string) error
	// Activate starts releaseID, gates it on its health check and switches
	// traffic to it. On failure the daemon restores the previous release.
	Activate(ctx context.Context, app, releaseID string) error
	// RollbackTo switches back to exactly releaseID.
	RollbackTo(ctx context.Context, app, releaseID string) error
}

// Plan says what to deploy and how.
type Plan struct {
	App       string
	Tarball   string
	ReleaseID string
	// BatchSize is how many servers are switched at a time; <= 0 means 1.
	BatchSize int
	// OnFailure is config.OnFailureRollbackFleet (the default) or
	// config.OnFailureHalt.
	OnFailure string
	// AllowPartial skips servers that are unreachable when the deploy
	// starts, instead of refusing. They are reported, never hidden.
	AllowPartial bool
	// Traffic, when set (ingress.type cloudflare_lb), takes each server out
	// of the load balancer before it switches and puts it back after, so no
	// request lands on a server mid-restart. DrainWait lets in-flight
	// requests finish.
	Traffic   Traffic
	DrainWait time.Duration
	// Sleep waits DrainWait; nil means a real, cancellable wait. Tests
	// replace it.
	Sleep Sleep
}

// Node states in a Report. Exactly one applies to each server.
const (
	// StateSkipped: unreachable at the start, skipped under --allow-partial.
	StateSkipped = "skipped"
	// StateRolledBack: took the new release, then was put back on its previous one.
	StateRolledBack = "rolled_back"
	// StateLive: serving the new release.
	StateLive = "live"
	// StateFailed: this server's own step failed. A failed activation leaves
	// it on its previous release (the daemon restores it).
	StateFailed = "failed"
	// StateStaged: holds the new release on disk but never switched to it.
	StateStaged = "staged"
	// StateUnchanged: nothing happened on this server.
	StateUnchanged = "unchanged"
)

// Phases a deploy can stop in (Report.FailedPhase).
const (
	PhaseInspect  = "inspect"
	PhaseStage    = "stage"
	PhaseActivate = "activate"
)

// NodeResult is what happened on one server.
type NodeResult struct {
	Server string `json:"server"`
	// State is one of the State* constants.
	State string `json:"state"`
	// Previous is the release the server ran before ("" on a first deploy
	// or when it was skipped).
	Previous   string `json:"previous_release"`
	Staged     bool   `json:"staged"`
	Activated  bool   `json:"activated"`
	RolledBack bool   `json:"rolled_back"`
	Skipped    bool   `json:"skipped"`
	// Drained is true when the server was taken out of the load balancer
	// (ingress) for its switch. It is back in rotation unless Error names
	// a failed undrain. Absent without a load balancer.
	Drained bool `json:"drained,omitempty"`
	// ManuallyDrained is true when the server was already out of the load
	// balancer (an operator drained it) when its switch began. The deploy
	// leaves it out; `nextdeploy undrain` puts it back. Absent otherwise.
	ManuallyDrained bool   `json:"manually_drained,omitempty"`
	Error           string `json:"error,omitempty"`
}

// Report is the outcome of a fleet deploy, servers in config order.
type Report struct {
	ReleaseID    string `json:"release_id"`
	BatchSize    int    `json:"batch_size"`
	OnFailure    string `json:"on_failure"`
	AllowPartial bool   `json:"allow_partial"`
	// Partial is true when at least one server was skipped: the fleet is
	// not on one release even if the deploy succeeded.
	Partial bool `json:"partial"`
	// FailedPhase is where the deploy stopped (Phase*), "" on success.
	FailedPhase string       `json:"failed_phase,omitempty"`
	Nodes       []NodeResult `json:"nodes"`
}

// Logf is how the orchestrator narrates progress. nil is allowed.
type Logf func(format string, args ...any)

// NewReport is the report for nodes before anything has run.
func NewReport(nodes []Node, plan *Plan) *Report {
	rep := &Report{
		ReleaseID:    plan.ReleaseID,
		BatchSize:    batchSize(plan),
		OnFailure:    onFailure(plan),
		AllowPartial: plan.AllowPartial,
		Partial:      false,
		FailedPhase:  "",
		Nodes:        make([]NodeResult, len(nodes)),
	}

	for i, node := range nodes {
		rep.Nodes[i] = NodeResult{
			Server: node.Name(), State: StateUnchanged, Previous: "",
			Staged: false, Activated: false, RolledBack: false, Skipped: false, Drained: false,
			ManuallyDrained: false, Error: "",
		}
	}

	return rep
}

func batchSize(plan *Plan) int {
	if plan.BatchSize <= 0 {
		return 1
	}

	return plan.BatchSize
}

func onFailure(plan *Plan) string {
	if plan.OnFailure == "" {
		return config.OnFailureRollbackFleet
	}

	return plan.OnFailure
}

// Inspect records every server's live release in rep, so a rollback knows
// where "back" is. It changes nothing on any server. An unreachable server
// fails it, unless plan.AllowPartial, in which case the server is marked
// skipped; if every server is skipped it fails with ErrNoReachableServers.
//
// `ship --all` runs it before the build, so a dead server is reported in
// seconds rather than after a five-minute `next build`, and Deploy runs it
// again just before staging.
func Inspect(ctx context.Context, nodes []Node, plan *Plan, rep *Report) error {
	err := checkFleet(nodes)
	if err != nil {
		rep.FailedPhase = PhaseInspect

		return err
	}

	var lock sync.Mutex

	failures := make([]error, len(nodes))

	forEach(nodes, func(idx int, node Node) {
		previous, readErr := node.ActiveRelease(ctx, plan.App)

		lock.Lock()
		defer lock.Unlock()

		result := &rep.Nodes[idx]
		result.Previous, result.Skipped, result.Error = previous, false, ""

		switch {
		case readErr == nil:
		case plan.AllowPartial && errors.Is(readErr, ErrUnreachable):
			result.Skipped, result.Error = true, readErr.Error()
		default:
			result.Error = readErr.Error()
			failures[idx] = fmt.Errorf("%s: %w", node.Name(), readErr)
		}
	})

	rep.finish()

	if failed(failures) {
		rep.FailedPhase = PhaseInspect

		return fmt.Errorf("%w, nothing was changed: %w", ErrInspect, joinFailures(failures))
	}

	if rep.Partial && len(reachable(nodes, rep)) == 0 {
		rep.FailedPhase = PhaseInspect

		return fmt.Errorf("%w (%d of %d skipped), nothing was changed", ErrNoReachableServers, len(nodes), len(nodes))
	}

	return nil
}

// checkFleet refuses an empty fleet and one with two servers of one name.
func checkFleet(nodes []Node) error {
	if len(nodes) == 0 {
		return ErrNoServers
	}

	seen := make(map[string]bool, len(nodes))
	for _, node := range nodes {
		if seen[node.Name()] {
			return fmt.Errorf("%w: %q", ErrDuplicateServer, node.Name())
		}

		seen[node.Name()] = true
	}

	return nil
}

// Deploy runs the plan. It returns an error when any step failed; rep says
// what state every server is in either way.
//
//  1. Inspect (again): record each server's live release.
//  2. Stage the release on every reachable server in parallel. If any
//     fails, stop: no server has switched, so nothing needs undoing.
//  3. Activate in batches of BatchSize, in config order. If a server fails
//     its gate, stop; with on_failure rollback_fleet every server switched so
//     far goes back to its previous release. The failed server itself is
//     not touched: the daemon already restored it.
func Deploy(ctx context.Context, nodes []Node, plan *Plan, rep *Report, logf Logf) error {
	if logf == nil {
		logf = func(string, ...any) {}
	}

	err := Inspect(ctx, nodes, plan, rep)
	if err != nil {
		return err
	}

	index := make(map[string]int, len(nodes))
	for i, node := range nodes {
		index[node.Name()] = i
	}

	targets := reachable(nodes, rep)

	err = CheckDrainable(ctx, plan, nodeNames(targets))
	if err != nil {
		rep.FailedPhase = PhaseActivate

		return err
	}

	run := &deployment{
		nodes: nodes, plan: plan, rep: rep, logf: logf, index: index, drain: newDrainer(plan, len(targets), logf),
	}
	defer rep.finish()

	err = run.stage(ctx)
	if err != nil {
		return err
	}

	return run.activate(ctx)
}

// deployment is one Deploy call after inspection.
type deployment struct {
	nodes []Node
	plan  *Plan
	rep   *Report
	logf  Logf
	// index maps a server name to its position in nodes and rep.Nodes.
	index map[string]int
	// drain is nil without a load balancer to drain.
	drain *drainer
}

func (d *deployment) stage(ctx context.Context) error {
	targets := reachable(d.nodes, d.rep)
	d.logf("Staging %s on %d server(s)...", d.plan.ReleaseID, len(targets))

	var lock sync.Mutex

	failures := make([]error, len(targets))

	forEach(targets, func(idx int, node Node) {
		err := node.Stage(ctx, d.plan.Tarball, d.plan.ReleaseID)

		lock.Lock()
		defer lock.Unlock()

		result := d.result(node)
		if err != nil {
			result.Error = err.Error()
			failures[idx] = fmt.Errorf("%s: %w", node.Name(), err)

			return
		}

		result.Staged = true

		d.logf("  %s: staged", node.Name())
	})

	if failed(failures) {
		d.rep.FailedPhase = PhaseStage

		return fmt.Errorf("%w: %w", ErrStage, joinFailures(failures))
	}

	return nil
}

func (d *deployment) activate(ctx context.Context) error {
	targets := reachable(d.nodes, d.rep)
	batch := batchSize(d.plan)

	for start := 0; start < len(targets); start += batch {
		group := targets[start:min(start+batch, len(targets))]
		d.logf("Switching %s to %s...", names(group), d.plan.ReleaseID)

		err := d.activateBatch(ctx, group)
		if err == nil {
			continue
		}

		d.rep.FailedPhase = PhaseActivate

		return d.recover(ctx, err)
	}

	return nil
}

// activateBatch switches one batch in parallel and returns its failures.
func (d *deployment) activateBatch(ctx context.Context, group []Node) error {
	var lock sync.Mutex

	failures := make([]error, len(group))

	forEach(group, func(idx int, node Node) {
		outcome, err := d.activateNode(ctx, node)

		// A failed undrain after a good switch, or a deploy that timed out
		// while the daemon finished the switch, still leaves the server on
		// the new release: count it as switched so a fleet rollback covers it.
		switched := err == nil || d.liveOnNew(ctx, node, err)

		lock.Lock()
		defer lock.Unlock()

		result := d.result(node)
		result.Drained, result.ManuallyDrained = outcome.drained, outcome.alreadyOut

		if err != nil {
			result.Error = err.Error()
			result.Activated = switched
			failures[idx] = fmt.Errorf("%s: %w", node.Name(), err)

			return
		}

		result.Activated = true

		d.logf("  %s: live on %s", node.Name(), d.plan.ReleaseID)
	})

	if failed(failures) {
		return fmt.Errorf("%w: %w", ErrActivate, joinFailures(failures))
	}

	return nil
}

// activateNode switches one server, through the load balancer drain when
// there is one. The outcome says whether it left the load balancer.
func (d *deployment) activateNode(ctx context.Context, node Node) (drainOutcome, error) {
	activate := func() error { return node.Activate(ctx, d.plan.App, d.plan.ReleaseID) }
	if d.drain == nil {
		return drainOutcome{drained: false, alreadyOut: false}, activate()
	}

	return d.drain.activate(ctx, node, activate)
}

// Recovery runs after the deploy's own context may be done (the budget ran
// out, or the operator pressed Ctrl-C): a rollback under a dead context
// would do nothing. Each call gets a fresh deadline instead.
const (
	// rollbackTimeout bounds one server's rollback: the daemon health-gates
	// the release it returns to, which can take minutes.
	rollbackTimeout = 10 * time.Minute
	// readBackTimeout bounds reading one server's live release.
	readBackTimeout = time.Minute
)

// recoveryContext is ctx without its cancellation, bounded by timeout.
func recoveryContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), timeout)
}

// liveOnNew reports whether node runs the new release after a failed
// activation. A drained deploy can fail after the switch (the undrain), and
// a deploy whose context ended may have given up while the daemon finished
// the switch: both ask the server. Otherwise the daemon has already
// restored the previous release, so there is nothing to ask.
func (d *deployment) liveOnNew(ctx context.Context, node Node, cause error) bool {
	if d.drain == nil && ctx.Err() == nil && !isContextError(cause) {
		return false
	}

	readCtx, cancel := recoveryContext(ctx, readBackTimeout)
	defer cancel()

	live, err := node.ActiveRelease(readCtx, d.plan.App)

	return err == nil && live == d.plan.ReleaseID
}

// isContextError reports whether err came from a canceled or expired context.
func isContextError(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// recover applies on_failure after a failed batch.
func (d *deployment) recover(ctx context.Context, cause error) error {
	if onFailure(d.plan) == config.OnFailureHalt {
		return fmt.Errorf("%w; halted (on_failure: halt) with %d server(s) on %s",
			cause, d.count(func(r *NodeResult) bool { return r.Activated }), d.plan.ReleaseID)
	}

	revertErr := d.rollbackSwitched(ctx)
	if revertErr != nil {
		return fmt.Errorf("%w; %w: %w", cause, ErrRollbackIncomplete, revertErr)
	}

	return fmt.Errorf("%w; every switched server was rolled back", cause)
}

// rollbackSwitched puts every server that took the new release back on the
// release it ran before. A server with no previous release (first deploy)
// can't go back; that is reported, not hidden.
func (d *deployment) rollbackSwitched(ctx context.Context) error {
	var errs []error

	for _, node := range d.nodes {
		result := d.result(node)
		if !result.Activated {
			continue
		}

		if result.Previous == "" {
			errs = append(errs, fmt.Errorf("%s: %w", node.Name(), ErrNoPrevious))
			result.Error = ErrNoPrevious.Error()

			continue
		}

		d.logf("  %s: rolling back to %s", node.Name(), result.Previous)

		// A context of its own, so a deploy that ran out of time still
		// rolls back.
		rollbackCtx, cancel := recoveryContext(ctx, rollbackTimeout)
		err := node.RollbackTo(rollbackCtx, d.plan.App, result.Previous)

		cancel()

		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", node.Name(), err))
			result.Error = "rollback: " + err.Error()

			continue
		}

		result.Activated, result.RolledBack = false, true
	}

	return errors.Join(errs...)
}

// result is node's entry in the report. Names are unique (Inspect checks),
// and every node a deployment touches came from the report's own list.
func (d *deployment) result(node Node) *NodeResult {
	return &d.rep.Nodes[d.index[node.Name()]]
}

func (d *deployment) count(match func(*NodeResult) bool) int {
	total := 0

	for i := range d.rep.Nodes {
		if match(&d.rep.Nodes[i]) {
			total++
		}
	}

	return total
}

// finish derives Partial and every node's State from the flags.
func (r *Report) finish() {
	r.Partial = false

	for i := range r.Nodes {
		result := &r.Nodes[i]
		result.State = stateOf(result)

		if result.Skipped {
			r.Partial = true
		}
	}
}

func stateOf(result *NodeResult) string {
	switch {
	case result.Skipped:
		return StateSkipped
	case result.RolledBack:
		return StateRolledBack
	case result.Activated:
		return StateLive
	case result.Error != "":
		return StateFailed
	case result.Staged:
		return StateStaged
	default:
		return StateUnchanged
	}
}

// reachable is nodes minus the ones skipped as unreachable, in order.
func reachable(nodes []Node, rep *Report) []Node {
	out := make([]Node, 0, len(nodes))

	for i, node := range nodes {
		if !rep.Nodes[i].Skipped {
			out = append(out, node)
		}
	}

	return out
}

// forEach runs fn on every node in parallel and waits for all of them.
func forEach(nodes []Node, fn func(i int, node Node)) {
	var group sync.WaitGroup

	for i, node := range nodes {
		group.Go(func() { fn(i, node) })
	}

	group.Wait()
}

// failed reports whether any node recorded a failure. Failures are kept by
// node position, so messages list servers in config order whatever order
// the parallel calls finished in.
func failed(failures []error) bool {
	return slices.ContainsFunc(failures, func(f error) bool { return f != nil })
}

// joinFailures keeps the recorded failures in config order.
func joinFailures(failures []error) nodeErrors {
	return slices.DeleteFunc(slices.Clone(failures), func(f error) bool { return f == nil })
}

// nodeErrors is one phase's per-server errors. It prints as
// "web-01: ...; web-02: ..." and keeps every cause reachable with
// errors.Is, so a caller can tell a local SSH config error from a dead
// server.
type nodeErrors []error

func (f nodeErrors) Error() string {
	parts := make([]string, len(f))
	for i, err := range f {
		parts[i] = err.Error()
	}

	return strings.Join(parts, "; ")
}

func (f nodeErrors) Unwrap() []error { return f }

func names(nodes []Node) string {
	return strings.Join(nodeNames(nodes), ", ")
}

// nodeNames is the name of every node, in order.
func nodeNames(nodes []Node) []string {
	out := make([]string, len(nodes))
	for i, node := range nodes {
		out[i] = node.Name()
	}

	return out
}
