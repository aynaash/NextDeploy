package daemon

import (
	"strings"
	"sync/atomic"
	"testing"
)

// countCaddyHolds counts every take of sbx's host-wide Caddy lock.
func countCaddyHolds(sbx *sandbox) *atomic.Int32 {
	var holds atomic.Int32

	sbx.ch.caddyManager.onLockTaken = func() { holds.Add(1) }

	return &holds
}

// routedActivation is a sandbox activation of r1 over a live r0, with fake
// caddy and systemctl that fail `caddy validate` only for failValidate.
func routedActivation(t *testing.T, failValidate string) (*sandbox, *releaseActivation) {
	t.Helper()

	installFlowCaddyTools(t, failValidate, 0)

	sbx := newSandbox(t)
	linkCurrent(t, sbx.newRelease(t, "r0", nil))

	act := sbx.activation(sbx.newRelease(t, "r1", nil))
	act.port = 4000

	return sbx, act
}

// Regression: routeCaddyToCandidate took the host Caddy lock once per step
// (main Caddyfile, fragment, validate, reload), so a `caddy-ban reload` could
// reload Caddy between the fragment commit and the validation of the whole
// config. The whole step now runs under one hold.
func TestRouteCaddyToCandidateHoldsTheCaddyLockOnce(t *testing.T) {
	sbx, act := routedActivation(t, "")
	holds := countCaddyHolds(sbx)

	err := act.routeCaddyToCandidate()
	if err != nil {
		t.Fatal(err)
	}

	if got := holds.Load(); got != 1 {
		t.Errorf("routeCaddyToCandidate took the Caddy lock %d times, want 1", got)
	}
}

// rollbackCaddy restores the main Caddyfile, the token and the fragment, then
// validates and reloads: one hold for all of it.
func TestRollbackCaddyHoldsTheCaddyLockOnce(t *testing.T) {
	sbx, act := routedActivation(t, "")

	err := act.routeCaddyToCandidate()
	if err != nil {
		t.Fatal(err)
	}

	holds := countCaddyHolds(sbx)

	err = act.rollbackCaddy()
	if err != nil {
		t.Fatal(err)
	}

	if got := holds.Load(); got != 1 {
		t.Errorf("rollbackCaddy took the Caddy lock %d times, want 1", got)
	}
}

// A validation failure inside the held region rolls back through the same
// hold: abortCaddy must not wait for the lock its own activation holds.
func TestRouteCaddyToCandidateRollsBackUnderItsOwnHold(t *testing.T) {
	sbx, act := routedActivation(t, "")
	installFlowCaddyTools(t, sbx.ch.caddyManager.mainCaddyfilePath(), 0)

	holds := countCaddyHolds(sbx)

	err := act.routeCaddyToCandidate()
	if err == nil || !strings.Contains(err.Error(), "Caddy validation failed") {
		t.Fatalf("err = %v, want the validation failure", err)
	}

	if got := holds.Load(); got != 1 {
		t.Errorf("a failed route took the Caddy lock %d times, want 1", got)
	}

	if act.fragmentChanged {
		t.Error("fragmentChanged still set after the in-hold rollback")
	}
}

// The held view shares the superseded record with its manager and never
// takes the lock itself; the manager outside the view still does.
func TestWithCaddyLockHeldIsTheOnlyHold(t *testing.T) {
	manager := newCaddyManagerForTest(t)

	var holds atomic.Int32

	manager.onLockTaken = func() { holds.Add(1) }

	err := manager.WithCaddyLockHeld(func(held *CaddyManager) error {
		held.recordSuperseded("app", []supersededFragment{{app: "other", content: []byte("x")}})

		return held.WithCaddyLockHeld(func(again *CaddyManager) error {
			return again.withCaddyLock(func() error { return nil })
		})
	})
	if err != nil {
		t.Fatal(err)
	}

	if got := holds.Load(); got != 1 {
		t.Errorf("lock taken %d times, want 1", got)
	}

	if !manager.hasSuperseded("app") {
		t.Error("the view's superseded record is not the manager's")
	}

	err = manager.withCaddyLock(func() error { return nil })
	if err != nil || holds.Load() != 2 {
		t.Errorf("manager outside the view: err %v, holds %d, want a second hold", err, holds.Load())
	}
}
