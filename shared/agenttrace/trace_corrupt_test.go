package agenttrace

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestRecordEventQuarantinesCorruptHistory(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, NextDeployTraceDir)
	mkdirAll(t, dir)

	const corrupt = "[{broken"

	writeFile(t, filepath.Join(dir, EventsFile), corrupt)

	err := RecordEvent(root, shipEventPtr("https://fresh.dev"))
	if err != nil {
		t.Fatalf("RecordEvent: %v", err)
	}

	moved, err := filepath.Glob(filepath.Join(dir, EventsFile+corruptSuffix+"*"))
	if err != nil || len(moved) != 1 {
		t.Fatalf("quarantined files = %v, err %v; want one", moved, err)
	}

	kept, err := os.ReadFile(moved[0])
	if err != nil || string(kept) != corrupt {
		t.Errorf("quarantined content = %q, err %v; want the corrupt history", kept, err)
	}

	events, err := ReadEvents(root)
	if err != nil || len(events) != 1 || events[0].LiveURL != "https://fresh.dev" {
		t.Errorf("events = %+v, err %v", events, err)
	}
}

func TestRecordEventFailsWhenCorruptHistoryCannotMove(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}

	root := t.TempDir()
	dir := filepath.Join(root, NextDeployTraceDir)
	mkdirAll(t, dir)

	const corrupt = "[{broken"

	path := filepath.Join(dir, EventsFile)
	writeFile(t, path, corrupt)

	// Read and traverse, no write: the rename aside fails.
	err := os.Chmod(dir, 0o500) //nolint:gosec // G302: a directory needs x; this test drops only w.
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		//nolint:gosec // G302: restoring write so t.TempDir cleanup can remove it.
		chmodErr := os.Chmod(dir, 0o700)
		if chmodErr != nil {
			t.Error(chmodErr)
		}
	})

	err = RecordEvent(root, shipEventPtr(""))
	if err == nil || !strings.Contains(err.Error(), "move corrupt events aside") {
		t.Errorf("err = %v, want the quarantine failure", err)
	}

	kept, err := os.ReadFile(filepath.Clean(path))
	if err != nil || string(kept) != corrupt {
		t.Errorf("events.json = %q, err %v; want it untouched", kept, err)
	}
}

func TestRecordEventFailsOnUnreadableHistory(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, NextDeployTraceDir)
	mkdirAll(t, filepath.Join(dir, EventsFile))

	err := RecordEvent(root, shipEventPtr(""))
	if err == nil {
		t.Fatal("RecordEvent replaced an unreadable events.json; want an error")
	}
}

func TestRecordEventBoundsHistory(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, NextDeployTraceDir)
	mkdirAll(t, dir)

	full := make([]HandoffEvent, maxRecordedEvents)
	for i := range full {
		full[i] = shipEvent("https://old.dev/" + strconv.Itoa(i))
	}

	data, err := json.Marshal(full)
	if err != nil {
		t.Fatal(err)
	}

	writeFile(t, filepath.Join(dir, EventsFile), string(data))

	err = RecordEvent(root, shipEventPtr("https://new.dev"))
	if err != nil {
		t.Fatalf("RecordEvent: %v", err)
	}

	events, err := ReadEvents(root)
	if err != nil {
		t.Fatal(err)
	}

	if len(events) != maxRecordedEvents {
		t.Fatalf("len(events) = %d, want %d", len(events), maxRecordedEvents)
	}

	if events[0].LiveURL != "https://old.dev/1" || events[len(events)-1].LiveURL != "https://new.dev" {
		t.Errorf("kept %q .. %q; want the oldest dropped", events[0].LiveURL, events[len(events)-1].LiveURL)
	}
}

func TestBoundEventsKeepsShortHistory(t *testing.T) {
	events := []HandoffEvent{shipEvent("a"), shipEvent("b")}
	if got := boundEvents(events); len(got) != 2 {
		t.Errorf("boundEvents dropped events: %d left", len(got))
	}
}

func TestQuarantineEventsMissingFile(t *testing.T) {
	_, err := quarantineEvents(t.TempDir())
	if err == nil {
		t.Error("quarantineEvents succeeded with no events.json")
	}
}

// TestRecordEventReplacesFile pins the atomic write: events.json is renamed
// over, never truncated in place, so a crash leaves the old history whole.
func TestRecordEventReplacesFile(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, NextDeployTraceDir)
	mkdirAll(t, dir)

	path := filepath.Join(dir, EventsFile)
	writeFile(t, path, "[]")

	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	link := filepath.Join(dir, "old-link")

	err = os.Link(path, link)
	if err != nil {
		t.Fatal(err)
	}

	err = RecordEvent(root, shipEventPtr(""))
	if err != nil {
		t.Fatalf("RecordEvent: %v", err)
	}

	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	if os.SameFile(before, after) {
		t.Error("RecordEvent wrote events.json in place; want a rename over it")
	}

	kept, err := os.ReadFile(filepath.Clean(link))
	if err != nil || string(kept) != "[]" {
		t.Errorf("old file = %q, err %v", kept, err)
	}
}
