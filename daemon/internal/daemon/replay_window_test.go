package daemon

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A command stampedSec 4 minutes ahead passes the 5-minute skew check until
// t0+9m. The nonce used to be forgotten at t0+5m, so the same signed
// command replayed at t0+6m was accepted a second time.
func TestReplayGuardKeepsFutureStampedNonceForWholeWindow(t *testing.T) {
	const window = 5 * time.Minute

	start := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	clock := start
	guard := NewReplayGuard(window)
	guard.now = func() time.Time { return clock }

	stampedSec := start.Add(4 * time.Minute).Unix()

	err := guard.Check(stampedSec, "future-nonce")
	if err != nil {
		t.Fatalf("first use: %v", err)
	}

	for _, at := range []time.Duration{6 * time.Minute, 8*time.Minute + 59*time.Second, 9 * time.Minute} {
		clock = start.Add(at)

		err = guard.Check(stampedSec, "future-nonce")
		if !errors.Is(err, errReplayNonceReused) {
			t.Fatalf("replay at t0+%v = %v, want errReplayNonceReused", at, err)
		}
	}

	// Past signedAt + window the timestamp itself is rejected, so dropping
	// the nonce there opens no gap.
	clock = start.Add(9*time.Minute + time.Second)

	err = guard.Check(stampedSec, "future-nonce")
	if !errors.Is(err, errReplayTimestampOutside) {
		t.Fatalf("replay at t0+9m1s = %v, want errReplayTimestampOutside", err)
	}

	err = guard.Check(clock.Unix(), "later-nonce")
	if err != nil {
		t.Fatalf("fresh command at t0+9m1s: %v", err)
	}

	if _, kept := guard.seen["future-nonce"]; kept {
		t.Error("nonce outlived the window in which its timestamp is accepted")
	}
}

// A past-stampedSec command is anchored at the receive time, as before.
func TestReplayGuardAnchorsPastStampAtReceiveTime(t *testing.T) {
	start := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	guard := NewReplayGuard(5 * time.Minute)
	guard.now = func() time.Time { return start }

	err := guard.Check(start.Add(-2*time.Minute).Unix(), "past-nonce")
	if err != nil {
		t.Fatal(err)
	}

	if got := guard.seen["past-nonce"]; !got.Equal(start) {
		t.Fatalf("anchor = %v, want receive time %v", got, start)
	}
}

// The persisted anchor is the future timestamp, so a restart inside the
// extended window still refuses the replay.
func TestReplayGuardPersistsFutureAnchor(t *testing.T) {
	path := filepath.Join(t.TempDir(), "replay-nonces.json")
	stampedSec := time.Now().Add(4 * time.Minute).Unix()

	first := NewPersistentReplayGuard(5*time.Minute, path)

	err := first.Check(stampedSec, "n")
	if err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}

	var stored map[string]int64

	err = json.Unmarshal(data, &stored)
	if err != nil {
		t.Fatal(err)
	}

	if stored["n"] != stampedSec {
		t.Fatalf("persisted anchor = %d, want the signed timestamp %d", stored["n"], stampedSec)
	}

	restarted := NewPersistentReplayGuard(5*time.Minute, path)
	restarted.now = func() time.Time { return time.Unix(stampedSec, 0).Add(2 * time.Minute) }

	err = restarted.Check(stampedSec, "n")
	if !errors.Is(err, errReplayNonceReused) {
		t.Fatalf("replay after restart = %v, want errReplayNonceReused", err)
	}
}

func TestLaterOf(t *testing.T) {
	early := time.Unix(100, 0)
	late := time.Unix(200, 0)

	if !laterOf(early, late).Equal(late) || !laterOf(late, early).Equal(late) || !laterOf(late, late).Equal(late) {
		t.Fatal("laterOf did not return the later time")
	}
}
