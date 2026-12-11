package fleet

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

var errLBDown = errors.New("cloudflare: 503")

// fakeLB is a load balancer pool in memory. It records every call and the
// most drain calls ever running at once.
type fakeLB struct {
	mu          sync.Mutex
	pool        []string // every origin, in pool order.
	out         map[string]bool
	events      []string
	inFlight    int
	maxInFlight int
	failDrain   bool
	failUndrain bool
	failRead    bool
}

func newLB() *fakeLB {
	return &fakeLB{
		mu: sync.Mutex{}, pool: []string{"web-01", "web-02", "web-03"}, out: map[string]bool{},
		events: nil, inFlight: 0, maxInFlight: 0, failDrain: false, failUndrain: false, failRead: false,
	}
}

func (f *fakeLB) Drain(_ context.Context, server string) (bool, error) {
	f.enter()

	f.mu.Lock()
	defer f.mu.Unlock()

	if f.failDrain {
		return true, errLBDown
	}

	if f.out[server] {
		return false, nil // already out: nothing changes.
	}

	f.out[server] = true
	f.events = append(f.events, "drain "+server)

	return true, nil
}

func (f *fakeLB) InRotation(context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.failRead {
		return nil, errLBDown
	}

	serving := make([]string, 0, len(f.pool))

	for _, server := range f.pool {
		if !f.out[server] {
			serving = append(serving, server)
		}
	}

	return serving, nil
}

func (f *fakeLB) Undrain(_ context.Context, server string) error {
	f.enter()

	f.mu.Lock()
	defer f.mu.Unlock()

	if f.failUndrain {
		return errLBDown
	}

	delete(f.out, server)
	f.events = append(f.events, "undrain "+server)

	return nil
}

func (f *fakeLB) enter() {
	f.mu.Lock()
	f.inFlight++
	f.maxInFlight = max(f.maxInFlight, f.inFlight)
	f.mu.Unlock()

	// Hold the call open so an unserialized caller would overlap.
	time.Sleep(5 * time.Millisecond)

	f.mu.Lock()
	f.inFlight--
	f.mu.Unlock()
}

func (f *fakeLB) drainedNow() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	out := make([]string, 0, len(f.out))
	for server := range f.out {
		out = append(out, server)
	}

	slices.Sort(out)

	return out
}

// lbPlan drains through balancer and records each wait instead of sleeping.
func lbPlan(balancer *fakeLB, batch int, waits *[]time.Duration) *Plan {
	plan := testPlan()
	plan.BatchSize = batch
	plan.Traffic = balancer
	plan.DrainWait = 10 * time.Second

	var lock sync.Mutex

	plan.Sleep = func(_ context.Context, d time.Duration) error {
		lock.Lock()
		defer lock.Unlock()

		*waits = append(*waits, d)

		return nil
	}

	return plan
}

func TestDrainEachServerLeavesAndReturns(t *testing.T) {
	fakes := three()
	balancer := newLB()

	var waits []time.Duration

	rep := NewReport(asNodes(fakes), lbPlan(balancer, 1, &waits))

	err := Deploy(context.Background(), asNodes(fakes), lbPlan(balancer, 1, &waits), rep, nil)
	if err != nil {
		t.Fatal(err)
	}

	want := "drain web-01,undrain web-01,drain web-02,undrain web-02,drain web-03,undrain web-03"

	got := strings.Join(balancer.events, ",")
	if got != want {
		t.Errorf("events = %s", got)
	}

	if len(waits) != 3 || waits[0] != 10*time.Second {
		t.Errorf("waits = %v", waits)
	}

	if lives(fakes) != "200-new,200-new,200-new" || len(balancer.drainedNow()) != 0 {
		t.Errorf("lives %s, drained %v", lives(fakes), balancer.drainedNow())
	}
}

// Drain is a read-modify-write of one pool: two servers of a batch must not
// call it at once.
func TestDrainCallsAreSerializedInABatch(t *testing.T) {
	fakes := []*fakeNode{
		newFake("web-01", "100-old"), newFake("web-02", "100-old"),
		newFake("web-03", "100-old"), newFake("web-04", "100-old"),
	}
	balancer := newLB()
	balancer.pool = append(balancer.pool, "web-04")

	var waits []time.Duration

	plan := lbPlan(balancer, 3, &waits)

	err := Deploy(context.Background(), asNodes(fakes), plan, NewReport(asNodes(fakes), plan), nil)
	if err != nil {
		t.Fatal(err)
	}

	if balancer.maxInFlight != 1 {
		t.Errorf("max load balancer calls at once = %d, want 1", balancer.maxInFlight)
	}

	if len(balancer.events) != 8 || len(balancer.drainedNow()) != 0 {
		t.Errorf("events %v, drained %v", balancer.events, balancer.drainedNow())
	}
}

func TestDrainFailedActivationStillPutsTheServerBack(t *testing.T) {
	fakes := three()
	fakes[1].failActive = true
	balancer := newLB()

	var waits []time.Duration

	plan := lbPlan(balancer, 1, &waits)
	rep := NewReport(asNodes(fakes), plan)

	err := Deploy(context.Background(), asNodes(fakes), plan, rep, nil)
	if !errors.Is(err, ErrActivate) || !strings.Contains(err.Error(), errHealthGate.Error()) {
		t.Fatalf("err = %v", err)
	}

	d := balancer.drainedNow()
	if len(d) != 0 {
		t.Errorf("web-02 runs its old release again and must be back in rotation; drained: %v", d)
	}

	if lives(fakes) != "100-old,100-old,100-old" {
		t.Errorf("lives = %s", lives(fakes))
	}
}

