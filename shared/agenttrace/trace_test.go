package agenttrace

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var errTestDeploy = errors.New("missing STRIPE_SECRET")

// mkdirAll creates dir (and parents) or fails the test.
func mkdirAll(t *testing.T, dir string) {
	t.Helper()

	err := os.MkdirAll(dir, 0o750)
	if err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
}

// writeFile writes data to path or fails the test.
func writeFile(t *testing.T, path, data string) {
	t.Helper()

	err := os.WriteFile(path, []byte(data), 0o600)
	if err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// readFile reads path or fails the test.
func readFile(t *testing.T, path string) string {
	t.Helper()

	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}

	return string(data)
}

// fileProjectDir returns a path that is a regular file, so creating a trace
// directory underneath it always fails.
func fileProjectDir(t *testing.T) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "not-a-dir")
	writeFile(t, path, "x")

	return path
}

// runGit runs git in dir with an isolated config and fails the test on error.
func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()

	cmd := newGitCmd(t.Context(), dir, args...)

	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)

	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// newGitRepo creates an empty git repository on branch main.
func newGitRepo(t *testing.T) string {
	t.Helper()

	_, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}

	// Keep the developer's git config out of what the package's git calls see.
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	dir := t.TempDir()
	runGit(t, dir, "init", "-q", "-b", "main")

	return dir
}

func sampleCheckpoint() HandoffCheckpoint {
	return HandoffCheckpoint{
		SessionID:      "sess-123",
		Agent:          "antigravity",
		Model:          "gemini-3.8-flash",
		Objective:      "Build and deploy Next.js auth routes",
		Timestamp:      time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		ModifiedFiles:  []string{"app/page.tsx"},
		LastCommand:    "",
		LastExitCode:   0,
		UnfinishedWork: "",
	}
}

func writeCheckpoint(t *testing.T, dir string, checkpoint *HandoffCheckpoint) {
	t.Helper()

	data, err := json.Marshal(checkpoint)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	writeFile(t, filepath.Join(dir, CheckpointFile), string(data))
}

func TestDetectTrace(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, root string)
		want  bool
	}{
		{name: "empty", setup: func(*testing.T, string) {}, want: false},
		{
			name:  "legacy handoff dir",
			setup: func(t *testing.T, root string) { t.Helper(); mkdirAll(t, filepath.Join(root, LegacyHandoffDir)) },
			want:  true,
		},
		{
			name:  "native trace dir",
			setup: func(t *testing.T, root string) { t.Helper(); mkdirAll(t, filepath.Join(root, NextDeployTraceDir)) },
			want:  true,
		},
		{
			name:  "legacy path is a file",
			setup: func(t *testing.T, root string) { t.Helper(); writeFile(t, filepath.Join(root, LegacyHandoffDir), "") },
			want:  false,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			root := t.TempDir()
			testCase.setup(t, root)

			if got := DetectTrace(root); got != testCase.want {
				t.Errorf("DetectTrace = %v, want %v", got, testCase.want)
			}

			if got := DetectHandoff(root); got != testCase.want {
				t.Errorf("DetectHandoff = %v, want %v", got, testCase.want)
			}
		})
	}
}

func TestGetTraceDir(t *testing.T) {
	tests := []struct {
		name string
		dirs []string
		want string
	}{
		{name: "none defaults to native", dirs: nil, want: NextDeployTraceDir},
		{name: "legacy only", dirs: []string{LegacyHandoffDir}, want: LegacyHandoffDir},
		{name: "both prefers native", dirs: []string{LegacyHandoffDir, NextDeployTraceDir}, want: NextDeployTraceDir},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			root := t.TempDir()
			for _, dir := range testCase.dirs {
				mkdirAll(t, filepath.Join(root, dir))
			}

			got := GetTraceDir(root)
			if want := filepath.Join(root, testCase.want); got != want {
				t.Errorf("GetTraceDir = %q, want %q", got, want)
			}
		})
	}
}

