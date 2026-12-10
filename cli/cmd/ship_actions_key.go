package cmd

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/aynaash/nextdeploy/v2/cli/internal/buildflow"
	"github.com/aynaash/nextdeploy/v2/cli/internal/fleet"
	"github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/sensitive"
)

// Why every VPS build pins the Server Actions key:
//
// `next build` derives each Server Action's ID from an encryption key. With
// no NEXT_SERVER_ACTIONS_ENCRYPTION_KEY it generates a random one (cached in
// .next for 14 days, so a fresh checkout or CI runner gets a new one). Every
// deploy then renames every action, and each tab opened before the deploy
// gets `x-nextjs-action-not-found` on its next form submit, even on one
// server. With the same key, two builds of the same code give the same IDs.
//
// The key lives where the build can always find it: as the app's secret on
// its servers, next to the other runtime secrets. Any machine that can ship
// can read it, nothing goes in the repository, and the running app gets the
// same value as the build. An explicit environment variable wins.

const (
	// actionsKeyBytes is the generated key's size: AES-256.
	actionsKeyBytes = 32

	// actionsKeyFromEnv, actionsKeyFromServer, actionsKeyGenerated and
	// actionsKeyNone are the report's actions_key values.
	actionsKeyFromEnv    = "env"
	actionsKeyFromServer = "server"
	actionsKeyGenerated  = "generated"
	actionsKeyNone       = "none"
)

// errActionsKeysDiffer refuses servers that hold different keys: picking one
// breaks the forms rendered by the others.
var errActionsKeysDiffer = errors.New("the servers hold different " + fleet.ActionsKeyEnv + " values")

// actionsKeyRead is what one server holds.
type actionsKeyRead struct {
	server  string
	value   string
	present bool
	err     error
}

// actionsKeyPlan is what pinActionsKey does: build with value (empty: no
// pin) and store it on writeTo first.
type actionsKeyPlan struct {
	value   string
	source  string
	writeTo []string
	// warning, when set, says why the build is not pinned (or not on every
	// server).
	warning string
}

// planActionsKey decides from what the servers hold. It never picks between
// two different keys, and it only generates one when every server answered
// and may have it written (generate is false for `--server` on a
// multi-server config, where the other servers would need the same value).
func planActionsKey(reads []actionsKeyRead, generate bool, random io.Reader) (actionsKeyPlan, error) {
	tally := tallyActionsKeys(reads)

	plan := actionsKeyPlan{value: "", source: actionsKeyNone, writeTo: nil, warning: ""}
	if len(tally.failed) > 0 {
		plan.warning = "could not read the key on " + strings.Join(tally.failed, "; ")
	}

	missing := tally.missing

	switch {
	case len(tally.values) > 1:
		return plan, errActionsKeysDiffer
	case len(tally.values) == 1:
		plan.value, plan.source, plan.writeTo = tally.values[0], actionsKeyFromServer, missing

		return plan, nil
	case len(tally.failed) > 0:
		return plan, nil
	case !generate:
		plan.warning = "no key on this server, and it is one of several: run `nextdeploy ship --all` once " +
			"(it pins one key on every server), or `nextdeploy secrets set --all " + fleet.ActionsKeyEnv + "=...`"

		return plan, nil
	}

	value, err := newActionsKey(random)
	if err != nil {
		return plan, err
	}

	plan.value, plan.source, plan.writeTo = value, actionsKeyGenerated, missing

	return plan, nil
}

// actionsKeyTally sorts the servers' answers: the distinct values held, the
// servers without a key, and the ones that could not say.
type actionsKeyTally struct {
	values  []string
	missing []string
	failed  []string
}

func tallyActionsKeys(reads []actionsKeyRead) actionsKeyTally {
	var tally actionsKeyTally

	for _, read := range reads {
		switch {
		case read.err != nil:
			tally.failed = append(tally.failed, fmt.Sprintf("%s: %v", read.server, read.err))
		case read.present:
			if !slices.Contains(tally.values, read.value) {
				tally.values = append(tally.values, read.value)
			}
		default:
			tally.missing = append(tally.missing, read.server)
		}
	}

	return tally
}

