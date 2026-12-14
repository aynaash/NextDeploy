package shared

import (
	"bytes"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v3/shared/sensitive"
)

// The recap is process-wide, so these tests don't run in parallel.

func TestRecap_CollectsWarningsOnceInOrder(t *testing.T) {
	var out bytes.Buffer

	log := New(&out, "", 0, LevelDebug)

	StartRecap()
	log.Info("not a problem")
	log.Warn("cache purge failed: %s", "401")
	log.Error("second\nmore detail on the next line")
	log.Warn("cache purge failed: %s", "401")

	got := StopRecap()
	want := []string{"cache purge failed: 401", "second"}

	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("recap = %q, want %q", got, want)
	}

	log.Warn("after stop")

	if again := StopRecap(); again != nil {
		t.Errorf("a stopped recap must not collect, got %q", again)
	}
}

func TestRecap_StartDropsEarlierEntries(t *testing.T) {
	log := New(&bytes.Buffer{}, "", 0, LevelDebug)

	StartRecap()
	log.Warn("from an earlier run")
	StartRecap()
	log.Warn("this run")

	got := StopRecap()
	if len(got) != 1 || got[0] != "this run" {
		t.Errorf("recap = %q", got)
	}
}

func TestRecap_ScrubsSecrets(t *testing.T) {
	log := New(&bytes.Buffer{}, "", 0, LevelDebug)

	// A value no other test uses, so leaving it registered is harmless.
	marker := strings.Repeat("recap-marker-", 2) + "7f3a9c"

	sensitive.Register("RECAP_TEST_VALUE", marker)

	StartRecap()
	log.Warn("token=%s", marker)

	got := StopRecap()
	if len(got) != 1 || strings.Contains(got[0], marker) {
		t.Errorf("a secret reached the recap: %q", got)
	}
}

func TestRecapEntry(t *testing.T) {
	if got := recapEntry("  \n\n  first  \nsecond"); got != "first" {
		t.Errorf("recapEntry = %q", got)
	}

	if got := recapEntry(" \n "); got != "" {
		t.Errorf("blank message must give no entry, got %q", got)
	}

	long := strings.Repeat("é", recapMaxRunes+5)

	// The entry --json carries is whole; only the printed recap is clipped.
	if got := recapEntry(long); got != long {
		t.Errorf("recapEntry cut a long line to %d runes", len([]rune(got)))
	}

	got := ClipRecapEntry(long)
	if got != strings.Repeat("é", recapMaxRunes)+"…" {
		t.Errorf("long entry not cut at %d runes: %d runes", recapMaxRunes, len([]rune(got)))
	}

	if short := ClipRecapEntry("short"); short != "short" {
		t.Errorf("short entry changed: %q", short)
	}
}