func TestEnsureTraceDir(t *testing.T) {
	root := t.TempDir()

	dir, err := EnsureTraceDir(root)
	if err != nil {
		t.Fatalf("EnsureTraceDir: %v", err)
	}

	info, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}

	if perm := info.Mode().Perm(); perm&^traceDirPerm != 0 {
		t.Errorf("trace dir perm = %o, want at most %o", perm, traceDirPerm)
	}

	_, err = EnsureTraceDir(fileProjectDir(t))
	if err == nil || !strings.Contains(err.Error(), "failed to create trace directory") {
		t.Errorf("EnsureTraceDir under a file: err = %v", err)
	}
}

func TestReadLatestCheckpoint(t *testing.T) {
	t.Run("valid", func(t *testing.T) {
		root := t.TempDir()
		handoffDir := filepath.Join(root, LegacyHandoffDir)
		mkdirAll(t, handoffDir)

		want := sampleCheckpoint()
		writeCheckpoint(t, handoffDir, &want)

		got, err := ReadLatestCheckpoint(root)
		if err != nil {
			t.Fatalf("ReadLatestCheckpoint: %v", err)
		}

		if got.SessionID != want.SessionID || got.Model != want.Model || !got.Timestamp.Equal(want.Timestamp) {
			t.Errorf("unexpected checkpoint content: %+v", got)
		}
	})

	t.Run("missing keeps ErrNotExist", func(t *testing.T) {
		_, err := ReadLatestCheckpoint(t.TempDir())
		if !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("err = %v, want fs.ErrNotExist", err)
		}
	})

	t.Run("malformed", func(t *testing.T) {
		root := t.TempDir()
		dir := filepath.Join(root, NextDeployTraceDir)
		mkdirAll(t, dir)
		writeFile(t, filepath.Join(dir, CheckpointFile), "{not json")

		_, err := ReadLatestCheckpoint(root)
		if err == nil || !strings.Contains(err.Error(), "malformed checkpoint") {
			t.Errorf("err = %v, want malformed checkpoint", err)
		}
	})
}

func TestSaveCheckpointNative(t *testing.T) {
	root := t.TempDir()
	checkpoint := HandoffCheckpoint{
		SessionID:      "sess-456",
		Agent:          "claude",
		Model:          "claude-3-7-sonnet",
		Objective:      "Implement Stripe webhooks",
		Timestamp:      time.Time{},
		ModifiedFiles:  nil,
		LastCommand:    "",
		LastExitCode:   0,
		UnfinishedWork: "",
	}

	err := SaveCheckpoint(t.Context(), root, &checkpoint)
	if err != nil {
		t.Fatalf("SaveCheckpoint: %v", err)
	}

	read, err := ReadLatestCheckpoint(root)
	if err != nil {
		t.Fatalf("ReadLatestCheckpoint: %v", err)
	}

	if read.SessionID != "sess-456" || read.Agent != "claude" {
		t.Errorf("unexpected read checkpoint: %+v", read)
	}

	if read.Timestamp.IsZero() {
		t.Error("expected SaveCheckpoint to fill in the timestamp")
	}

	info, err := os.Stat(filepath.Join(root, NextDeployTraceDir, CheckpointFile))
	if err != nil {
		t.Fatalf("stat checkpoint: %v", err)
	}

	if perm := info.Mode().Perm(); perm != traceFilePerm {
		t.Errorf("checkpoint perm = %o, want %o", perm, traceFilePerm)
	}

	brief, err := GenerateTakeoverBrief(t.Context(), root)
	if err != nil {
		t.Fatalf("GenerateTakeoverBrief: %v", err)
	}

	if !strings.Contains(brief, "Implement Stripe webhooks") {
		t.Errorf("expected brief to contain objective: %s", brief)
	}
}