// newActionsKey is a fresh base64 AES-256 key.
func newActionsKey(random io.Reader) (string, error) {
	raw := make([]byte, actionsKeyBytes)

	_, err := io.ReadFull(random, raw)
	if err != nil {
		return "", fmt.Errorf("generate a Server Actions key: %w", err)
	}

	return base64.StdEncoding.EncodeToString(raw), nil
}

// pinActionsKey runs before a VPS build. It finds the app's Server Actions
// key (the environment, else the servers' secret, else a new one it stores
// on the servers) and exports it, so `next build` and every child process
// use it. A key it can't read or store never fails the ship by itself: the
// build then makes its own key, and the ship says so.
func (r *shipRun) pinActionsKey(ctx context.Context, cfg *config.NextDeployConfig) error {
	if !strings.EqualFold(cfg.ResolveTargetType(""), targetVPS) {
		return nil
	}

	if value := os.Getenv(fleet.ActionsKeyEnv); value != "" {
		err := fleet.ValidateActionsKey(value)
		if err != nil {
			return r.failf("config", "%s in the environment: %v", fleet.ActionsKeyEnv, err)
		}

		sensitive.Register(value)

		r.rep.ActionsKey = actionsKeyFromEnv
		r.log.Info("Server Actions key: %s from the environment", fleet.ActionsKeyEnv)

		return nil
	}

	nodes, err := r.actionsKeyNodes(cfg)
	if err != nil {
		return err
	}
	defer closeNodes(nodes)

	generate := r.opts.all || len(cfg.Servers) <= 1

	plan, err := planActionsKey(readActionsKeys(ctx, nodes), generate, rand.Reader)
	if err != nil {
		return r.failf("config", "%v: a form rendered by one server would fail when it is posted to another. "+
			"Set one value on every server with `nextdeploy secrets set --all %s=<one value>` and ship again",
			err, fleet.ActionsKeyEnv)
	}

	return r.applyActionsKey(ctx, nodes, &plan)
}

// actionsKeyNodes are the servers this ship goes to: every server with --all
// (minus those --allow-partial skipped), otherwise the chosen one.
func (r *shipRun) actionsKeyNodes(cfg *config.NextDeployConfig) ([]*sshNode, error) {
	deps := defaultRemoteCommandDeps()
	deps.openSSH = r.fleetOpener()

	nodes, err := fleetNodes(cfg, deps, config.ServerSelection{Name: r.opts.server, All: r.opts.all})
	if err != nil {
		return nil, r.failf("config", "%v", err)
	}

	if r.rep.Fleet == nil {
		return nodes, nil
	}

	var skipped []string

	for _, node := range r.rep.Fleet.Nodes {
		if node.Skipped {
			skipped = append(skipped, node.Server)
		}
	}

	return slices.DeleteFunc(nodes, func(node *sshNode) bool { return slices.Contains(skipped, node.name) }), nil
}

// readActionsKeys asks every node for the key, in order.
func readActionsKeys(ctx context.Context, nodes []*sshNode) []actionsKeyRead {
	reads := make([]actionsKeyRead, len(nodes))
	for i, node := range nodes {
		reads[i] = node.readActionsKey(ctx)
	}

	return reads
}

// applyActionsKey stores the key where the plan says, then exports it.
func (r *shipRun) applyActionsKey(ctx context.Context, nodes []*sshNode, plan *actionsKeyPlan) error {
	if plan.warning != "" {
		r.log.Warn("Server Actions key: %s.", plan.warning)
	}

	r.rep.ActionsKey = plan.source
	if plan.value == "" {
		r.log.Warn("Building without a pinned Server Actions key: every action gets a new ID, so pages opened " +
			"before this deploy get \"action not found\" on their next form submit.")

		return nil
	}

	sensitive.Register(plan.value)

	for _, node := range nodes {
		if !slices.Contains(plan.writeTo, node.name) {
			continue
		}

		err := node.setActionsKey(ctx, plan.value)
		if err != nil {
			return r.failf("connect", "Could not store the Server Actions key on %s: %v. Nothing was deployed; "+
				"ship again (servers that already have the key pass it on)", node.name, err)
		}
	}

	r.logActionsKey(plan)

	// The build and everything it starts inherit the environment.
	err := os.Setenv(fleet.ActionsKeyEnv, plan.value)
	if err != nil {
		return r.failf("config", "export %s: %v", fleet.ActionsKeyEnv, err)
	}

	return nil
}

