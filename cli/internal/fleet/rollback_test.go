package fleet

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func rollbackFleet(fakes ...*fakeNode) []RollbackNode {
	out := make([]RollbackNode, len(fakes))
	for i, f := range fakes {
		out[i] = f
	}

	return out
}

func oneStep() RollbackRequest {
	return RollbackRequest{App: "shop", Steps: 1, ToCommit: "", ToRelease: ""}
}

func TestRollbackEveryServerLandsOnTheSameRelease(t *testing.T) {
	t.Parallel()

	// web-03 joined later and never had 200, so "one step back" on it alone
	// would be 100. Following web-01's exact target keeps the fleet together.
	first := fakeWith("web-01", "300", "100", "200", "300")
	second := fakeWith("web-02", "300", "100", "200", "300")
	third := fakeWith("web-03", "300", "100", "300")

	rep, err := Rollback(context.Background(), rollbackFleet(first, second, third), oneStep())
	if err != nil {
		t.Fatal(err)
	}

	for _, f := range []*fakeNode{first, second, third} {
		if f.live != "200" {
			t.Errorf("%s live = %s, want 200", f.name, f.live)
		}
	}

	if len(third.rollbacks) != 1 || third.rollbacks[0] != "200" {
		t.Errorf("web-03 should be sent to the exact id 200, got %v", third.rollbacks)
	}

	if rep.ReleaseID != "200" || rep.Nodes[0].From != "300" || rep.Nodes[2].To != "200" {
		t.Errorf("report = %+v", rep)
	}
}

func TestRollbackRefusesAMixedFleet(t *testing.T) {
	t.Parallel()

	first, second := newFake("web-01", "300"), newFake("web-02", "200")

	_, err := Rollback(context.Background(), rollbackFleet(first, second), oneStep())
	if !errors.Is(err, ErrMixedReleases) || !strings.Contains(err.Error(), "web-01 on 300; web-02 on 200") {
		t.Fatalf("err = %v", err)
	}

	if len(first.rollbacks)+len(second.rollbacks) != 0 || first.live != "300" {
		t.Error("nothing should change on a mixed fleet")
	}
}

func TestRollbackToAnExactReleaseMendsAMixedFleet(t *testing.T) {
	t.Parallel()

	first, second := newFake("web-01", "300"), newFake("web-02", "100")
	req := oneStep()
	req.ToRelease = "100"

	rep, err := Rollback(context.Background(), rollbackFleet(first, second), req)
	if err != nil {
		t.Fatal(err)
	}

	if first.live != "100" || second.live != "100" || len(second.rollbacks) != 0 {
		t.Errorf("live = %s,%s; web-02 rollbacks = %v", first.live, second.live, second.rollbacks)
	}

	if rep.Nodes[1].To != "100" {
		t.Errorf("report = %+v", rep)
	}
}

func TestRollbackStopsAtTheFirstFailure(t *testing.T) {
	t.Parallel()

	first := fakeWith("web-01", "300", "200", "300")
	second := newFake("web-02", "300")
	second.failRevert = true
	third := newFake("web-03", "300")

	rep, err := Rollback(context.Background(), rollbackFleet(first, second, third), oneStep())
	if err == nil || !strings.HasPrefix(err.Error(), "web-02: ") {
		t.Fatalf("err = %v", err)
	}

	if third.live != "300" || len(third.rollbacks) != 0 {
		t.Error("web-03 must not be touched after web-02 failed")
	}

	if rep.Nodes[1].Error == "" || rep.Nodes[0].To != "200" {
		t.Errorf("report = %+v", rep)
	}
}

func TestRollbackCatchesADaemonThatIgnoredTheRelease(t *testing.T) {
	t.Parallel()

	first := fakeWith("web-01", "300", "200", "300")
	second := newFake("web-02", "300")
	second.ignoreExact = true

	_, err := Rollback(context.Background(), rollbackFleet(first, second), oneStep())
	if !errors.Is(err, ErrRollbackDidNotLand) {
		t.Fatalf("err = %v", err)
	}
}

func TestRollbackRefusals(t *testing.T) {
	t.Parallel()

	_, err := Rollback(context.Background(), nil, oneStep())
	if !errors.Is(err, ErrNoServers) {
		t.Errorf("empty fleet err = %v", err)
	}

	nothing := newFake("web-01", "")

	_, err = Rollback(context.Background(), rollbackFleet(nothing), oneStep())
	if !errors.Is(err, ErrNothingDeployed) {
		t.Errorf("nothing deployed err = %v", err)
	}

	dead := newFake("web-01", "300")
	dead.unreachable = true

	_, err = Rollback(context.Background(), rollbackFleet(dead), oneStep())
	if !errors.Is(err, ErrUnreachable) {
		t.Errorf("unreachable err = %v", err)
	}

	stuck := fakeWith("web-01", "300", "300")

	_, err = Rollback(context.Background(), rollbackFleet(stuck), oneStep())
	if !errors.Is(err, errNotEnough) {
		t.Errorf("no history err = %v", err)
	}
}
