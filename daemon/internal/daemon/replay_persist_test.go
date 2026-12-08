package daemon

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Seen nonces lived only in memory, so a captured signed command could be
// replayed once the daemon restarted (self-update, crash) inside its
// 5-minute window. They are nowSec persisted and reloaded.
func TestReplayGuardRemembersNoncesAcrossRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "replay-nonces.json")
	nowSec := time.Now().Unix()

	first := NewPersistentReplayGuard(5*time.Minute, path)

	err := first.Check(nowSec, "nonce-1")
	if err != nil {
		t.Fatal(err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("nonce file not written: %v", err)
	}

	if info.Mode().Perm() != 0o600 {
		t.Errorf("nonce file mode = %v, want 0600", info.Mode().Perm())
	}

	restarted := NewPersistentReplayGuard(5*time.Minute, path)

	err = restarted.Check(nowSec, "nonce-1")
	if !errors.Is(err, errReplayNonceReused) {
		t.Fatalf("replay after restart = %v, want errReplayNonceReused", err)
	}

	err = restarted.Check(nowSec, "nonce-2")
	if err != nil {
		t.Fatalf("fresh nonce after restart = %v", err)
	}
}

// Expired entries are dropped on load, and a corrupt file only costs the
// memory of past nonces, never availability.
func TestReplayGuardLoadSkipsExpiredAndCorrupt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "replay-nonces.json")
	oldSec := time.Now().Add(-time.Hour).Unix()

	err := os.WriteFile(path, []byte(fmt.Sprintf(`{"stale":%d}`, oldSec)), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	guard := NewPersistentReplayGuard(5*time.Minute, path)
	if len(guard.seen) != 0 {
		t.Errorf("expired nonce loaded: %v", guard.seen)
	}

	err = os.WriteFile(path, []byte("{not json"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	guard = NewPersistentReplayGuard(5*time.Minute, path)

	err = guard.Check(time.Now().Unix(), "n")
	if err != nil {
		t.Fatalf("corrupt nonce file blocked commands: %v", err)
	}
}
