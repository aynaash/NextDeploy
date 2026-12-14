package bugreport

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLedgerRecordsOneIssuePerFingerprint(t *testing.T) {
	dir := t.TempDir()

	_, found, err := AlreadyFiled(dir, "nd-fp-1")
	if err != nil || found {
		t.Fatalf("empty ledger: found=%v err=%v", found, err)
	}

	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)

	err = RecordFiled(dir, "nd-fp-1", "https://github.com/aynaash/nextdeploy/issues/9", now)
	if err != nil {
		t.Fatal(err)
	}

	filed, found, err := AlreadyFiled(dir, "nd-fp-1")
	if err != nil || !found || filed.URL != "https://github.com/aynaash/nextdeploy/issues/9" || !filed.ReportedAt.Equal(now) {
		t.Fatalf("filed=%+v found=%v err=%v", filed, found, err)
	}

	info, err := os.Stat(filepath.Join(dir, LedgerFile))
	if err != nil || info.Mode().Perm() != ledgerFilePerm {
		t.Fatalf("ledger file mode: %v %v", info, err)
	}
}

func TestLedgerThatDoesNotParseIsAnError(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, LedgerFile, "{not json")

	_, _, err := AlreadyFiled(dir, "nd-fp-1")
	if err == nil || !strings.Contains(err.Error(), "fix or delete it") {
		t.Fatalf("AlreadyFiled = %v", err)
	}

	err = RecordFiled(dir, "nd-fp-1", "u", time.Now())
	if err == nil {
		t.Fatal("RecordFiled overwrote a ledger it could not read")
	}
}

func TestLedgerReadError(t *testing.T) {
	dir := t.TempDir()

	err := os.MkdirAll(filepath.Join(dir, LedgerFile), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	_, _, err = AlreadyFiled(dir, "nd-fp-1")
	if err == nil || !strings.Contains(err.Error(), "read ") {
		t.Fatalf("AlreadyFiled on a directory = %v", err)
	}
}

func TestRecordFiledWriteErrors(t *testing.T) {
	err := RecordFiled(t.TempDir(), "nd-fp-1", "u", time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC))
	if err == nil || !strings.Contains(err.Error(), "encode") {
		t.Errorf("RecordFiled with an unencodable time = %v", err)
	}

	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}

	noMkdir := readOnlyDir(t, t.TempDir())

	err = RecordFiled(noMkdir, "nd-fp-1", "u", time.Now())
	if err == nil || !strings.Contains(err.Error(), "create ") {
		t.Errorf("RecordFiled in a read-only project = %v", err)
	}

	project := t.TempDir()
	readOnlyDir(t, filepath.Join(project, ".nextdeploy"))

	err = RecordFiled(project, "nd-fp-1", "u", time.Now())
	if err == nil || !strings.Contains(err.Error(), "write ") {
		t.Errorf("RecordFiled in a read-only .nextdeploy = %v", err)
	}
}

// readOnlyDir makes dir (creating it) read-only until the test ends.
func readOnlyDir(t *testing.T, dir string) string {
	t.Helper()

	err := os.MkdirAll(dir, 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.Chmod(dir, 0o500) //nolint:gosec // G302: read-only on purpose, so writes fail.
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		chmodErr := os.Chmod(dir, 0o700) //nolint:gosec // G302: undo the read-only mode so TempDir can clean up.
		if chmodErr != nil {
			t.Log(chmodErr)
		}
	})

	return dir
}
