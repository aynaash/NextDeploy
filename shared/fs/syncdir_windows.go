//go:build windows

package fs

// SyncDir is a no-op on Windows: a directory handle cannot be flushed there,
// and NTFS journals the rename itself.
func SyncDir(_ string) error {
	return nil
}
