package bugreport

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	sharedfs "github.com/aynaash/nextdeploy/v3/shared/fs"
)

// LedgerFile records, per project, the reports already filed: one filed
// issue per fingerprint, so an agent looping on the same failure cannot spam.
const LedgerFile = ".nextdeploy/reported.json"

const (
	ledgerDirPerm  os.FileMode = 0o750
	ledgerFilePerm os.FileMode = 0o600
)

// Filed is a report already sent for a fingerprint.
type Filed struct {
	URL        string    `json:"url"`
	ReportedAt time.Time `json:"reported_at"`
}

// readLedger reads the project's ledger. A missing file is an empty ledger;
// one that does not parse is an error, so a broken file cannot reset the
// limit.
func readLedger(dir string) (map[string]Filed, error) {
	path := filepath.Join(dir, LedgerFile)

	data, err := os.ReadFile(filepath.Clean(path))
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]Filed{}, nil
	}

	if err != nil {
		return nil, fmt.Errorf("read %s: %w", LedgerFile, err)
	}

	ledger := map[string]Filed{}

	err = json.Unmarshal(data, &ledger)
	if err != nil {
		return nil, fmt.Errorf("%s is not valid JSON (fix or delete it): %w", LedgerFile, err)
	}

	return ledger, nil
}

// AlreadyFiled returns the report filed for fingerprint in the project, if
// there is one.
func AlreadyFiled(dir, fingerprint string) (Filed, bool, error) {
	ledger, err := readLedger(dir)
	if err != nil {
		return Filed{URL: "", ReportedAt: time.Time{}}, false, err
	}

	filed, found := ledger[fingerprint]

	return filed, found, nil
}

// RecordFiled records in the ledger that fingerprint was filed as issueURL.
func RecordFiled(dir, fingerprint, issueURL string, now time.Time) error {
	ledger, err := readLedger(dir)
	if err != nil {
		return err
	}

	ledger[fingerprint] = Filed{URL: issueURL, ReportedAt: now.UTC()}

	data, err := json.MarshalIndent(ledger, "", "  ")
	if err != nil {
		return fmt.Errorf("encode %s: %w", LedgerFile, err)
	}

	path := filepath.Join(dir, LedgerFile)

	err = os.MkdirAll(filepath.Dir(path), ledgerDirPerm)
	if err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(path), err)
	}

	err = sharedfs.WriteFileAtomic(path, append(data, '\n'), ledgerFilePerm, sharedfs.AtomicOptions{
		TempPattern: "", Prepare: nil, Check: nil,
	})
	if err != nil {
		return fmt.Errorf("write %s: %w", LedgerFile, err)
	}

	return nil
}
