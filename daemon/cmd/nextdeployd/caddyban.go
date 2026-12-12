//go:build !windows

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/aynaash/nextdeploy/v2/daemon/internal/caddyban"
	"github.com/aynaash/nextdeploy/v2/daemon/internal/daemon"
	"github.com/aynaash/nextdeploy/v2/shared/caddy"
)

const (
	cmdCaddyBan      = "caddy-ban"
	caddyBanAdd      = "add"
	caddyBanRemove   = "remove"
	caddyBanFlush    = "flush"
	caddyBanReload   = "reload"
	caddyBanUsageMsg = "Usage: nextdeployd caddy-ban add|remove --jail=<name> <ip>\n" +
		"       nextdeployd caddy-ban flush --jail=<name>\n" +
		"       nextdeployd caddy-ban reload   (run in the background by add/remove/flush)"

	// banReloadQuiet and banReloadMaxWait coalesce Caddy reloads: one reload
	// once bans stop for banReloadQuiet, at most banReloadMaxWait after the
	// first. fail2ban replaying hundreds of bans on start costs one reload.
	banReloadQuiet   = 2 * time.Second
	banReloadMaxWait = 30 * time.Second
	// banReloadScheduleTimeout bounds systemd-run, which only queues the unit.
	banReloadScheduleTimeout = 30 * time.Second
)

var errCaddyBanUsage = errors.New("caddy-ban: bad arguments")

// runCaddyBan is fail2ban's ban action behind Cloudflare (prepare's
// nextdeploy-caddy-ban action): it bans or unbans an IP by client_ip in
// Caddy, where a firewall ban would only ever see Cloudflare's edges.
func (c *cli) runCaddyBan(_ context.Context, args []string) error {
	if len(args) == 0 {
		return caddyBanUsage()
	}

	verb := args[0]

	flagSet := newFlagSet(cmdCaddyBan+" "+verb, c.stderr)
	jail := flagSet.String("jail", "", "fail2ban jail name (each jail keeps its own list)")

	err := parseFlags(flagSet, args[1:])
	if err != nil {
		return err
	}

	if c.euid != 0 {
		return fail(errNeedsRoot, "caddy-ban needs root (it writes %s and reloads Caddy): run with sudo",
			caddy.BanFilePath)
	}

	err = applyCaddyBan(c.caddyBans(), verb, *jail, flagSet.Args())
	if errors.Is(err, errCaddyBanUsage) {
		return caddyBanUsage()
	}

	if err != nil {
		return fail(err, "caddy-ban %s: %v", verb, err)
	}

	return nil
}

// applyCaddyBan runs one caddy-ban verb. args are the positional arguments
// after the flags: the IP for add and remove, nothing for flush and reload.
func applyCaddyBan(store *caddyban.Store, verb, jail string, args []string) error {
	if len(args) == 0 {
		return applyCaddyBanWithoutIP(store, verb, jail)
	}

	if (verb != caddyBanAdd && verb != caddyBanRemove) || len(args) != 1 {
		return errCaddyBanUsage
	}

	addr, err := caddyban.ParseAddr(args[0])
	if err != nil {
		return wrapCaddyBan(err)
	}

	if verb == caddyBanAdd {
		return wrapCaddyBan(store.Add(jail, addr))
	}

	return wrapCaddyBan(store.Remove(jail, addr))
}

// applyCaddyBanWithoutIP runs the verbs that take no IP: flush (one jail)
// and reload (none; it is the background half of every ban).
func applyCaddyBanWithoutIP(store *caddyban.Store, verb, jail string) error {
	switch {
	case verb == caddyBanFlush:
		return wrapCaddyBan(store.Flush(jail))
	case verb == caddyBanReload && jail == "":
		return wrapCaddyBan(store.RunPendingReload())
	default:
		return errCaddyBanUsage
	}
}

// wrapCaddyBan marks an error as the ban store's; nil stays nil.
func wrapCaddyBan(err error) error {
	if err != nil {
		return fmt.Errorf("ban store: %w", err)
	}

	return nil
}

func caddyBanUsage() error {
	return &exitError{cause: errCaddyBanUsage, text: caddyBanUsageMsg, code: exitUsage}
}

// caddyReloader is the part of daemon.CaddyManager a ban reload needs.
type caddyReloader interface {
	// EnsureMainCaddyfileAndReload holds the host-wide Caddy lock across
	// both steps, so a reload never races a deploy's Caddyfile edit.
	EnsureMainCaddyfileAndReload() error
}

