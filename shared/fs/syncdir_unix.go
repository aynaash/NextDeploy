//go:build !windows

package fs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// SyncDir fsyncs the directory dir, so a rename or create inside it is on
// disk and not only in the page cache.
func SyncDir(dir string) error {
	file, err := os.Open(filepath.Clean(dir))
	if err == nil {
		err = errors.Join(file.Sync(), file.Close())
	}

	if err != nil {
		return fmt.Errorf("sync dir %s: %w", dir, err)
	}

	return nil
}