func (r *shipRun) logActionsKey(plan *actionsKeyPlan) {
	switch {
	case plan.source == actionsKeyGenerated:
		r.log.Info("Stored a new Server Actions key for this app on %s (secret %s). Every build uses it, so "+
			"Server Action IDs stay the same across deploys. This deploy still changes them once: pages "+
			"opened before it need a reload before their forms work.",
			strings.Join(plan.writeTo, ", "), fleet.ActionsKeyEnv)
	case len(plan.writeTo) > 0:
		r.log.Info("Server Actions key: copied the servers' key to %s.", strings.Join(plan.writeTo, ", "))
	default:
		r.log.Info("Server Actions key: found on the server (%s).", fleet.ActionsKeyEnv)
	}
}

// confirmActionsKey checks the build being shipped against the key
// pinActionsKey set. Only a build made with that key is pinned: a reused
// .next made with another key (or none) gives every action an ID the
// pinned key never produces, so the report says none and the log says why.
func (r *shipRun) confirmActionsKey(result *buildflow.Result) {
	if r.rep.ActionsKey == "" || r.rep.ActionsKey == actionsKeyNone {
		return
	}

	if result.ActionsKeyPinned {
		r.log.Info("Server Actions key: this build was made with the pinned key, so its action IDs match "+
			"every other build made with %s.", fleet.ActionsKeyEnv)

		return
	}

	r.rep.ActionsKey = actionsKeyNone
	r.log.Warn("Server Actions key: the build being shipped was not made with the pinned key, so its action IDs " +
		"change and pages opened before this deploy get \"action not found\" on their next form submit. " +
		"Run `nextdeploy ship --force` to rebuild with the key.")
}

// readActionsKey reads the app's pinned key from the daemon. present is
// false when the app has none. A stored value Next would reject is an
// error, and the value itself is never part of one.
func (n *sshNode) readActionsKey(ctx context.Context) actionsKeyRead {
	read := actionsKeyRead{server: n.name, value: "", present: false, err: nil}

	out, err := n.run(ctx, secretsDaemonCmd(secretsActionList, n.app))
	if err != nil {
		read.err = err

		return read
	}

	if !slices.Contains(parseSecretNames(out), fleet.ActionsKeyEnv) {
		return read
	}

	value, err := n.run(ctx, secretsDaemonKeyCmd(secretsActionGet, n.app, fleet.ActionsKeyEnv))
	if err != nil {
		read.err = err

		return read
	}

	value = strings.TrimSpace(value)

	err = fleet.ValidateActionsKey(value)
	if err != nil {
		// The message never contains the value.
		read.err = fmt.Errorf("the stored key is not usable: %w", err)

		return read
	}

	read.value, read.present = value, true

	return read
}

// setActionsKey stores value as the app's secret. It goes over stdin, so it
// is never on a command line.
func (n *sshNode) setActionsKey(ctx context.Context, value string) error {
	err := n.connect()
	if err != nil {
		return err
	}

	out, err := n.session.ExecuteCommandWithStdin(ctx, n.name,
		secretsDaemonSetCmd(n.app, fleet.ActionsKeyEnv), strings.NewReader(value), nil)
	if err != nil {
		if last := lastOutputLine(out); last != "" {
			return fmt.Errorf("%w: %s", err, last)
		}

		return fmt.Errorf("set %s: %w", fleet.ActionsKeyEnv, err)
	}

	return nil
}
