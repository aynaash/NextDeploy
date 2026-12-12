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
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"slices"
	"strings"
	"syscall"
	"time"

	sharedfs "github.com/aynaash/nextdeploy/v2/shared/fs"
	"github.com/aynaash/nextdeploy/v2/shared/updater"
)

const (
	// defaultCommandTimeout bounds any single command so a hung command can't
	// wedge the whole run with no output.
	defaultCommandTimeout = 10 * time.Minute
	// packageManagerTimeout bounds apt-get, dnf, yum and the NodeSource
	// installer. A package install on a small VPS or behind a slow mirror can
	// legitimately take longer than defaultCommandTimeout, and stopping one
	// mid-transaction leaves "dpkg was interrupted" for the operator to fix.
	packageManagerTimeout = 30 * time.Minute
	// indexRefreshTimeout bounds `apt-get update` on its own. It only
	// downloads indexes: a healthy mirror finishes in well under a minute,
	// and with aptNetworkOptions a dead one fails in about two. Anything
	// still running after this is stuck on the network, and giving it the
	// whole package budget is what let one sit for most of an hour.
	indexRefreshTimeout = 5 * time.Minute
	// commandSummaryMax caps how much of a timed-out command the error quotes.
	commandSummaryMax = 200
	// commandWaitDelay is how long a timed-out command has, after SIGTERM, to
	// exit before it is killed and its output pipes are closed. SIGTERM first
	// lets a package manager finish or roll back its transaction cleanly. The
	// pipe close matters too: `curl | bash` installers leave grandchildren
	// holding the pipe, and without a WaitDelay CombinedOutput would wait for
	// them and the timeout would bound nothing.
	commandWaitDelay = 30 * time.Second
)

// ErrCommandTimedOut is returned, wrapped with the command and its limit, when
// a command runs past its timeout and is stopped.
var ErrCommandTimedOut = errors.New("timed out")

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

// Releases fetches NextDeploy release assets.
type Releases interface {
	// FetchReleaseAsset downloads asset from NextDeploy release tag to
	// destPath, verified against the release's signed checksums.txt. On
	// error nothing usable is left at destPath.
	FetchReleaseAsset(tag, asset, destPath string) error
}

// Host is every effect a step can have on the machine. Steps take a Host rather
// than calling os/exec directly so the whole provisioning plan is unit-testable
// against a fake — the thing hand-written idempotency most needs.
type Host interface {
	Commander
	FileSystem
	Accounts
	Releases
}

// LocalHost is the production Host: it actually touches the machine.
type LocalHost struct {
	// timeout bounds any single command so a hung command can't wedge the
	// whole run with no output.
	timeout time.Duration
	// packageTimeout replaces timeout for package-manager commands and
	// scripts (see isPackageManagerCommand).
	packageTimeout time.Duration
	// indexTimeout replaces packageTimeout for a package index refresh (see
	// isIndexRefresh).
	indexTimeout time.Duration
	// waitDelay is how long a timed-out command has after SIGTERM before it
	// is killed.
	waitDelay time.Duration
	// releases is where FetchReleaseAsset downloads from: the NextDeploy
	// releases on GitHub, trusted through the embedded release key.
	releases *updater.Source
}

// NewHost returns a Host backed by the real machine.
func NewHost() *LocalHost {
	return &LocalHost{
		timeout:        defaultCommandTimeout,
		packageTimeout: packageManagerTimeout,
		indexTimeout:   indexRefreshTimeout,
		waitDelay:      commandWaitDelay,
		releases:       updater.DefaultSource(),
	}
}

// errNotARelease is a FetchReleaseAsset tag that names no release.
var errNotARelease = errors.New("not a release tag")

// isReleaseVersion reports whether version names a release tag: "v" and a
// digit. A development build reports "dev" and has no release to fetch from.
func isReleaseVersion(version string) bool {
	rest, ok := strings.CutPrefix(version, "v")

	return ok && rest != "" && rest[0] >= '0' && rest[0] <= '9'
}

// FetchReleaseAsset downloads asset from release tag to destPath and
// verifies it against the release's signed checksums.txt, bounded by the
// command timeout like any other step.
func (h *LocalHost) FetchReleaseAsset(tag, asset, destPath string) error {
	if !isReleaseVersion(tag) {
		return fmt.Errorf("%w: %q (a development build of nextdeployd has no release to fetch from)",
			errNotARelease, tag)
	}

	ctx, cancel := context.WithTimeout(context.Background(), h.timeout)
	defer cancel()

	err := h.releases.Download(ctx, tag, asset, destPath)
	if err != nil {
		return fmt.Errorf("fetch %s from release %s: %w", asset, tag, err)
	}

	return nil
}

