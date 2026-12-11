package fleet

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"
)

// deadlineNode is a server reached over a connection that honors the
// caller's context, as SSH does: once ctx is done, every call fails.
type deadlineNode struct {
	*fakeNode

	// finishThenExpire: Activate completes on the server, then the deploy's
	// budget runs out before the CLI hears back.
	finishThenExpire bool
	expire           context.CancelFunc
}

func (n *deadlineNode) ActiveRelease(ctx context.Context, app string) (string, error) {
	if ctx.Err() != nil {
		return "", fmt.Errorf("read live release: %w", ctx.Err())
	}

	return n.fakeNode.ActiveRelease(ctx, app)
}

func (n *deadlineNode) Activate(ctx context.Context, app, releaseID string) error {
	if ctx.Err() != nil {
		return fmt.Errorf("activate: %w", ctx.Err())
	}

	err := n.fakeNode.Activate(ctx, app, releaseID)
	if err != nil || !n.finishThenExpire {
		return err
	}

	n.expire()

	return fmt.Errorf("activate: %w", context.DeadlineExceeded)
}

func (n *deadlineNode) RollbackTo(ctx context.Context, app, releaseID string) error {
	if ctx.Err() != nil {
		return fmt.Errorf("rollback: %w", ctx.Err())
	}

	return n.fakeNode.RollbackTo(ctx, app, releaseID)
}

// TestDeployThatRunsOutOfTimeStillRollsBack is finding 2: web-02's daemon
// finishes the switch just as the deploy's budget runs out. The rollback
// used to run under the expired context, so nothing went back, and web-02
// (no load balancer) was reported failed without asking, left on the new
// release.
func TestDeployThatRunsOutOfTimeStillRollsBack(t *testing.T) {
	t.Parallel()

	ctx, expire := context.WithCancel(context.Background())
	defer expire()

	fakes := three()
	nodes := make([]Node, len(fakes))

	for i, fake := range fakes {
		nodes[i] = &deadlineNode{fakeNode: fake, finishThenExpire: i == 1, expire: expire}
	}

	plan := testPlan()
	rep := NewReport(nodes, plan)

	err := Deploy(ctx, nodes, plan, rep, nil)
	if !errors.Is(err, ErrActivate) || errors.Is(err, ErrRollbackIncomplete) {
		t.Fatalf("Deploy = %v, want an activation failure with a complete rollback", err)
	}

	if got := lives(fakes); got != "100-old,100-old,100-old" {
		t.Errorf("lives = %s, want every server back on 100-old", got)
	}

	if got := states(rep); got != "rolled_back,rolled_back,staged" {
		t.Errorf("states = %s", got)
	}
}

// Without a load balancer, an ordinary failed gate is not re-read: the
// daemon restored the previous release itself.
func TestFailedGateIsNotReadBackWithoutALoadBalancer(t *testing.T) {
	t.Parallel()

	fakes := three()
	fakes[0].failActive = true

	result := runDeploy(t, fakes, testPlan())
	if !errors.Is(result.err, ErrActivate) {
		t.Fatalf("Deploy = %v", result.err)
	}

	if result.rep.Nodes[0].Activated || len(fakes[0].rollbacks) != 0 {
		t.Errorf("web-01 = %+v, rollbacks %v", result.rep.Nodes[0], fakes[0].rollbacks)
	}
}

func TestRecoveryContextOutlivesTheDeploy(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	recovery, done := recoveryContext(ctx, time.Minute)
	defer done()

	if recovery.Err() != nil {
		t.Fatalf("recovery context is already done: %v", recovery.Err())
	}

	if _, ok := recovery.Deadline(); !ok {
		t.Error("recovery context has no deadline of its own")
	}
}

// TestDeployLeavesAManuallyDrainedServerOut is finding 5: web-02 was drained
// by hand before the deploy. The deploy still switches it, but must not put
// it back into rotation, and says so in the report.
func TestDeployLeavesAManuallyDrainedServerOut(t *testing.T) {
	t.Parallel()

	fakes := three()
	balancer := newLB()
	balancer.out["web-02"] = true

	var (
		waits []time.Duration
		lines []string
	)

	plan := lbPlan(balancer, 1, &waits)
	rep := NewReport(asNodes(fakes), plan)

	err := Deploy(context.Background(), asNodes(fakes), plan, rep, func(format string, args ...any) {
		lines = append(lines, fmt.Sprintf(format, args...))
	})
	if err != nil {
		t.Fatal(err)
	}

	if got := balancer.drainedNow(); !slices.Equal(got, []string{"web-02"}) {
		t.Errorf("out of rotation after the deploy = %v, want [web-02]", got)
	}

	if got := lives(fakes); got != "200-new,200-new,200-new" {
		t.Errorf("lives = %s", got)
	}

	web02 := rep.Nodes[1]
	if web02.Drained || !web02.ManuallyDrained {
		t.Errorf("web-02 report = %+v, want manually_drained and not drained", web02)
	}

	if len(waits) != 2 {
		t.Errorf("drain waits = %v, want one per server this run drained", waits)
	}

	if !slices.ContainsFunc(lines, func(line string) bool {
		return line == "  web-02: already out of rotation (drained by hand); it stays out after the switch, "+
			"run `nextdeploy undrain web-02` to put it back"
	}) {
		t.Errorf("log does not name the manually drained server: %q", lines)
	}
}

// A server drained by hand doesn't count as serving: a batch of the other
// two would leave nobody in rotation.
func TestDrainBatchCountsServersInRotationOnly(t *testing.T) {
	t.Parallel()

	fakes := three()
	balancer := newLB()
	balancer.out["web-03"] = true

	var waits []time.Duration

	plan := lbPlan(balancer, 2, &waits)

	err := Deploy(context.Background(), asNodes(fakes), plan, NewReport(asNodes(fakes), plan), nil)
	if !errors.Is(err, ErrBatchDrainsEverything) {
		t.Fatalf("err = %v", err)
	}

	if len(fakes[0].staged) != 0 {
		t.Error("nothing may be staged once the batch is refused")
	}
}

func TestCheckDrainableReadFailureAndEmptyRotation(t *testing.T) {
	t.Parallel()

	balancer := newLB()
	balancer.failRead = true

	var waits []time.Duration

	plan := lbPlan(balancer, 1, &waits)

	err := CheckDrainable(context.Background(), plan, []string{"web-01", "web-02"})
	if !errors.Is(err, errLBDown) {
		t.Errorf("read failure: %v", err)
	}

	balancer.failRead = false
	balancer.out = map[string]bool{"web-01": true, "web-02": true, "web-03": true}

	err = CheckDrainable(context.Background(), plan, []string{"web-01", "web-02"})
	if err != nil {
		t.Errorf("nothing in rotation: %v", err)
	}
}