func TestSaveCheckpointKeepsGivenFields(t *testing.T) {
	root := t.TempDir()
	want := sampleCheckpoint()

	err := SaveCheckpoint(t.Context(), root, &want)
	if err != nil {
		t.Fatalf("SaveCheckpoint: %v", err)
	}

	got, err := ReadLatestCheckpoint(root)
	if err != nil {
		t.Fatalf("ReadLatestCheckpoint: %v", err)
	}

	if !got.Timestamp.Equal(want.Timestamp) {
		t.Errorf("timestamp = %v, want %v", got.Timestamp, want.Timestamp)
	}

	if len(got.ModifiedFiles) != 1 || got.ModifiedFiles[0] != "app/page.tsx" {
		t.Errorf("modified files = %v", got.ModifiedFiles)
	}
}

func TestSaveCheckpointFailsWithoutTraceDir(t *testing.T) {
	err := SaveCheckpoint(t.Context(), fileProjectDir(t), new(sampleCheckpoint()))
	if err == nil {
		t.Fatal("expected an error when the trace dir cannot be created")
	}
}

func TestReadEvents(t *testing.T) {
	t.Run("missing", func(t *testing.T) {
		_, err := ReadEvents(t.TempDir())
		if !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("err = %v, want fs.ErrNotExist", err)
		}
	})

	t.Run("malformed", func(t *testing.T) {
		root := t.TempDir()
		dir := filepath.Join(root, NextDeployTraceDir)
		mkdirAll(t, dir)
		writeFile(t, filepath.Join(dir, EventsFile), "{}")

		_, err := ReadEvents(root)
		if err == nil || !strings.Contains(err.Error(), "malformed events") {
			t.Errorf("err = %v, want malformed events", err)
		}
	})
}

func shipEvent(liveURL string) HandoffEvent {
	return HandoffEvent{
		Type:        "nextdeploy_ship_success",
		Timestamp:   time.Time{},
		Source:      "",
		Target:      "cloudflare",
		Environment: "production",
		Details:     "",
		LiveURL:     liveURL,
		ErrorCode:   "",
		ErrorMsg:    "",
		Route:       "",
		FixHint:     "",
	}
}

// shipEventPtr returns a fresh *HandoffEvent for RecordEvent.
func shipEventPtr(liveURL string) *HandoffEvent {
	event := shipEvent(liveURL)

	return &event
}

func TestRecordEventLeavesCallerEventUnchanged(t *testing.T) {
	event := shipEvent("")

	err := RecordEvent(t.TempDir(), &event)
	if err != nil {
		t.Fatalf("RecordEvent: %v", err)
	}

	if !event.Timestamp.IsZero() || event.Source != "" {
		t.Errorf("RecordEvent filled defaults on the caller's event: %+v", event)
	}
}

func TestSaveCheckpointLeavesCallerCheckpointUnchanged(t *testing.T) {
	checkpoint := sampleCheckpoint()
	checkpoint.Timestamp = time.Time{}
	checkpoint.ModifiedFiles = nil

	err := SaveCheckpoint(t.Context(), t.TempDir(), &checkpoint)
	if err != nil {
		t.Fatalf("SaveCheckpoint: %v", err)
	}

	if !checkpoint.Timestamp.IsZero() || checkpoint.ModifiedFiles != nil {
		t.Errorf("SaveCheckpoint filled defaults on the caller's checkpoint: %+v", checkpoint)
	}
}

func TestRecordEvent(t *testing.T) {
	root := t.TempDir()
	handoffDir := filepath.Join(root, LegacyHandoffDir)
	mkdirAll(t, handoffDir)

	for _, url := range []string{"https://app.workers.dev", "https://two.workers.dev"} {
		err := RecordEvent(root, shipEventPtr(url))
		if err != nil {
			t.Fatalf("RecordEvent: %v", err)
		}
	}

	var events []HandoffEvent

	err := json.Unmarshal([]byte(readFile(t, filepath.Join(handoffDir, EventsFile))), &events)
	if err != nil {
		t.Fatalf("unmarshal events: %v", err)
	}

	if len(events) != 2 || events[0].LiveURL != "https://app.workers.dev" || events[1].LiveURL != "https://two.workers.dev" {
		t.Fatalf("unexpected events: %+v", events)
	}

	if events[0].Source != defaultEventSource || events[0].Timestamp.IsZero() {
		t.Errorf("defaults not applied: %+v", events[0])
	}

	read, err := ReadEvents(root)
	if err != nil || len(read) != 2 {
		t.Errorf("ReadEvents = %d events, err %v", len(read), err)
	}
}

