// Package agenttrace manages AI coding agent trace checkpoints, events, and developer takeover briefs.
package agenttrace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Trace directory layout. These names are on-disk paths shared with other
// tools (Handoff writes .handoff/), so they must not change.
const (
	NextDeployTraceDir = ".nextdeploy/trace"
	LegacyHandoffDir   = ".handoff"
	CheckpointFile     = "checkpoint.json"
	EventsFile         = "events.json"
	TakeoverFile       = "takeover.md"
	LatestBriefFile    = "latest.md"
)

const (
	// traceDirPerm keeps the trace directory private to the owner and group.
	traceDirPerm os.FileMode = 0o750
	// traceFilePerm keeps checkpoints, events and briefs readable only by the owner.
	traceFilePerm os.FileMode = 0o600
	// defaultEventSource is stamped on events that do not name a source.
	defaultEventSource = "nextdeploy"
	// jsonIndent is the indentation used for the JSON files in the trace directory.
	jsonIndent = "  "
)

var (
	errNoModifiedFiles = errors.New("no modified files found to open")
	errNoEditor        = errors.New("no editor found (set $EDITOR or specify --editor)")
)

// DetectHandoff checks if either .nextdeploy/trace or .handoff exists.
func DetectHandoff(projectDir string) bool {
	return DetectTrace(projectDir)
}

// DetectTrace returns true if an active trace directory exists in the workspace.
func DetectTrace(projectDir string) bool {
	return isDir(filepath.Join(projectDir, NextDeployTraceDir)) ||
		isDir(filepath.Join(projectDir, LegacyHandoffDir))
}

// GetTraceDir resolves the active trace directory (.nextdeploy/trace or .handoff).
func GetTraceDir(projectDir string) string {
	ndDir := filepath.Join(projectDir, NextDeployTraceDir)
	if isDir(ndDir) {
		return ndDir
	}

	hDir := filepath.Join(projectDir, LegacyHandoffDir)
	if isDir(hDir) {
		return hDir
	}

	return ndDir
}

// EnsureTraceDir ensures the trace directory exists, preferring .nextdeploy/trace.
func EnsureTraceDir(projectDir string) (string, error) {
	dir := GetTraceDir(projectDir)

	err := os.MkdirAll(dir, traceDirPerm)
	if err != nil {
		return "", fmt.Errorf("failed to create trace directory: %w", err)
	}

	return dir, nil
}

// ReadLatestCheckpoint reads and parses checkpoint.json from the active trace directory.
func ReadLatestCheckpoint(projectDir string) (*HandoffCheckpoint, error) {
	dir := GetTraceDir(projectDir)

	data, err := readTraceFile(dir, CheckpointFile)
	if err != nil {
		return nil, err
	}

	var checkpoint HandoffCheckpoint

	err = json.Unmarshal(data, &checkpoint)
	if err != nil {
		return nil, fmt.Errorf("malformed checkpoint at %s: %w", filepath.Join(dir, CheckpointFile), err)
	}

	return &checkpoint, nil
}

// SaveCheckpoint snapshots current agent intent, model, and git modified files.
// The caller's checkpoint is not modified: defaults are filled on a copy.
// ctx cancels the git processes used to list modified files.
func SaveCheckpoint(ctx context.Context, projectDir string, given *HandoffCheckpoint) error {
	dir, err := EnsureTraceDir(projectDir)
	if err != nil {
		return err
	}

	checkpoint := *given

	if checkpoint.Timestamp.IsZero() {
		checkpoint.Timestamp = time.Now().UTC()
	}

	if len(checkpoint.ModifiedFiles) == 0 {
		checkpoint.ModifiedFiles = modifiedFilesOrNil(ctx, projectDir)
	}

	data, err := json.MarshalIndent(checkpoint, "", jsonIndent)
	if err != nil {
		return fmt.Errorf("encode checkpoint: %w", err)
	}

	err = writeTraceFile(dir, CheckpointFile, data)
	if err != nil {
		return err
	}

	// Update takeover brief alongside checkpoint.
	return UpdateTakeoverBrief(ctx, projectDir, "", "", "CHECKPOINT_SAVED", "", nil)
}

// ReadEvents reads all events from events.json in the trace directory.
func ReadEvents(projectDir string) ([]HandoffEvent, error) {
	dir := GetTraceDir(projectDir)

	data, err := readTraceFile(dir, EventsFile)
	if err != nil {
		return nil, err
	}

	var events []HandoffEvent

	err = json.Unmarshal(data, &events)
	if err != nil {
		return nil, fmt.Errorf("malformed events at %s: %w", filepath.Join(dir, EventsFile), err)
	}

	return events, nil
}

// RecordEvent appends an infrastructure event to events.json. The caller's
// event is not modified: the timestamp and source defaults are filled on a copy.
func RecordEvent(projectDir string, given *HandoffEvent) error {
	dir, err := EnsureTraceDir(projectDir)
	if err != nil {
		return err
	}

	event := *given

	if event.Timestamp.IsZero() {
		event.Timestamp = time.Now().UTC()
	}

	if event.Source == "" {
		event.Source = defaultEventSource
	}

	events := append(existingEvents(dir), event)

	data, err := json.MarshalIndent(events, "", jsonIndent)
	if err != nil {
		return fmt.Errorf("encode events: %w", err)
	}

	return writeTraceFile(dir, EventsFile, data)
}

// existingEvents returns the events already recorded in dir. A missing, empty
// or unreadable events.json starts a fresh history rather than blocking the
// deploy that is trying to record an event.
func existingEvents(dir string) []HandoffEvent {
	data, err := readTraceFile(dir, EventsFile)
	if err != nil || len(data) == 0 {
		return nil
	}

	var events []HandoffEvent

	err = json.Unmarshal(data, &events)
	if err != nil {
		return nil
	}

	return events
}

// isDir reports whether path exists and is a directory.
func isDir(path string) bool {
	info, err := os.Stat(path)

	return err == nil && info.IsDir()
}

// readTraceFile reads name from the trace directory dir.
func readTraceFile(dir, name string) ([]byte, error) {
	path := filepath.Clean(filepath.Join(dir, name))

	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read trace file: %w", err)
	}

	return data, nil
}

// writeTraceFile writes data to name in the trace directory dir.
func writeTraceFile(dir, name string, data []byte) error {
	path := filepath.Clean(filepath.Join(dir, name))

	err := os.WriteFile(path, data, traceFilePerm)
	if err != nil {
		return fmt.Errorf("write trace file: %w", err)
	}

	return nil
}

// checkpointOrNil returns the latest checkpoint, or nil when none can be read.
func checkpointOrNil(projectDir string) *HandoffCheckpoint {
	checkpoint, err := ReadLatestCheckpoint(projectDir)
	if err != nil {
		return nil
	}

	return checkpoint
}
