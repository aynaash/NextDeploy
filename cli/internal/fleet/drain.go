package fleet

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
)

var (
	// ErrBatchDrainsEverything means batch_size would take every reachable
	// server out of the load balancer at once.
	ErrBatchDrainsEverything = errors.New("batch would take every server out of the load balancer at once; " +
		"use a smaller deployment.batch_size")
	// ErrUndrain means a server could not be put back into the load
	// balancer; it is out of rotation until `nextdeploy undrain`.
	ErrUndrain = errors.New("could not put the server back into the load balancer")
)

// Traffic is the load balancer, as the orchestrator sees it.
type Traffic interface {
	// Drain takes the server out of rotation. wasIn reports whether it was
	// in rotation before: false means an operator had already drained it,
	// and the deploy must leave it out afterwards.
	Drain(ctx context.Context, server string) (wasIn bool, err error)
	// Undrain puts it back.
	Undrain(ctx context.Context, server string) error
	// InRotation lists the servers the load balancer sends traffic to.
	InRotation(ctx context.Context) ([]string, error)
}

// Sleep waits d or until ctx is done.
type Sleep func(ctx context.Context, d time.Duration) error

// sleepContext is the real Sleep.
func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return fmt.Errorf("drain wait: %w", ctx.Err())
	case <-timer.C:
		return nil
	}
}

// CheckDrainable refuses a batch that could take every serving server out
// of the load balancer at once. A serving server is reachable and in
// rotation: one an operator drained by hand is already out, and one that
// doesn't answer can't take traffic, so neither counts. Deploy runs it
// before staging; `ship --all` also runs it before the build.
// A fleet of one reachable server can't be drained at all (the load
// balancer would have nowhere to send traffic); it deploys without
// draining, as a single server always does.
func CheckDrainable(ctx context.Context, plan *Plan, reachable []string) error {
	if plan.Traffic == nil || len(reachable) <= 1 {
		return nil
	}

	enabled, err := plan.Traffic.InRotation(ctx)
	if err != nil {
		return fmt.Errorf("read the load balancer pool: %w", err)
	}

	serving := slices.DeleteFunc(slices.Clone(reachable), func(server string) bool {
		return !slices.Contains(enabled, server)
	})
	if len(serving) == 0 {
		return nil // nothing reachable is in rotation: no drain changes anything.
	}

	if batch := batchSize(plan); batch >= len(serving) {
		return fmt.Errorf("%w (batch_size %d, %d reachable servers, %d of them in rotation: %s)",
			ErrBatchDrainsEverything, batch, len(reachable), len(serving), strings.Join(serving, ", "))
	}

	return nil
}

// drainer wraps activation in drain → wait → activate → undrain.
//
// Traffic calls are serialized: a drain is a read-modify-write of one shared
// pool, and two servers of a batch draining at once would each write back
// the other's old state.
type drainer struct {
	traffic Traffic
	wait    time.Duration
	sleep   Sleep
	logf    Logf
	lock    sync.Mutex
}

// newDrainer returns nil when there is nothing to drain: no load balancer,
// or a single reachable server.
func newDrainer(plan *Plan, targets int, logf Logf) *drainer {
	if plan.Traffic == nil || targets <= 1 {
		return nil
	}

	sleep := plan.Sleep
	if sleep == nil {
		sleep = sleepContext
	}

	return &drainer{traffic: plan.Traffic, wait: plan.DrainWait, sleep: sleep, logf: logf, lock: sync.Mutex{}}
}

func (d *drainer) call(ctx context.Context, fn func(context.Context, string) error, server string) error {
	d.lock.Lock()
	defer d.lock.Unlock()

	return fn(ctx, server)
}

// drainOutcome is what drain did to one server.
type drainOutcome struct {
	// drained: this run took the server out and owes it an undrain.
	drained bool
	// alreadyOut: an operator had drained it; it stays out.
	alreadyOut bool
}

// activate drains node, waits for in-flight requests, activates and puts the
// node back. The node goes back even when activation fails: the daemon has
// restored its previous, healthy release, and leaving it out would shrink
// the fleet for nothing. An undrain failure is an error of its own. A node
// that was already out of rotation (drained by hand) is activated without
// waiting and left out: only the operator puts it back.
func (d *drainer) activate(ctx context.Context, node Node, activate func() error) (drainOutcome, error) {
	d.lock.Lock()
	wasIn, err := d.traffic.Drain(ctx, node.Name())
	d.lock.Unlock()

	if err != nil {
		return drainOutcome{drained: false, alreadyOut: false}, fmt.Errorf("take out of the load balancer: %w", err)
	}

	if !wasIn {
		d.logf("  %s: already out of rotation (drained by hand); it stays out after the switch, "+
			"run `nextdeploy undrain %s` to put it back", node.Name(), node.Name())

		return drainOutcome{drained: false, alreadyOut: true}, activate()
	}

	d.logf("  %s: out of rotation, waiting %s for requests to finish", node.Name(), d.wait)

	err = d.sleep(ctx, d.wait)
	if err == nil {
		err = activate()
	}

	drained := drainOutcome{drained: true, alreadyOut: false}

	undrainErr := d.call(context.WithoutCancel(ctx), d.traffic.Undrain, node.Name())
	if undrainErr != nil {
		undrainErr = fmt.Errorf("%w (run `nextdeploy undrain %s`): %w", ErrUndrain, node.Name(), undrainErr)

		return drained, errors.Join(err, undrainErr)
	}

	return drained, err
}
