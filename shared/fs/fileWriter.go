// Package fs writes scaffolded files, honoring --force and --dry-run and
// reporting each file it creates or skips.
package fs

import (
	"fmt"
	"os"
)

// writtenFileMode keeps generated files owner-only: they may hold secrets.
const writtenFileMode = 0o600

// FileWriter writes files unless they already exist (overridden by force),
// or only reports what it would write (dryRun).
type FileWriter struct {
	force  bool
	dryRun bool
}

// NewFileWriter returns a FileWriter with the given force and dry-run modes.
func NewFileWriter(force, dryRun bool) *FileWriter {
	return &FileWriter{force: force, dryRun: dryRun}
}

// Write creates path with content. An existing file is left alone unless the
// writer was built with force; in dry-run mode nothing is written.
func (fw *FileWriter) Write(path string, content []byte) error {
	_, statErr := os.Stat(path)
	if statErr == nil && !fw.force {
		fmt.Printf("! Skipped: %s already exists\n", path)

		return nil
	}

	if fw.dryRun {
		fmt.Printf("✓ Would create: %s\n", path)

		return nil
	}

	err := os.WriteFile(path, content, writtenFileMode)
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}

	fmt.Printf("✓ Created: %s\n", path)

	return nil
}
