package fleet

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
)

var (
	// ErrMixedReleases means the servers are not all on one release, so
	// "one step back" would mean different builds on different servers.
	ErrMixedReleases = errors.New("servers are on different releases")
	// ErrNothingDeployed means a server has no live release to roll back from.
	ErrNothingDeployed = errors.New("nothing is deployed")
	// ErrRollbackDidNotLand means a server reported success but is not on the
	// release it was sent to (an older daemon that ignores --toRelease).
	ErrRollbackDidNotLand = errors.New("rollback did not land on the requested release")
)

// RollbackNode is a Node that can also roll back by the daemon's own rules
// (N steps from the live release, or to a commit).
type RollbackNode interface {
	Node
	RollbackBy(ctx context.Context, app string, steps int, toCommit string) error
}

// RollbackRequest is what `rollback --all` asks for. ToRelease wins; then
// ToCommit; else Steps (<= 0 means 1).
type RollbackRequest struct {
	App       string
	Steps     int
	ToCommit  string
	ToRelease string
}

// RollbackResult is one server's part of a fleet rollback.
type RollbackResult struct {
	Server string `json:"server"`
	From   string `json:"from"`
	To     string `json:"to,omitempty"`
	Error  string `json:"error,omitempty"`
}

// RollbackReport is the outcome of a fleet rollback, servers in config order.
type RollbackReport struct {
	// ReleaseID is the release every server was sent to ("" if none was
	// resolved).
	ReleaseID string           `json:"release_id"`
	Nodes     []RollbackResult `json:"nodes"`
}

// Rollback moves every server back to the same earlier release.
//
// All servers must be on the same release first. If they aren't, "one step
// back" means different builds on different servers, and the safe move is
// for a person to pick: roll back with --server, or name the release with
// --release (which is allowed on a mixed fleet).
//
// The first server resolves the target with the daemon's usual rules (steps
// or commit, from its live release). Every other server is then sent to that
// exact release id, so a server with a different history can't drift.
//
// It goes one server at a time and stops at the first failure: servers
// already rolled back stay rolled back, and the report says which. After each
// server it reads the live release back, so a daemon that silently ignored
// the request is caught.
func Rollback(ctx context.Context, nodes []RollbackNode, req RollbackRequest) (RollbackReport, error) {
	rep := RollbackReport{ReleaseID: req.ToRelease, Nodes: make([]RollbackResult, len(nodes))}
	if len(nodes) == 0 {
		return rep, ErrNoServers
	}

	err := readLive(ctx, nodes, req, &rep)
	if err != nil {
		return rep, err
	}

	for i, node := range nodes {
		err = rollbackOne(ctx, node, req, &rep, i)
		if err != nil {
			rep.Nodes[i].Error = err.Error()

			return rep, fmt.Errorf("%s: %w (servers before it were rolled back; servers after it were not touched)",
				node.Name(), err)
		}
	}

	return rep, nil
}

// readLive fills each server's From and refuses a fleet it can't safely move.
// Every server is read, so the report covers all of them even when some
// fail; the error names each one that did.
func readLive(ctx context.Context, nodes []RollbackNode, req RollbackRequest, rep *RollbackReport) error {
	byRelease := map[string][]string{}

	var errs []error

	for idx, node := range nodes {
		result := &rep.Nodes[idx]
		*result = RollbackResult{Server: node.Name(), From: "", To: "", Error: ""}

		live, err := node.ActiveRelease(ctx, req.App)
		switch {
		case err != nil:
			result.Error = err.Error()
			errs = append(errs, fmt.Errorf("%s: could not read the live release: %w", node.Name(), err))
		case live == "" && req.ToRelease == "":
			result.Error = ErrNothingDeployed.Error()
			errs = append(errs, fmt.Errorf("%s: %w", node.Name(), ErrNothingDeployed))
		default:
			result.From = live
			byRelease[live] = append(byRelease[live], node.Name())
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("%w; nothing was changed", errors.Join(errs...))
	}

	if len(byRelease) > 1 && req.ToRelease == "" {
		parts := make([]string, 0, len(byRelease))
		for release, servers := range byRelease {
			parts = append(parts, fmt.Sprintf("%s on %s", strings.Join(servers, ","), release))
		}

		slices.Sort(parts)

		return fmt.Errorf("%w (%s); roll back one server at a time with --server, "+
			"or send them all to one release with --release <id>; nothing was changed",
			ErrMixedReleases, strings.Join(parts, "; "))
	}

	return nil
}

// rollbackOne moves nodes[i] and records where it landed.
func rollbackOne(ctx context.Context, node RollbackNode, req RollbackRequest, rep *RollbackReport, i int) error {
	result := &rep.Nodes[i]
	if rep.ReleaseID == "" {
		// First server: let the daemon resolve steps or commit.
		err := node.RollbackBy(ctx, req.App, req.Steps, req.ToCommit)
		if err != nil {
			return fmt.Errorf("roll back: %w", err)
		}

		landed, err := node.ActiveRelease(ctx, req.App)
		if err != nil {
			return fmt.Errorf("read the live release after rolling back: %w", err)
		}

		if landed == result.From {
			return fmt.Errorf("%w: still on %s", ErrRollbackDidNotLand, landed)
		}

		rep.ReleaseID, result.To = landed, landed

		return nil
	}

	if result.From == rep.ReleaseID {
		result.To = rep.ReleaseID // already there (a --release on a mixed fleet).

		return nil
	}

	err := node.RollbackTo(ctx, req.App, rep.ReleaseID)
	if err != nil {
		return fmt.Errorf("roll back to %s: %w", rep.ReleaseID, err)
	}

	landed, err := node.ActiveRelease(ctx, req.App)
	if err != nil {
		return fmt.Errorf("read the live release after rolling back: %w", err)
	}

	if landed != rep.ReleaseID {
		return fmt.Errorf("%w: on %s, want %s", ErrRollbackDidNotLand, landed, rep.ReleaseID)
	}

	result.To = landed

	return nil
}