func TestDrainBatchOfEveryServerIsRefused(t *testing.T) {
	fakes := three()
	balancer := newLB()

	var waits []time.Duration

	plan := lbPlan(balancer, 3, &waits)
	rep := NewReport(asNodes(fakes), plan)

	err := Deploy(context.Background(), asNodes(fakes), plan, rep, nil)
	if !errors.Is(err, ErrBatchDrainsEverything) || !strings.Contains(err.Error(), "3 reachable") {
		t.Fatalf("err = %v", err)
	}

	if len(fakes[0].staged) != 0 || len(fakes[0].activations) != 0 || len(balancer.events) != 0 {
		t.Error("nothing may be staged, switched or drained")
	}

	if rep.FailedPhase != PhaseActivate {
		t.Errorf("failed phase = %q", rep.FailedPhase)
	}
}

// Unreachable servers skipped with --allow-partial don't count: draining the
// two reachable ones at once would empty the pool.
func TestDrainBatchCountsReachableServersOnly(t *testing.T) {
	fakes := three()
	fakes[2].unreachable = true
	balancer := newLB()

	var waits []time.Duration

	plan := lbPlan(balancer, 2, &waits)
	plan.AllowPartial = true

	err := Deploy(context.Background(), asNodes(fakes), plan, NewReport(asNodes(fakes), plan), nil)
	if !errors.Is(err, ErrBatchDrainsEverything) {
		t.Fatalf("err = %v", err)
	}
}

// One server behind the load balancer can't be drained; it deploys like a
// single server does.
func TestDrainSkippedForASingleServer(t *testing.T) {
	fakes := []*fakeNode{newFake("web-01", "100-old")}
	balancer := newLB()

	var waits []time.Duration

	plan := lbPlan(balancer, 1, &waits)

	err := Deploy(context.Background(), asNodes(fakes), plan, NewReport(asNodes(fakes), plan), nil)
	if err != nil || len(balancer.events) != 0 || fakes[0].live != "200-new" {
		t.Fatalf("err %v, events %v, live %s", err, balancer.events, fakes[0].live)
	}
}

func TestDrainUndrainFailureIsAnErrorAndRollsBack(t *testing.T) {
	fakes := three()
	balancer := newLB()
	balancer.failUndrain = true

	var waits []time.Duration

	plan := lbPlan(balancer, 1, &waits)
	rep := NewReport(asNodes(fakes), plan)

	err := Deploy(context.Background(), asNodes(fakes), plan, rep, nil)
	if !errors.Is(err, ErrActivate) || !strings.Contains(err.Error(), ErrUndrain.Error()) ||
		!strings.Contains(err.Error(), "nextdeploy undrain web-01") {
		t.Fatalf("err = %v", err)
	}

	// web-01 switched before the undrain failed: the fleet rollback covers it.
	if fakes[0].live != "100-old" || !rep.Nodes[0].RolledBack {
		t.Errorf("web-01 live = %s, report %+v", fakes[0].live, rep.Nodes[0])
	}

	if len(fakes[1].activations) != 0 {
		t.Error("the deploy must stop after the failed batch")
	}
}

func TestDrainFailureLeavesTheServerAlone(t *testing.T) {
	fakes := three()
	balancer := newLB()
	balancer.failDrain = true

	var waits []time.Duration

	plan := lbPlan(balancer, 1, &waits)

	err := Deploy(context.Background(), asNodes(fakes), plan, NewReport(asNodes(fakes), plan), nil)
	if !errors.Is(err, ErrActivate) || !strings.Contains(err.Error(), "take out of the load balancer: cloudflare: 503") {
		t.Fatalf("err = %v", err)
	}

	if len(fakes[0].activations) != 0 || len(waits) != 0 {
		t.Error("a server that could not be drained must not switch")
	}
}

func TestDrainWaitIsCancellable(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := sleepContext(ctx, time.Hour)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}

	err = sleepContext(context.Background(), time.Millisecond)
	if err != nil {
		t.Errorf("err = %v", err)
	}
}

// A canceled deploy still puts the drained server back.
func TestDrainCanceledWaitUndrains(t *testing.T) {
	fakes := three()
	balancer := newLB()

	plan := testPlan()
	plan.BatchSize = 1
	plan.Traffic = balancer
	plan.DrainWait = time.Hour

	ctx, cancel := context.WithCancel(context.Background())
	plan.Sleep = func(ctx context.Context, d time.Duration) error {
		cancel()

		return sleepContext(ctx, d)
	}

	err := Deploy(ctx, asNodes(fakes), plan, NewReport(asNodes(fakes), plan), nil)
	if !errors.Is(err, ErrActivate) || !strings.Contains(err.Error(), "drain wait: context canceled") {
		t.Fatalf("err = %v", err)
	}

	if len(balancer.drainedNow()) != 0 || len(fakes[0].activations) != 0 {
		t.Errorf("drained %v, activations %v", balancer.drainedNow(), fakes[0].activations)
	}
}
