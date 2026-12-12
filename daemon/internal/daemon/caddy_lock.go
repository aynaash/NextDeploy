package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/gofrs/flock"
)

// The main Caddyfile, the fragment dir and Caddy's loaded config are shared by
// two processes: the daemon (every activation, destroy and startup restore)
// and `nextdeployd caddy-ban reload`, which fail2ban starts on its own. Both
// read-modify-write /etc/caddy/Caddyfile and reload Caddy. Without one lock
// a ban during a deploy could lose the deploy's edit of the global block, or
// reload a half-made config. A flock on one file serializes them across
// processes, and also across the daemon's own goroutines, as each hold opens
// the file anew.

const (
	// defaultCaddyLockPath is the host-wide Caddy lock, in the daemon's
	// runtime dir (tmpfs: nothing is left behind across a reboot).
	defaultCaddyLockPath = "/run/nextdeployd/caddy.lock"
	// caddyLockDirPerm is used only when the runtime dir is missing (the
	// daemon is not running); systemd sets it again at the daemon's start.
	caddyLockDirPerm os.FileMode = 0o750
	// caddyLockTimeout bounds the wait: the holder runs `caddy validate` and
	// a reload, seconds at most. A stuck holder fails the step instead of
	// hanging it.
	caddyLockTimeout = 2 * time.Minute
	// caddyLockRetry is how often a waiter tries the lock again.
	caddyLockRetry = 50 * time.Millisecond
)

// errCaddyLockNotTaken is a lock attempt that ended without the lock.
var errCaddyLockNotTaken = errors.New("caddy lock not taken")

// caddyLockFile returns the lock file this manager uses.
func (cm *CaddyManager) caddyLockFile() string {
	if cm.lockPath == "" {
		return defaultCaddyLockPath
	}

	return cm.lockPath
}

// withCaddyLock runs locked while holding the host-wide Caddy lock. On a
// held-lock view (WithCaddyLockHeld) the lock is already held, so locked just
// runs. Never nest it otherwise: a second hold in the same process opens the
// file anew and waits for the first like any other.
func (cm *CaddyManager) withCaddyLock(locked func() error) error {
	if cm.lockHeld {
		return locked()
	}

	path := cm.caddyLockFile()

	// #nosec G301 G703 -- the path is fixed in production; only tests change it.
	err := os.MkdirAll(filepath.Dir(path), caddyLockDirPerm)
	if err != nil {
		return fmt.Errorf("create the Caddy lock dir: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), caddyLockTimeout)
	defer cancel()

	lock := flock.New(path)

	taken, err := lock.TryLockContext(ctx, caddyLockRetry)
	if err != nil {
		return fmt.Errorf("take the Caddy lock %s: %w", path, err)
	}

	if !taken {
		return fmt.Errorf("%w: %s", errCaddyLockNotTaken, path)
	}

	if cm.onLockTaken != nil {
		cm.onLockTaken()
	}

	fnErr := locked()

	unlockErr := lock.Unlock()
	if unlockErr != nil {
		unlockErr = fmt.Errorf("release the Caddy lock %s: %w", path, unlockErr)
	}

	return errors.Join(fnErr, unlockErr)
}

// WithCaddyLockHeld takes the host-wide Caddy lock once and runs step with a
// view of this manager whose methods know the lock is held: every call step
// makes through held runs under this one hold, so nothing (a caddy-ban
// reload, another app's deploy) can change the config between two steps.
// The view is the "lock held" token: pass it down, never keep it past step,
// and never hand it to another goroutine. Methods called on cm itself
// inside step still take the lock and so would wait for step to finish.
func (cm *CaddyManager) WithCaddyLockHeld(step func(held *CaddyManager) error) error {
	if cm.lockHeld {
		return step(cm)
	}

	return cm.withCaddyLock(func() error {
		view := *cm
		view.lockHeld = true

		return step(&view)
	})
}
