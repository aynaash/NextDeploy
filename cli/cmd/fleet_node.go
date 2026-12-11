package cmd

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"sync"

	"github.com/aynaash/nextdeploy/v2/cli/internal/fleet"
	"github.com/aynaash/nextdeploy/v2/cli/internal/server"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

const (
	// daemonCmdPrefix runs the remote daemon client as root.
	daemonCmdPrefix = "sudo /usr/local/bin/nextdeployd"
	// daemonSocketFlag points the daemon client at the systemd socket.
	daemonSocketFlag = "--socket-path=/run/nextdeployd/nextdeployd.sock"
	// remoteAppsDir is where the daemon keeps each app's releases.
	remoteAppsDir = "/opt/nextdeploy/apps/"
	// remoteUploadsDir is where uploads land; the daemon only unpacks from here.
	remoteUploadsDir = "/opt/nextdeploy/uploads/"
	// fleetDaemonHelpMarker is a line only daemons that understand stage,
	// activate and rollback --toRelease print in `nextdeployd help`.
	fleetDaemonHelpMarker = "activate --appName="
)

var (
	// errDaemonTooOld means the server's nextdeployd predates fleet deploys.
	errDaemonTooOld = errors.New("nextdeployd on this server predates fleet deploys")
	// errFleetNeedsVPS refuses --all on a serverless target.
	errFleetNeedsVPS = errors.New("--all is for VPS targets (servers in nextdeploy.yml)")
)

// sshNode is one server for the fleet orchestrator (fleet.RollbackNode):
// each method is one nextdeployd command over SSH. It connects on first use,
// once; a connection failure is remembered and wraps fleet.ErrUnreachable,
// so a dead server is dialed once per command, not once per step.
type sshNode struct {
	name string
	app  string
	open func(target string) (sshDeploySession, error)

	once    sync.Once
	session sshDeploySession
	connErr error

	// fleetReady caches the `nextdeployd help` probe (see requireFleetDaemon).
	probeOnce  sync.Once
	fleetReady error
}

// newSSHNode is a node for the server named name (its servers[] label).
func newSSHNode(name, app string, open func(string) (sshDeploySession, error)) *sshNode {
	return &sshNode{
		name: name, app: app, open: open,
		once: sync.Once{}, session: nil, connErr: nil,
		probeOnce: sync.Once{}, fleetReady: nil,
	}
}

func (n *sshNode) Name() string { return n.name }

func (n *sshNode) ActiveRelease(ctx context.Context, app string) (string, error) {
	out, err := n.run(ctx, activeReleaseCommand(app))
	if err != nil {
		return "", err
	}

	return parseActiveRelease(out), nil
}

func (n *sshNode) Stage(ctx context.Context, tarball, releaseID string) error {
	err := n.connect()
	if err != nil {
		return err
	}

	remote := fleetUploadPath(n.app, releaseID)

	err = n.session.UploadFile(ctx, n.name, tarball, remote)
	if err != nil {
		return fmt.Errorf("upload: %w", err)
	}

	_, err = n.run(ctx, fmt.Sprintf("%s stage --tarball=%s --releaseId=%s %s",
		daemonCmdPrefix, shellQuote(remote), shellQuote(releaseID), daemonSocketFlag))

	return err
}

func (n *sshNode) Activate(ctx context.Context, app, releaseID string) error {
	_, err := n.run(ctx, fmt.Sprintf("%s activate --appName=%s --releaseId=%s %s",
		daemonCmdPrefix, shellQuote(app), shellQuote(releaseID), daemonSocketFlag))

	return err
}

func (n *sshNode) RollbackTo(ctx context.Context, app, releaseID string) error {
	err := n.requireFleetDaemon(ctx)
	if err != nil {
		return err
	}

	_, err = n.run(ctx, fmt.Sprintf("%s rollback --appName=%s --toRelease=%s",
		daemonCmdPrefix, shellQuote(app), shellQuote(releaseID)))

	return err
}

func (n *sshNode) RollbackBy(ctx context.Context, app string, steps int, toCommit string) error {
	opts := rollbackOptions{
		steps: steps, toCommit: toCommit, environment: "", server: "", all: false, release: "",
	}

	_, err := n.run(ctx, rollbackDaemonCommand(app, &opts))

	return err
}

// connect opens the session on first use.
func (n *sshNode) connect() error {
	n.once.Do(func() {
		n.session, n.connErr = n.open(n.name)
	})

	// A key file that is missing or unreadable (or another local SSH
	// setting) is a config error, not a dead server: --allow-partial must
	// not skip it, or a typo in key_path quietly shrinks the fleet.
	// A host key that doesn't verify is a security failure: never skipped
	// as unreachable either.
	if errors.Is(n.connErr, server.ErrHostKeyRejected) {
		return n.connErr
	}

	if errors.Is(n.connErr, server.ErrLocalSSHConfig) {
		return fmt.Errorf("%w (fix this server's entry in nextdeploy.yml)", n.connErr)
	}

	if n.connErr != nil {
		return fmt.Errorf("%w: %w", fleet.ErrUnreachable, n.connErr)
	}

	return nil
}

