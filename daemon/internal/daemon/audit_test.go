package daemon

import (
	"bufio"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// captureAuditFixtureLog redirects the standard logger for one test. Tests
// that use it must not run in parallel.
func captureAuditFixtureLog(t *testing.T) *synchronizedBuffer {
	t.Helper()

	logs := new(synchronizedBuffer)
	previousWriter, previousFlags := log.Writer(), log.Flags()

	log.SetOutput(logs)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(previousWriter)
		log.SetFlags(previousFlags)
	})

	return logs
}

func readAuditFixtureEntries(t *testing.T, path string) []AuditEntry {
	t.Helper()

	file, err := os.Open(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}

	defer func() {
		closeErr := file.Close()
		if closeErr != nil {
			t.Error(closeErr)
		}
	}()

	var entries []AuditEntry

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		var entry AuditEntry

		err = json.Unmarshal(scanner.Bytes(), &entry)
		if err != nil {
			t.Fatalf("audit line %q: %v", scanner.Text(), err)
		}

		entries = append(entries, entry)
	}

	return entries
}

func TestAuditLoggerAppendsJSONLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logs", "audit.log")
	logger := NewAuditLogger(path)

	fixed := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	logger.Log(&AuditEntry{
		Timestamp: fixed, CommandType: "ship", ClientIdentity: "local-unix-socket",
		Result: "true", ErrorDetails: "", Args: nil,
	})
	unstamped := &AuditEntry{
		Timestamp: time.Time{}, CommandType: "status", ClientIdentity: "10.0.0.1:5555",
		Result: "false", ErrorDetails: "boom", Args: map[string]any{"appName": "shop"},
	}
	logger.Log(unstamped)

	// Log stamps the written record, not the caller's entry.
	if !unstamped.Timestamp.IsZero() {
		t.Errorf("Log modified the caller's entry: %v", unstamped.Timestamp)
	}

	entries := readAuditFixtureEntries(t, path)
	if len(entries) != 2 {
		t.Fatalf("entries = %+v, want 2", entries)
	}

	if !entries[0].Timestamp.Equal(fixed) || entries[0].CommandType != "ship" {
		t.Fatalf("first entry = %+v", entries[0])
	}

	if entries[1].Timestamp.IsZero() || entries[1].ErrorDetails != "boom" {
		t.Fatalf("second entry = %+v (zero timestamps must be filled in)", entries[1])
	}

	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != auditLogFilePerm {
		t.Fatalf("audit log mode = %v, %v", info, err)
	}
}

func TestAuditLoggerReportsFailuresWithoutPanicking(t *testing.T) {
	logs := captureAuditFixtureLog(t)

	blocker := filepath.Join(t.TempDir(), "file")
	mustWriteSidecarFixture(t, blocker, []byte("x"))

	// The directory cannot be created under a regular file.
	logger := NewAuditLogger(filepath.Join(blocker, "logs", "audit.log"))

	if !strings.Contains(logs.String(), "[audit] Error creating audit log directory") {
		t.Fatalf("directory failure not logged: %q", logs.String())
	}

	logger.Log(&AuditEntry{
		Timestamp: time.Time{}, CommandType: "ship", ClientIdentity: "x",
		Result: "true", ErrorDetails: "", Args: nil,
	})

	if !strings.Contains(logs.String(), "[audit] Error opening audit log") {
		t.Fatalf("open failure not logged: %q", logs.String())
	}

	logger.Log(&AuditEntry{
		Timestamp: time.Time{}, CommandType: "ship", ClientIdentity: "x",
		Result: "true", ErrorDetails: "", Args: make(chan int),
	})

	if !strings.Contains(logs.String(), "[audit] Error marshaling audit entry") {
		t.Fatalf("marshal failure not logged: %q", logs.String())
	}
}
