//go:build !windows

// Package caddyban keeps fail2ban's bans for Caddy: each jail's banned IPs in
// a list under Dir, and their union rendered to Caddy's ban file (see
// caddy.BanSnippet), which every generated site imports.
//
// fail2ban runs `nextdeployd caddy-ban` for every ban and unban, and different
// jails run their actions at the same time, so every change holds an
// exclusive lock on Dir while it reads and rewrites.
//
// Reloads are coalesced (see Coalesce): a fail2ban restart replays every
// active ban one action at a time, and a Caddy reload per ban would re-adapt
// the config hundreds of times in a row.
package caddyban

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/aynaash/nextdeploy/v2/shared/caddy"
)

// DefaultDir holds one list of banned IPs per jail.
const DefaultDir = "/var/lib/nextdeploy/caddy-bans"

const (
	listExt  = ".list"
	lockName = ".lock"
	// reloadLockName serializes reloads, so an older load can never finish
	// after a newer one.
	reloadLockName = ".reload.lock"
	// pendingName marks a scheduled reload. Its content is when the first
	// unreloaded change happened, its mtime when the latest one did.
	pendingName = ".reload-pending"

	dirPerm  os.FileMode = 0o700
	listPerm os.FileMode = 0o600
	// banFilePerm lets the caddy user read the ban file on reload.
	banFilePerm os.FileMode = 0o644
)

var (
	// ErrBadJail is a jail name that could escape Dir or is not one fail2ban
	// would use.
	ErrBadJail = errors.New("jail name must be lowercase letters, digits, '-' or '_'")
	// ErrBadIP is an argument that is not an IP address.
	ErrBadIP = errors.New("not an IP address")

	jailRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
)

// Store is the ban state on one host.
type Store struct {
	// Dir holds the per-jail lists and the lock.
	Dir string
	// BanFile is the Caddy file the union of all lists is rendered to.
	BanFile string
	// Reload makes Caddy load BanFile. It runs only when BanFile changed.
	Reload func() error
	// Coalesce, when set, defers Reload to one background run per burst of
	// changes. Nil reloads inline on every change.
	Coalesce *Coalesce
}

// Coalesce batches reloads. A change that finds no reload pending marks one
// and calls Schedule, which must start RunPendingReload in another process
// and return at once; a change that finds one pending only refreshes the
// mark. RunPendingReload waits until no change has come for Quiet (but never
// longer than MaxWait after the first), clears the mark, then reloads once.
//
// Clearing the mark before reloading is what makes it safe: a change after
// the clear schedules a fresh reload, and a change before it is in the file
// the reload reads.
type Coalesce struct {
	// Schedule starts RunPendingReload in the background.
	Schedule func() error
	// Quiet is how long changes must stop before the reload.
	Quiet time.Duration
	// MaxWait caps the wait, so a steady stream of bans still lands. A mark
	// older than twice MaxWait belongs to a reloader that died, and the next
	// change schedules a new one.
	MaxWait time.Duration
	// Now and Sleep are the clock; tests replace them.
	Now   func() time.Time
	Sleep func(time.Duration)
}

// reloadState is what RunPendingReload found under the lock.
type reloadState int

const (
	// reloadNone: no mark, another reloader already took it.
	reloadNone reloadState = iota
	// reloadWait: changes are still coming.
	reloadWait
	// reloadNow: the mark is cleared and this run reloads.
	reloadNow
)

// Add bans addr for jail.
func (s *Store) Add(jail string, addr netip.Addr) error {
	return s.change(jail, func(list []netip.Addr) []netip.Addr {
		return append(list, addr.Unmap())
	})
}

// Remove lifts jail's ban on addr. Another jail's ban on it stays.
func (s *Store) Remove(jail string, addr netip.Addr) error {
	return s.change(jail, func(list []netip.Addr) []netip.Addr {
		return slices.DeleteFunc(list, func(a netip.Addr) bool { return a == addr.Unmap() })
	})
}

// Flush lifts every ban jail holds (fail2ban's actionflush, on stop).
func (s *Store) Flush(jail string) error {
	return s.change(jail, func([]netip.Addr) []netip.Addr { return nil })
}

