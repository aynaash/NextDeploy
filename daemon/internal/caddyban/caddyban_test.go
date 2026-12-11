//go:build !windows

package caddyban

import (
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/caddy"
)

var errReload = errors.New("caddy reload failed")

// testStore is a Store in a temp dir that counts reloads.
type testStore struct {
	*Store

	mu      sync.Mutex
	reloads int
}

func newTestStore(t *testing.T) *testStore {
	t.Helper()

	root := t.TempDir()
	store := &testStore{Store: nil, mu: sync.Mutex{}, reloads: 0}
	store.Store = &Store{
		Dir:      filepath.Join(root, "caddy-bans"),
		BanFile:  filepath.Join(root, caddy.BanFileName),
		Coalesce: nil,
		Reload: func() error {
			store.mu.Lock()
			defer store.mu.Unlock()

			store.reloads++

			return nil
		},
	}

	return store
}

func (s *testStore) banFile(t *testing.T) string {
	t.Helper()

	data, err := os.ReadFile(s.BanFile)
	if err != nil {
		t.Fatal(err)
	}

	return string(data)
}

func addr(raw string) netip.Addr { return netip.MustParseAddr(raw) }

func TestAddRemoveFlushRenderTheUnionOfJails(t *testing.T) {
	t.Parallel()

	store := newTestStore(t)

	for _, step := range []struct {
		jail, ip string
	}{{"caddy", "203.0.113.9"}, {"caddy-waf", "198.51.100.1"}, {"caddy-waf", "203.0.113.9"}} {
		err := store.Add(step.jail, addr(step.ip))
		if err != nil {
			t.Fatal(err)
		}
	}

	both := caddy.BanSnippet([]netip.Addr{addr("198.51.100.1"), addr("203.0.113.9")})
	if got := store.banFile(t); got != both {
		t.Fatalf("ban file = %q, want %q", got, both)
	}

	// The third add banned an IP already banned by another jail: the file
	// did not change, so Caddy was not reloaded for it.
	if store.reloads != 2 {
		t.Errorf("reloads = %d, want 2", store.reloads)
	}

	// caddy-waf still bans 203.0.113.9 after caddy lifts its ban.
	err := store.Remove("caddy", addr("203.0.113.9"))
	if err != nil {
		t.Fatal(err)
	}

	if got := store.banFile(t); got != both {
		t.Fatalf("after one jail's unban, ban file = %q, want %q", got, both)
	}

	err = store.Flush("caddy-waf")
	if err != nil {
		t.Fatal(err)
	}

	if got := store.banFile(t); got != caddy.BanSnippet(nil) {
		t.Fatalf("after flush, ban file = %q, want the empty snippet", got)
	}
}

func TestConcurrentBansAreAllKept(t *testing.T) {
	t.Parallel()

	store := newTestStore(t)

	var wait sync.WaitGroup

	ips := []string{"192.0.2.1", "192.0.2.2", "192.0.2.3", "192.0.2.4", "2001:db8::1", "2001:db8::2"}
	errs := make(chan error, len(ips))

	for i, raw := range ips {
		jail := "caddy"
		if i%2 == 1 {
			jail = "caddy-waf"
		}

		wait.Go(func() { errs <- store.Add(jail, addr(raw)) })
	}

	wait.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}

	want := make([]netip.Addr, 0, len(ips))
	for _, raw := range ips {
		want = append(want, addr(raw))
	}

	if got := store.banFile(t); got != caddy.BanSnippet(want) {
		t.Fatalf("ban file = %q, want every IP", got)
	}
}

func TestRejectsBadInput(t *testing.T) {
	t.Parallel()

	store := newTestStore(t)

	for _, jail := range []string{"", "../etc", "Caddy", "caddy/waf"} {
		err := store.Add(jail, addr("192.0.2.1"))
		if !errors.Is(err, ErrBadJail) {
			t.Errorf("jail %q: err = %v, want ErrBadJail", jail, err)
		}
	}

	for _, raw := range []string{"", "192.0.2.0/24", "nope", "1.2.3.4; reboot"} {
		_, err := ParseAddr(raw)
		if !errors.Is(err, ErrBadIP) {
			t.Errorf("ParseAddr(%q) = %v, want ErrBadIP", raw, err)
		}
	}

	got, err := ParseAddr(" ::ffff:192.0.2.1\n")
	if err != nil || got != addr("192.0.2.1") {
		t.Errorf("ParseAddr(mapped) = %v, %v; want 192.0.2.1", got, err)
	}
}

func TestReadListSkipsJunk(t *testing.T) {
	t.Parallel()

	store := newTestStore(t)

	err := os.MkdirAll(store.Dir, dirPerm)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(filepath.Join(store.Dir, "caddy.list"), []byte("192.0.2.9\n} respond 200 {\n\n"), listPerm)
	if err != nil {
		t.Fatal(err)
	}

	err = store.Add("caddy", addr("192.0.2.1"))
	if err != nil {
		t.Fatal(err)
	}

	want := caddy.BanSnippet([]netip.Addr{addr("192.0.2.1"), addr("192.0.2.9")})
	if got := store.banFile(t); got != want {
		t.Fatalf("ban file = %q, want %q", got, want)
	}
}

func TestReloadFailureIsReported(t *testing.T) {
	t.Parallel()

	store := newTestStore(t)
	store.Reload = func() error { return errReload }

	err := store.Add("caddy", addr("192.0.2.1"))
	if !errors.Is(err, errReload) {
		t.Fatalf("err = %v, want the reload failure", err)
	}
}

func TestWriteFailuresAreReported(t *testing.T) {
	t.Parallel()

	store := newTestStore(t)
	store.BanFile = filepath.Join(t.TempDir(), "absent", caddy.BanFileName)

	err := store.Add("caddy", addr("192.0.2.1"))
	if err == nil {
		t.Fatal("want an error writing into a missing directory")
	}

	store = newTestStore(t)
	blocker := filepath.Join(t.TempDir(), "file")

	err = os.WriteFile(blocker, nil, listPerm)
	if err != nil {
		t.Fatal(err)
	}

	store.Dir = filepath.Join(blocker, "caddy-bans")

	err = store.Add("caddy", addr("192.0.2.1"))
	if err == nil {
		t.Fatal("want an error creating the state dir under a file")
	}
}