// Run executes name with args and returns the combined output.
func (h *LocalHost) Run(name string, args ...string) (string, error) {
	words := append([]string{name}, args...)
	limit := h.timeoutFor(words...)

	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()

	cmd := h.command(ctx, name, args...)

	out, err := cmd.CombinedOutput()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return string(out), timedOut(strings.Join(words, " "), limit, out)
	}

	if err != nil {
		return string(out), fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}

	return string(out), nil
}

// RunShell executes script with /bin/sh -c.
func (h *LocalHost) RunShell(script string) (string, error) {
	limit := h.timeoutFor(script)

	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()

	cmd := h.command(ctx, "/bin/sh", "-c", script)

	out, err := cmd.CombinedOutput()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return string(out), timedOut(commandSummary(script), limit, out)
	}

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

// WriteFile replaces path with data at perm atomically, so a crash mid-write
// never leaves a truncated sshd drop-in, unit or daemon config behind.
func (*LocalHost) WriteFile(path string, data []byte, perm os.FileMode) error {
	err := sharedfs.WriteFileAtomic(path, data, perm, sharedfs.AtomicOptions{
		TempPattern: "", Prepare: nil, Check: nil,
	})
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

// timedOut is the error for a command stopped at its limit. It names the
// command, because "signal: terminated" alone does not say which of
// prepare's commands hung, and says what to do: a package mirror or network
// that stalls once usually answers on the next try.
func timedOut(command string, limit time.Duration, out []byte) error {
	hint := "re-run `nextdeploy prepare` to retry"
	if isPackageManagerCommand(command) {
		hint = "the package mirror or the network may be slow or unreachable; " + hint
	}

	err := fmt.Errorf("%q %w after %s and was stopped — %s", command, ErrCommandTimedOut, limit, hint)

	if output := strings.TrimSpace(string(out)); output != "" {
		return fmt.Errorf("%w: %s", err, output)
	}

	return err
}

// commandSummary picks the line of script worth naming in an error: the
// first one that runs a package manager, else the first that is not
// "set -e" or a comment, cut to commandSummaryMax.
func commandSummary(script string) string {
	var first string

	for line := range strings.Lines(script) {
		line = strings.TrimSpace(line)
		if line == "" || line == "set -e" || strings.HasPrefix(line, "#") {
			continue
		}

		if isPackageManagerCommand(line) {
			first = line

			break
		}

		if first == "" {
			first = line
		}
	}

	if len(first) > commandSummaryMax {
		first = first[:commandSummaryMax] + "..."
	}

	return first
}

// timeoutFor returns the limit for a command whose name and arguments (or
// shell script) are words.
func (h *LocalHost) timeoutFor(words ...string) time.Duration {
	switch {
	case isIndexRefresh(words...):
		return h.indexTimeout
	case isPackageManagerCommand(words...):
		return h.packageTimeout
	default:
		return h.timeout
	}
}

// isIndexRefresh reports whether a command line or script only refreshes
// apt's package index: it runs apt-get update and installs nothing. A script
// that also installs (the Caddy repo setup) keeps the package budget.
func isIndexRefresh(words ...string) bool {
	tokens := strings.FieldsFunc(strings.Join(words, " "), isNotCommandWordRune)

	return slices.Contains(tokens, aptGetBinary) && slices.Contains(tokens, "update") &&
		!slices.Contains(tokens, "install")
}

// isPackageManagerCommand reports whether any word of a command line or shell
// script names a package manager. Words are split on anything other than
// letters, digits, '-' and '_', so "deb.nodesource.com" yields "nodesource".
func isPackageManagerCommand(words ...string) bool {
	return slices.ContainsFunc(words, func(word string) bool {
		return slices.ContainsFunc(strings.FieldsFunc(word, isNotCommandWordRune), isPackageManagerToken)
	})
}

func isNotCommandWordRune(char rune) bool {
	isWord := char == '-' || char == '_' ||
		(char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') || (char >= '0' && char <= '9')

	return !isWord
}

// isPackageManagerToken reports whether token is a package manager. The
// NodeSource setup script runs the package manager itself.
func isPackageManagerToken(token string) bool {
	switch token {
	case aptGetBinary, string(PkgApt), "dpkg", string(PkgDnf), string(PkgYum), "rpm", "nodesource":
		return true
	default:
		return false
	}
}

// command builds an exec.Cmd bounded by ctx that stops gracefully: when ctx
// ends it gets SIGTERM, and only if it is still running waitDelay later is it
// killed and its pipes closed.
func (h *LocalHost) command(ctx context.Context, name string, args ...string) *exec.Cmd {
	// #nosec G204 — command names and scripts are literals from this package, not user input
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = h.waitDelay

	return cmd
}