// ParseAddr parses an IP argument from fail2ban.
func ParseAddr(raw string) (netip.Addr, error) {
	addr, err := netip.ParseAddr(strings.TrimSpace(raw))
	if err != nil {
		return netip.Addr{}, fmt.Errorf("%w: %q", ErrBadIP, raw)
	}

	return addr.Unmap(), nil
}

// RunPendingReload is the background half of Coalesce (`nextdeployd
// caddy-ban reload`): it waits for the bans to go quiet, then reloads once.
func (s *Store) RunPendingReload() error {
	if s.Coalesce == nil {
		return nil
	}

	for {
		state, wait, err := s.claimReload()
		if err != nil {
			return err
		}

		if state == reloadNow {
			return s.reloadSerialized()
		}

		if state == reloadNone {
			return nil
		}

		s.Coalesce.Sleep(wait)
	}
}

// reloadSerialized runs Reload under the reload lock. Reload reads the ban
// file when it runs, so of two reloaders the one that goes second always
// loads the newer file.
func (s *Store) reloadSerialized() (err error) {
	unlock, err := s.lock(reloadLockName)
	if err != nil {
		return err
	}

	defer func() { err = errors.Join(err, unlock()) }()

	return s.Reload()
}

// claimReload reads the mark under the lock and clears it once the wait is
// over.
func (s *Store) claimReload() (state reloadState, wait time.Duration, err error) {
	err = os.MkdirAll(s.Dir, dirPerm)
	if err != nil {
		return reloadNone, 0, fmt.Errorf("create %s: %w", s.Dir, err)
	}

	unlock, err := s.lock(lockName)
	if err != nil {
		return reloadNone, 0, err
	}

	defer func() { err = errors.Join(err, unlock()) }()

	first, last, found := s.readPending()
	if !found {
		return reloadNone, 0, nil
	}

	now := s.Coalesce.Now()

	wait = min(last.Add(s.Coalesce.Quiet).Sub(now), first.Add(s.Coalesce.MaxWait).Sub(now))
	if wait > 0 {
		return reloadWait, wait, nil
	}

	err = os.Remove(s.pendingPath())
	if err != nil {
		return reloadNone, 0, fmt.Errorf("clear reload mark: %w", err)
	}

	return reloadNow, 0, nil
}

// requestReload reloads Caddy now, or with Coalesce marks the change and
// schedules a reload unless a live one is already pending. Callers hold the
// lock.
func (s *Store) requestReload() error {
	if s.Coalesce == nil {
		return s.Reload()
	}

	now := s.Coalesce.Now()
	path := s.pendingPath()

	first, _, found := s.readPending()
	if found && now.Sub(first) < 2*s.Coalesce.MaxWait {
		err := os.Chtimes(path, now, now)
		if err != nil {
			return fmt.Errorf("refresh reload mark: %w", err)
		}

		return nil
	}

	err := writeAtomic(path, strconv.FormatInt(now.UnixNano(), 10)+"\n", listPerm)
	if err != nil {
		return err
	}

	err = os.Chtimes(path, now, now)
	if err != nil {
		return fmt.Errorf("date reload mark: %w", err)
	}

	err = s.Coalesce.Schedule()
	if err != nil {
		// No reloader will clear the mark: drop it and reload inline, so the
		// ban still lands.
		removeErr := os.Remove(path)

		return errors.Join(fmt.Errorf("schedule reload: %w", err), removeErr, s.Reload())
	}

	return nil
}

// readPending reads the reload mark: when the first and the latest
// unreloaded change happened.
func (s *Store) readPending() (first, last time.Time, found bool) {
	path := s.pendingPath()

	info, err := os.Stat(path)
	if err != nil {
		return time.Time{}, time.Time{}, false
	}

	// #nosec G304 -- the mark lives in Dir, which is fixed in production.
	data, err := os.ReadFile(path)
	if err != nil {
		return time.Time{}, time.Time{}, false
	}

	nanos, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		// A torn or hand-edited mark: treat it as old, so it is replaced.
		return time.Time{}, info.ModTime(), true
	}

	return time.Unix(0, nanos), info.ModTime(), true
}

