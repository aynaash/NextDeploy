//go:build !windows

package caddyban

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v2/shared/caddy"
)

const (
	testQuiet   = 2 * time.Second
	testMaxWait = 30 * time.Second
)

var errSchedule = errors.New("systemd-run failed")

// coalescedStore is a testStore with a fake clock that counts schedules and
// records the ban file each reload saw.
type coalescedStore struct {
	*testStore

	clock     time.Time
	schedules int
	reloaded  []string
	// duringSleep runs on each Sleep, after the clock moves: a ban arriving
	// while the reloader waits.
	duringSleep func()
}

func newCoalescedStore(t *testing.T) *coalescedStore {
	t.Helper()

	store := &coalescedStore{
		testStore:   newTestStore(t),
		clock:       time.Unix(1_800_000_000, 0),
		schedules:   0,
		reloaded:    nil,
		duringSleep: nil,
	}
	store.Reload = func() error {
		store.reloaded = append(store.reloaded, store.banFile(t))

		return nil
	}
	store.Coalesce = &Coalesce{
		Schedule: func() error {
			store.schedules++

			return nil
		},
		Quiet:   testQuiet,
		MaxWait: testMaxWait,
		Now:     func() time.Time { return store.clock },
		Sleep: func(wait time.Duration) {
			store.clock = store.clock.Add(wait)
			if store.duringSleep != nil {
				store.duringSleep()
			}
		},
	}

	return store
}

// testAddr is the nth distinct test address.
func testAddr(n int) netip.Addr {
	return netip.MustParseAddr(fmt.Sprintf("192.0.%d.%d", 2+n/250, n%250))
}

func (s *coalescedStore) ban(t *testing.T, jail string, n int) {
	t.Helper()

	err := s.Add(jail, testAddr(n))
	if err != nil {
		t.Fatal(err)
	}
}

func (s *coalescedStore) runReloader(t *testing.T) {
	t.Helper()

	err := s.RunPendingReload()
	if err != nil {
		t.Fatal(err)
	}
}

// TestRestoringHundredsOfBansReloadsOnce is fail2ban starting up: every
// active ban replayed one action at a time costs one schedule and one reload.
func TestRestoringHundredsOfBansReloadsOnce(t *testing.T) {
	t.Parallel()

	store := newCoalescedStore(t)

	for n := range 500 {
		store.ban(t, []string{"caddy", "caddy-waf"}[n%2], n)
		store.clock = store.clock.Add(10 * time.Millisecond)
	}

	if store.schedules != 1 || len(store.reloaded) != 0 {
		t.Fatalf("schedules=%d reloads=%d during the burst, want 1 and 0", store.schedules, len(store.reloaded))
	}

	store.runReloader(t)

	if len(store.reloaded) != 1 || store.reloaded[0] != store.banFile(t) {
		t.Fatalf("reloads = %d, want 1 of the final file", len(store.reloaded))
	}

	_, err := os.Stat(filepath.Join(store.Dir, pendingName))
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("reload mark left behind: %v", err)
	}

	// A second reloader (a duplicate schedule) finds nothing to do.
	store.runReloader(t)

	if len(store.reloaded) != 1 {
		t.Errorf("reloads = %d after a spare reloader, want 1", len(store.reloaded))
	}
}

// TestReloaderWaitsForQuiet: bans that keep arriving while the reloader
// waits push the reload back, and it still loads the last of them.
func TestReloaderWaitsForQuiet(t *testing.T) {
	t.Parallel()

	store := newCoalescedStore(t)
	store.ban(t, "caddy", 0)

	more := 3
	store.duringSleep = func() {
		if more > 0 {
			store.ban(t, "caddy", 10+more)
			more--
		}
	}

	store.runReloader(t)

	if store.schedules != 1 || len(store.reloaded) != 1 || store.reloaded[0] != store.banFile(t) {
		t.Fatalf("schedules=%d reloads=%d, want one reload of the final file", store.schedules, len(store.reloaded))
	}
}

// TestSteadyBansStillReloadByMaxWait: a ban every second never goes quiet,
// so MaxWait forces the reload.
func TestSteadyBansStillReloadByMaxWait(t *testing.T) {
	t.Parallel()

	store := newCoalescedStore(t)
	start := store.clock
	store.ban(t, "caddy", 0)

	banned := 0
	store.Coalesce.Sleep = func(wait time.Duration) {
		for wait > 0 {
			step := min(wait, time.Second)
			store.clock = store.clock.Add(step)
			wait -= step
			banned++
			store.ban(t, "caddy", banned)
		}
	}

	store.runReloader(t)

	if len(store.reloaded) != 1 {
		t.Fatalf("reloads = %d, want 1", len(store.reloaded))
	}

	if waited := store.clock.Sub(start); waited < testMaxWait || waited > testMaxWait+testQuiet {
		t.Errorf("reloaded after %v, want about MaxWait (%v)", waited, testMaxWait)
	}
}

