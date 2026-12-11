package fs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// AtomicOptions are the optional steps of WriteFileAtomic.
type AtomicOptions struct {
	// TempPattern is the os.CreateTemp pattern of the temp file, created in
	// path's directory. Empty means "."+base(path)+".*".
	TempPattern string
	// Prepare runs on the open temp file after the data is written and the
	// mode is set, before it is synced: to set its group, for example.
	Prepare func(file *os.File) error
	// Check runs on the synced, closed temp file before the rename. An error
	// leaves path as it was.
	Check func(tmpPath string) error
}

// WriteFileAtomic replaces path with data so a reader, or a crash, never
// sees a partial file: it writes a new temp file beside path (O_EXCL, so
// never through a planted link), sets perm, fsyncs it, renames it over path
// and fsyncs the directory so the rename itself survives a power loss. On
// any error the temp file is removed and path is left as it was.
func WriteFileAtomic(path string, data []byte, perm os.FileMode, opts AtomicOptions) error {
	dir := filepath.Dir(path)

	pattern := opts.TempPattern
	if pattern == "" {
		pattern = "." + filepath.Base(path) + ".*"
	}

	tmp, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}

	tmpPath := tmp.Name()

	err = errors.Join(fillSynced(tmp, data, perm, opts.Prepare), tmp.Close())

	if err == nil && opts.Check != nil {
		err = opts.Check(tmpPath)
	}

	if err == nil {
		err = os.Rename(tmpPath, path)
	}

	if err != nil {
		return errors.Join(fmt.Errorf("write %s: %w", path, err), removeIfPresent(tmpPath))
	}

	err = SyncDir(dir)
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}

	return nil
}

// fillSynced writes data to file, sets perm, runs prepare and fsyncs it,
// stopping at the first step that fails.
func fillSynced(file *os.File, data []byte, perm os.FileMode, prepare func(*os.File) error) error {
	_, err := file.Write(data)
	if err == nil {
		err = file.Chmod(perm)
	}

	if err == nil && prepare != nil {
		err = prepare(file)
	}

	if err == nil {
		err = file.Sync()
	}

	if err != nil {
		return fmt.Errorf("temp file: %w", err)
	}

	return nil
}

// removeIfPresent removes path; a path already gone is not an error.
func removeIfPresent(path string) error {
	err := os.Remove(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", path, err)
	}

	return nil
}