func (s *Store) pendingPath() string { return filepath.Join(s.Dir, pendingName) }

// change applies edit to jail's list under the lock, renders the ban file
// and asks for a reload if the file changed.
func (s *Store) change(jail string, edit func([]netip.Addr) []netip.Addr) (err error) {
	if !jailRe.MatchString(jail) {
		return fmt.Errorf("%w: %q", ErrBadJail, jail)
	}

	err = os.MkdirAll(s.Dir, dirPerm)
	if err != nil {
		return fmt.Errorf("create %s: %w", s.Dir, err)
	}

	unlock, err := s.lock(lockName)
	if err != nil {
		return err
	}

	defer func() { err = errors.Join(err, unlock()) }()

	listPath := filepath.Join(s.Dir, jail+listExt)

	list, err := readList(listPath)
	if err != nil {
		return err
	}

	err = writeAtomic(listPath, formatList(edit(list)), listPerm)
	if err != nil {
		return err
	}

	return s.render()
}

// render writes the union of every jail's list to BanFile and asks for a
// reload when that changed the file.
func (s *Store) render() error {
	entries, err := os.ReadDir(s.Dir)
	if err != nil {
		return fmt.Errorf("read %s: %w", s.Dir, err)
	}

	var all []netip.Addr

	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), listExt) {
			continue
		}

		list, readErr := readList(filepath.Join(s.Dir, entry.Name()))
		if readErr != nil {
			return readErr
		}

		all = append(all, list...)
	}

	want := caddy.BanSnippet(all)

	// #nosec G304 -- BanFile is fixed in production; only tests change it.
	have, err := os.ReadFile(s.BanFile)
	if err == nil && string(have) == want {
		return nil
	}

	err = writeAtomic(s.BanFile, want, banFilePerm)
	if err != nil {
		return err
	}

	return s.requestReload()
}

// lock takes an exclusive flock on the named file in Dir until unlock is
// called.
func (s *Store) lock(name string) (unlock func() error, err error) {
	path := filepath.Join(s.Dir, name)

	// #nosec G304 -- the lock lives in Dir, which is fixed in production.
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, listPerm)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}

	err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX)
	if err != nil {
		closeErr := file.Close()

		return nil, errors.Join(fmt.Errorf("lock %s: %w", path, err), closeErr)
	}

	// Closing the file releases the flock.
	return func() error {
		closeErr := file.Close()
		if closeErr != nil {
			return fmt.Errorf("unlock %s: %w", path, closeErr)
		}

		return nil
	}, nil
}

// readList reads one jail's list. A missing list is empty; a line that is not
// an IP is skipped, so a hand edit cannot break Caddy's config.
func readList(path string) ([]netip.Addr, error) {
	// #nosec G304 -- the path is built from Dir and a validated jail name.
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}

	var list []netip.Addr

	for line := range strings.SplitSeq(string(data), "\n") {
		addr, parseErr := ParseAddr(line)
		if parseErr == nil {
			list = append(list, addr)
		}
	}

	return list, nil
}

// formatList is a list file: one address per line, sorted, no duplicates.
func formatList(list []netip.Addr) string {
	sorted := slices.Clone(list)
	slices.SortFunc(sorted, func(a, b netip.Addr) int { return a.Compare(b) })
	sorted = slices.Compact(sorted)

	var builder strings.Builder

	for _, addr := range sorted {
		builder.WriteString(addr.String())
		builder.WriteString("\n")
	}

	return builder.String()
}

// writeAtomic replaces path with content in one rename, so Caddy never
// reads a half-written file.
func writeAtomic(path, content string, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}

	tmpName := tmp.Name()

	_, err = tmp.WriteString(content)
	if err == nil {
		err = tmp.Chmod(perm)
	}

	closeErr := tmp.Close()
	if err == nil {
		err = closeErr
	}

	if err == nil {
		err = os.Rename(tmpName, path)
	}

	if err != nil {
		removeErr := os.Remove(tmpName)

		return errors.Join(fmt.Errorf("write %s: %w", path, err), removeErr)
	}

	return nil
}