func TestRecordEventKeepsSource(t *testing.T) {
	root := t.TempDir()
	event := shipEvent("")
	event.Source = "custom"

	err := RecordEvent(root, &event)
	if err != nil {
		t.Fatalf("RecordEvent: %v", err)
	}

	events, err := ReadEvents(root)
	if err != nil || len(events) != 1 || events[0].Source != "custom" {
		t.Errorf("events = %+v, err %v", events, err)
	}
}

func TestRecordEventStartsFreshOnCorruptHistory(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, NextDeployTraceDir)
	mkdirAll(t, dir)
	writeFile(t, filepath.Join(dir, EventsFile), "[{broken")

	err := RecordEvent(root, shipEventPtr("https://fresh.dev"))
	if err != nil {
		t.Fatalf("RecordEvent: %v", err)
	}

	events, err := ReadEvents(root)
	if err != nil || len(events) != 1 || events[0].LiveURL != "https://fresh.dev" {
		t.Errorf("events = %+v, err %v", events, err)
	}
}

func TestRecordEventFailsWithoutTraceDir(t *testing.T) {
	err := RecordEvent(fileProjectDir(t), shipEventPtr(""))
	if err == nil {
		t.Fatal("expected an error when the trace dir cannot be created")
	}
}

func TestExistingEventsEmptyFile(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, EventsFile), "")

	got, err := existingEvents(dir)
	if got != nil || err != nil {
		t.Errorf("existingEvents = %v, %v, want nil, nil", got, err)
	}
}

func TestWriteTraceFileError(t *testing.T) {
	err := writeTraceFile(filepath.Join(t.TempDir(), "missing"), EventsFile, []byte("[]"))
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("err = %v, want fs.ErrNotExist", err)
	}
}

func TestUpdateTakeoverBrief(t *testing.T) {
	root := t.TempDir()
	handoffDir := filepath.Join(root, LegacyHandoffDir)
	mkdirAll(t, handoffDir)
	writeFile(t, filepath.Join(handoffDir, LatestBriefFile), "# Takeover Brief\n\nAgent working on Stripe webhook.\n")

	err := UpdateTakeoverBrief(t.Context(), root, "cloudflare", "preview", "FAILED", "", errTestDeploy)
	if err != nil {
		t.Fatalf("UpdateTakeoverBrief: %v", err)
	}

	content := readFile(t, filepath.Join(handoffDir, LatestBriefFile))
	if !strings.Contains(content, "NextDeploy Infrastructure Status") {
		t.Errorf("missing section header in latest.md: %s", content)
	}

	if !strings.Contains(content, "missing STRIPE_SECRET") {
		t.Errorf("missing failure text in latest.md: %s", content)
	}

	if takeover := readFile(t, filepath.Join(handoffDir, TakeoverFile)); takeover != content {
		t.Error("takeover.md and latest.md differ")
	}
}

func TestUpdateTakeoverBriefReportsWriteErrors(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, NextDeployTraceDir)
	// A directory where takeover.md should be makes that write fail.
	mkdirAll(t, filepath.Join(dir, TakeoverFile))

	err := UpdateTakeoverBrief(t.Context(), root, "", "", "IN_PROGRESS", "", nil)
	if err == nil {
		t.Fatal("expected an error when takeover.md cannot be written")
	}

	// latest.md is still written.
	if latest := readFile(t, filepath.Join(dir, LatestBriefFile)); !strings.Contains(latest, "IN_PROGRESS") {
		t.Errorf("latest.md = %q", latest)
	}
}

func TestUpdateTakeoverBriefFailsWithoutTraceDir(t *testing.T) {
	err := UpdateTakeoverBrief(t.Context(), fileProjectDir(t), "", "", "IN_PROGRESS", "", nil)
	if err == nil {
		t.Fatal("expected an error when the trace dir cannot be created")
	}
}
