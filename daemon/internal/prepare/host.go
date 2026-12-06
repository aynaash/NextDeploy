// Package prepare provisions a server for NextDeploy from the daemon's own
// static binary — no Python, no Ansible, nothing pre-installed on the target
// beyond a shell.
//
// Ansible needed Python on the managed host because Ansible ships Python
// modules there and executes them; the provisioning work itself never did. On a
// small server that dependency is real cost, and a Python version mismatch
// between the control node and the target fails the run with an error that
// looks like a NextDeploy bug. nextdeployd is already a static Go binary that
// generates systemd units, writes Caddy config and sets socket permissions —
// this package moves provisioning into the language the system already speaks.
//
// The trade Ansible gave us for free was check-before-change. Here every step
// declares its own Done predicate, and the runner skips satisfied steps, so a
// re-run converges instead of redoing work.
package prepare

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"slices"
	"strings"
	"time"
)

const (
	// defaultCommandTimeout bounds any single command so a hung package
	// manager can't wedge the whole run with no output.
	defaultCommandTimeout = 10 * time.Minute
	// commandWaitDelay is how long a timed-out command's output pipes may stay
	// open after the kill. `curl | bash` installers leave grandchildren holding
	// the pipe; without a WaitDelay CombinedOutput would wait for them and the
	// timeout would bound nothing.
	commandWaitDelay = 5 * time.Second
)

// Commander runs programs on the host.
type Commander interface {
	// Run executes a command and returns its combined output.
	Run(name string, args ...string) (string, error)
	// RunShell executes a shell script (for pipelines the package managers need).
	RunShell(script string) (string, error)
	// LookPath reports whether an executable is resolvable, and where.
	LookPath(name string) (string, bool)
}

// FileSystem is the host's files and their ownership.
type FileSystem interface {
	// Exists reports whether a path exists.
	Exists(path string) bool
	// ReadFile / WriteFile / MkdirAll mirror the os equivalents.
	ReadFile(path string) ([]byte, error)
	WriteFile(path string, data []byte, perm os.FileMode) error
	MkdirAll(path string, perm os.FileMode) error
	// Chown sets ownership by name, resolving uid/gid on the host.
	Chown(path, owner, group string) error
}

// Accounts answers questions about the host's users and groups.
type Accounts interface {
	// GroupExists / UserExists gate the create steps.
	GroupExists(name string) bool
	UserExists(name string) bool
	// UserInGroup reports secondary-group membership. Caddy serves assets out
	// of /opt/nextdeploy, which is 0750 nextdeploy:nextdeploy — group access is
	// the only way in.
	UserInGroup(username, group string) bool
}

// Host is every effect a step can have on the machine. Steps take a Host rather
// than calling os/exec directly so the whole provisioning plan is unit-testable
// against a fake — the thing hand-written idempotency most needs.
type Host interface {
	Commander
	FileSystem
	Accounts
}

// LocalHost is the production Host: it actually touches the machine.
type LocalHost struct {
	// timeout bounds any single command so a hung package manager can't wedge
	// the whole run with no output.
	timeout time.Duration
}

// NewHost returns a Host backed by the real machine.
func NewHost() *LocalHost { return &LocalHost{timeout: defaultCommandTimeout} }

// Run executes name with args and returns the combined output.
func (h *LocalHost) Run(name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), h.timeout)
	defer cancel()

	// #nosec G204 — command names are literals from this package, not user input
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = commandWaitDelay

	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}

	return string(out), nil
}

// RunShell executes script with /bin/sh -c.
func (h *LocalHost) RunShell(script string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), h.timeout)
	defer cancel()

	// #nosec G204 — scripts are literals from this package
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", script)
	cmd.WaitDelay = commandWaitDelay

	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("shell: %w: %s", err, strings.TrimSpace(string(out)))
	}

	return string(out), nil
}

// LookPath resolves name on PATH.
func (*LocalHost) LookPath(name string) (string, bool) {
	path, err := exec.LookPath(name)
	if err != nil {
		return "", false
	}

	return path, true
}

// Exists reports whether path exists.
func (*LocalHost) Exists(path string) bool {
	_, err := os.Stat(path)

	return err == nil
}

// ReadFile reads path.
func (*LocalHost) ReadFile(path string) ([]byte, error) {
	data, err := os.ReadFile(path) // #nosec G304 — paths are literals from this package
	if err != nil {
		return nil, fmt.Errorf("read file: %w", err)
	}

	return data, nil
}

// WriteFile writes data to path with perm.
func (*LocalHost) WriteFile(path string, data []byte, perm os.FileMode) error {
	err := os.WriteFile(path, data, perm)
	if err != nil {
		return fmt.Errorf("write file: %w", err)
	}

	return nil
}

// MkdirAll creates path and any missing parents with perm.
func (*LocalHost) MkdirAll(path string, perm os.FileMode) error {
	err := os.MkdirAll(path, perm)
	if err != nil {
		return fmt.Errorf("create directory: %w", err)
	}

	return nil
}

// Chown sets the owner (and group, when given) of path.
func (h *LocalHost) Chown(path, owner, group string) error {
	// chown(8) rather than os.Chown so we don't hand-resolve uid/gid, and so
	// the same code path works whether the user was created moments ago.
	_, err := h.Run("chown", ownerSpec(owner, group), path)

	return err
}

// ownerSpec renders chown(8)'s owner[:group] argument.
func ownerSpec(owner, group string) string {
	if group == "" {
		return owner
	}

	return owner + ":" + group
}

// GroupExists reports whether the group is known to the host.
func (*LocalHost) GroupExists(name string) bool {
	_, err := user.LookupGroup(name)

	return err == nil
}

// UserExists reports whether the user is known to the host.
func (*LocalHost) UserExists(name string) bool {
	_, err := user.Lookup(name)

	return err == nil
}

// UserInGroup reports whether username is a member of group.
func (*LocalHost) UserInGroup(username, group string) bool {
	account, err := user.Lookup(username)
	if err != nil {
		return false
	}

	grp, err := user.LookupGroup(group)
	if err != nil {
		return false
	}

	gids, err := account.GroupIds()
	if err != nil {
		return false
	}

	return slices.Contains(gids, grp.Gid)
}