// TestBanAfterTheClaimSchedulesAgain: the reloader clears the mark before
// reloading, so a ban that lands during the reload is not lost.
func TestBanAfterTheClaimSchedulesAgain(t *testing.T) {
	t.Parallel()

	store := newCoalescedStore(t)
	store.ban(t, "caddy", 0)
	store.clock = store.clock.Add(testQuiet)

	reload := store.Reload
	store.Reload = func() error {
		store.ban(t, "caddy", 1)

		return reload()
	}

	store.runReloader(t)

	if store.schedules != 2 {
		t.Fatalf("schedules = %d, want a second one for the ban during the reload", store.schedules)
	}
}

// TestStaleMarkIsReplaced: a reloader that died (its mark is older than twice
// MaxWait) must not block bans forever.
func TestStaleMarkIsReplaced(t *testing.T) {
	t.Parallel()

	for name, content := range map[string]string{
		"old":  strconv.FormatInt(time.Unix(1_800_000_000, 0).Add(-3*testMaxWait).UnixNano(), 10),
		"torn": "17",
		"junk": "not a time",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			store := newCoalescedStore(t)

			err := os.MkdirAll(store.Dir, dirPerm)
			if err != nil {
				t.Fatal(err)
			}

			err = os.WriteFile(filepath.Join(store.Dir, pendingName), []byte(content), listPerm)
			if err != nil {
				t.Fatal(err)
			}

			store.ban(t, "caddy", 0)

			if store.schedules != 1 {
				t.Fatalf("schedules = %d, want the stale mark replaced and a reload scheduled", store.schedules)
			}
		})
	}
}

// TestScheduleFailureReloadsInline: when the background reload cannot be
// started the ban still lands, and the failure is reported.
func TestScheduleFailureReloadsInline(t *testing.T) {
	t.Parallel()

	store := newCoalescedStore(t)
	store.Coalesce.Schedule = func() error { return errSchedule }

	err := store.Add("caddy", netip.MustParseAddr("192.0.2.1"))
	if !errors.Is(err, errSchedule) {
		t.Fatalf("err = %v, want the schedule failure", err)
	}

	if len(store.reloaded) != 1 {
		t.Fatalf("reloads = %d, want the inline fallback", len(store.reloaded))
	}

	_, err = os.Stat(filepath.Join(store.Dir, pendingName))
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("mark kept after a failed schedule, so later bans would wait on nobody: %v", err)
	}
}

// TestConcurrentBansAndReloaderLoseNothing races bans from several jails
// against reloaders: once all are done, the last reload saw the final file.
func TestConcurrentBansAndReloaderLoseNothing(t *testing.T) {
	t.Parallel()

	const concurrentBans = 40

	store := newTestStore(t)

	var (
		reloadMu  sync.Mutex
		reloaded  string
		scheduled sync.WaitGroup
		// One result per ban plus at most one per scheduled reload (each
		// Add schedules at most once). Nothing drains errs until every
		// goroutine is done, so a smaller buffer deadlocked whenever more
		// than 24 reloads got scheduled, which a loaded machine produced.
		errs = make(chan error, 2*concurrentBans)
	)

	store.Reload = func() error {
		data, err := os.ReadFile(store.BanFile)
		if err != nil {
			return fmt.Errorf("read ban file: %w", err)
		}

		reloadMu.Lock()
		reloaded = string(data)
		reloadMu.Unlock()

		return nil
	}
	store.Coalesce = &Coalesce{
		Schedule: func() error {
			scheduled.Go(func() { errs <- store.RunPendingReload() })

			return nil
		},
		Quiet:   time.Millisecond,
		MaxWait: 50 * time.Millisecond,
		Now:     time.Now,
		Sleep:   time.Sleep,
	}

	var bans sync.WaitGroup

	for n := range concurrentBans {
		bans.Go(func() {
			errs <- store.Add([]string{"caddy", "caddy-waf", "sshd-web"}[n%3], testAddr(n))
		})
	}

	bans.Wait()
	scheduled.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}

	want := make([]netip.Addr, 0, concurrentBans)
	for n := range concurrentBans {
		want = append(want, testAddr(n))
	}

	if reloaded != caddy.BanSnippet(want) {
		t.Fatalf("last reload did not see every ban:\n%s", reloaded)
	}
}
