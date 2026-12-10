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

// realCaddyBans is the host's ban store. Its reload first makes sure the
// main Caddyfile imports the ban file (a host prepared before Caddy bans
// existed gains the import here), then validates and reloads Caddy. Reloads
// are coalesced and run by `caddy-ban reload` in the background.
//
//coverage:ignore writes /etc/caddy and reloads the real Caddy; caddyban.Store is tested against temp dirs.
func realCaddyBans() *caddyban.Store {
	return &caddyban.Store{
		Dir:     caddyban.DefaultDir,
		BanFile: caddy.BanFilePath,
		Reload: func() error {
			manager := daemon.NewCaddyManager()

			err := manager.EnsureMainCaddyfile()
			if err != nil {
				return fmt.Errorf("main Caddyfile: %w", err)
			}

			err = manager.Reload()
			if err != nil {
				return fmt.Errorf("reload Caddy: %w", err)
			}

			return nil
		},
		Coalesce: &caddyban.Coalesce{
			Schedule: scheduleBanReload,
			Quiet:    banReloadQuiet,
			MaxWait:  banReloadMaxWait,
			Now:      time.Now,
			Sleep:    time.Sleep,
		},
	}
}

// scheduleBanReload starts `nextdeployd caddy-ban reload` in the background
// and returns at once, so fail2ban's action finishes in milliseconds.
//
//coverage:ignore starts a real process; banReloadCommand is tested.
func scheduleBanReload() error {
	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("find nextdeployd: %w", err)
	}

	systemdRun, err := exec.LookPath("systemd-run")
	if err != nil {
		systemdRun = ""
	}

	if systemdRun != "" {
		ctx, cancel := context.WithTimeout(context.Background(), banReloadScheduleTimeout)
		defer cancel()

		out, runErr := banReloadCommand(ctx, self, systemdRun).CombinedOutput()
		if runErr != nil {
			return fmt.Errorf("systemd-run: %w: %s", runErr, out)
		}

		return nil
	}

	// The detached reloader outlives this process: no deadline on it.
	cmd := banReloadCommand(context.Background(), self, "")

	err = cmd.Start()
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