// realCaddyBans is the host's ban store: /etc/caddy paths, the real Caddy
// manager and reloads scheduled as a background `caddy-ban reload`.
func realCaddyBans() *caddyban.Store {
	return newCaddyBanStore(
		func() caddyReloader { return daemon.NewCaddyManager() },
		hostBanReloadScheduler().schedule,
	)
}

// newCaddyBanStore builds the server's ban store around a Caddy manager and a
// reload scheduler. Reloads are coalesced and run by `caddy-ban reload` in
// the background.
func newCaddyBanStore(newManager func() caddyReloader, schedule func() error) *caddyban.Store {
	return &caddyban.Store{
		Dir:     caddyban.DefaultDir,
		BanFile: caddy.BanFilePath,
		Reload:  func() error { return reloadCaddyWithBans(newManager()) },
		Coalesce: &caddyban.Coalesce{
			Schedule: schedule,
			Quiet:    banReloadQuiet,
			MaxWait:  banReloadMaxWait,
			Now:      time.Now,
			Sleep:    time.Sleep,
		},
	}
}

// reloadCaddyWithBans first makes sure the main Caddyfile imports the ban
// file (a host prepared before Caddy bans existed gains the import here),
// then validates and reloads Caddy, all under the daemon's Caddy lock.
func reloadCaddyWithBans(manager caddyReloader) error {
	err := manager.EnsureMainCaddyfileAndReload()
	if err != nil {
		return fmt.Errorf("caddy: %w", err)
	}

	return nil
}

// banReloadScheduler starts the background reloader. Its fields are the
// process calls it makes, so tests can run it without spawning anything.
type banReloadScheduler struct {
	executable func() (string, error)
	lookPath   func(file string) (string, error)
	// runCommand runs a command to completion (systemd-run only queues the
	// unit, so this returns quickly).
	runCommand func(cmd *exec.Cmd) ([]byte, error)
	// startCommand starts a command and lets it outlive this process.
	startCommand func(cmd *exec.Cmd) error
}

// hostBanReloadScheduler is the scheduler wired to the real process.
func hostBanReloadScheduler() banReloadScheduler {
	return banReloadScheduler{
		executable:   os.Executable,
		lookPath:     exec.LookPath,
		runCommand:   (*exec.Cmd).CombinedOutput,
		startCommand: startAndRelease,
	}
}

// schedule starts `nextdeployd caddy-ban reload` in the background and
// returns at once, so fail2ban's action finishes in milliseconds.
func (s banReloadScheduler) schedule() error {
	self, err := s.executable()
	if err != nil {
		return fmt.Errorf("find nextdeployd: %w", err)
	}

	systemdRun, err := s.lookPath("systemd-run")
	if err != nil {
		systemdRun = ""
	}

	if systemdRun != "" {
		ctx, cancel := context.WithTimeout(context.Background(), banReloadScheduleTimeout)
		defer cancel()

		out, runErr := s.runCommand(banReloadCommand(ctx, self, systemdRun))
		if runErr != nil {
			return fmt.Errorf("systemd-run: %w: %s", runErr, out)
		}

		return nil
	}

	// The detached reloader outlives this process: no deadline on it.
	err = s.startCommand(banReloadCommand(context.Background(), self, ""))
	if err != nil {
		return err
	}

	return nil
}

// startAndRelease starts cmd and releases it, so it is not waited for.
func startAndRelease(cmd *exec.Cmd) error {
	err := cmd.Start()
	if err != nil {
		return fmt.Errorf("start reloader: %w", err)
	}

	err = cmd.Process.Release()
	if err != nil {
		return fmt.Errorf("release reloader: %w", err)
	}

	return nil
}

// banReloadCommand is the background reloader. With systemd-run it runs as
// its own transient unit: outside fail2ban's cgroup, so restarting fail2ban
// cannot kill it mid-wait, and its errors land in the journal. Without
// systemd it is a detached child in its own session.
func banReloadCommand(ctx context.Context, self, systemdRun string) *exec.Cmd {
	if systemdRun != "" {
		// #nosec G204 -- systemd-run from PATH running this binary's own path.
		return exec.CommandContext(ctx, systemdRun, "--quiet", "--collect", "--no-block",
			"--description=NextDeploy: reload Caddy after fail2ban bans", self, cmdCaddyBan, caddyBanReload)
	}

	// #nosec G204 -- this binary's own path.
	cmd := exec.CommandContext(ctx, self, cmdCaddyBan, caddyBanReload)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	return cmd
}