// close closes the session if one was opened. The work is done by then, so
// a close failure changes nothing and is ignored.
func (n *sshNode) close() {
	if n.session == nil {
		return
	}

	closeErr := n.session.CloseSSHConnection()
	if closeErr != nil {
		n.session = nil
	}
}

// run executes command and turns a failure into an error that names the
// daemon's own last line of output.
func (n *sshNode) run(ctx context.Context, command string) (string, error) {
	err := n.connect()
	if err != nil {
		return "", err
	}

	out, err := n.session.ExecuteCommand(ctx, n.name, command, nil)
	if err == nil {
		return out, nil
	}

	if daemonLacksFleetCommands(out + " " + err.Error()) {
		return out, n.tooOld()
	}

	if last := lastOutputLine(out); last != "" {
		return out, fmt.Errorf("%w: %s", err, last)
	}

	return out, fmt.Errorf("%s: %w", n.name, err)
}

func (n *sshNode) tooOld() error {
	return fmt.Errorf("%w (%s); run `nextdeploy upgrade-daemon --server %s` first", errDaemonTooOld, n.name, n.name)
}

// requireFleetDaemon checks, once, that the server's nextdeployd knows
// rollback --toRelease. An older one ignores the flag and rolls back one
// step instead, which is the wrong build; refusing is the only safe answer.
func (n *sshNode) requireFleetDaemon(ctx context.Context) error {
	n.probeOnce.Do(func() {
		out, err := n.run(ctx, "/usr/local/bin/nextdeployd help")

		switch {
		case err != nil:
			n.fleetReady = err
		case !strings.Contains(out, fleetDaemonHelpMarker):
			n.fleetReady = n.tooOld()
		default:
			n.fleetReady = nil
		}
	})

	return n.fleetReady
}

// daemonLacksFleetCommands spots the answers an older daemon gives to stage
// and activate: the client binary does not know them ("Unknown command"),
// or the running daemon process does not ("command not allowed").
func daemonLacksFleetCommands(output string) bool {
	for _, marker := range []string{
		"Unknown command: stage", "Unknown command: activate",
		"command not allowed: stage", "command not allowed: activate",
	} {
		if strings.Contains(output, marker) {
			return true
		}
	}

	return false
}

func lastOutputLine(out string) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")

	return strings.TrimSpace(lines[len(lines)-1])
}

// activeReleaseCommand reads where the app's `current` link points. A missing
// link is a first deploy (empty output, success); a server we cannot read
// fails, so "unknown" is never mistaken for "nothing deployed".
func activeReleaseCommand(app string) string {
	link := shellQuote(remoteAppsDir + app + "/current")

	return "sudo readlink -- " + link + " || sudo test ! -e " + link
}

// parseActiveRelease turns readlink's output into a release id.
func parseActiveRelease(out string) string {
	target := strings.TrimSpace(out)
	if target == "" {
		return ""
	}

	return path.Base(target)
}

// fleetUploadPath is where a fleet release's tarball is uploaded. The name
// keeps the CLI's nextdeploy_<app>_<unix seconds>.tar.gz shape (the release
// id's own timestamp), so the daemon's stale-upload sweep and destroy still
// recognize it.
func fleetUploadPath(app, releaseID string) string {
	stamp, _, _ := strings.Cut(releaseID, "-")

	return fmt.Sprintf("%snextdeploy_%s_%s.tar.gz", remoteUploadsDir, app, stamp)
}

// fleetNodes is one sshNode per selected server, in config order. sel is
// --server / --all; with neither, the only server.
func fleetNodes(cfg *config.NextDeployConfig, deps remoteCommandDeps, sel config.ServerSelection) ([]*sshNode, error) {
	selected, err := config.SelectServers(cfg.Servers, sel)
	if err != nil {
		return nil, fmt.Errorf("target server: %w", err)
	}

	nodes := make([]*sshNode, 0, len(selected))
	for i := range selected {
		nodes = append(nodes, newSSHNode(config.ServerLabel(&selected[i]), cfg.App.Name, deps.openSSH))
	}

	return nodes, nil
}

// closeNodes closes every node's session.
func closeNodes(nodes []*sshNode) {
	for _, node := range nodes {
		node.close()
	}
}

// asFleetNodes and asRollbackNodes hand nodes to the orchestrator.
func asFleetNodes(nodes []*sshNode) []fleet.Node {
	out := make([]fleet.Node, len(nodes))
	for i, node := range nodes {
		out[i] = node
	}

	return out
}

func asRollbackNodes(nodes []*sshNode) []fleet.RollbackNode {
	out := make([]fleet.RollbackNode, len(nodes))
	for i, node := range nodes {
		out[i] = node
	}

	return out
}
