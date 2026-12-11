//go:build !windows

package caddyban

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestUnreadableListsAreReported: a jail's own list that can't be read
// stops the change, and so does another jail's when the ban file is
// rendered. Neither reloads Caddy.
func TestUnreadableListsAreReported(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("root reads files whatever their mode")
	}

	store := newTestStore(t)

	err := os.MkdirAll(filepath.Join(store.Dir, "caddy"+listExt), dirPerm)
	if err != nil {
		t.Fatal(err)
	}

	err = store.Add("caddy", addr("192.0.2.1"))
	if err == nil || !strings.Contains(err.Error(), "caddy"+listExt) {
		t.Errorf("own list is a directory: %v", err)
	}

	other := filepath.Join(store.Dir, "sshd"+listExt)

	err = os.WriteFile(other, []byte("192.0.2.9\n"), 0o000)
	if err != nil {
		t.Fatal(err)
	}

	err = store.Add("waf", addr("192.0.2.2"))
	if err == nil || !strings.Contains(err.Error(), "read "+other) {
		t.Errorf("another jail's list unreadable: %v", err)
	}

	if store.reloads != 0 {
		t.Errorf("reloaded %d times after failed changes", store.reloads)
	}
}

// TestRunPendingReloadWithoutAUsableMark reloads nothing when the mark
// can't be read, and reports a state dir it can't create.
func TestRunPendingReloadWithoutAUsableMark(t *testing.T) {
	t.Parallel()

	store := newTestStore(t)
	store.Coalesce = &Coalesce{
		Schedule: func() error { return nil },
		Quiet:    time.Second, MaxWait: time.Minute,
		Now:   time.Now,
		Sleep: func(time.Duration) { t.Error("nothing to wait for") },
	}

	// A mark that is a directory is not a pending reload.
	err := os.MkdirAll(filepath.Join(store.Dir, pendingName), dirPerm)
	if err != nil {
		t.Fatal(err)
	}

	err = store.RunPendingReload()
	if err != nil || store.reloads != 0 {
		t.Errorf("err %v, reloads %d", err, store.reloads)
	}

	blocker := filepath.Join(t.TempDir(), "file")

	err = os.WriteFile(blocker, nil, listPerm)
	if err != nil {
		t.Fatal(err)
	}

	store.Dir = filepath.Join(blocker, "caddy-bans")

	err = store.RunPendingReload()
	if err == nil || !strings.HasPrefix(err.Error(), "create ") || store.reloads != 0 {
		t.Errorf("state dir under a file: %v, reloads %d", err, store.reloads)
	}
}
