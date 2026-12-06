package daemon

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// fingerprintOf builds a complete EnvFingerprint for tests.
func fingerprintOf(node, bun, glibc, arch, goos string) *EnvFingerprint {
	return &EnvFingerprint{Node: node, Bun: bun, Glibc: glibc, Arch: arch, OS: goos}
}

func TestParseVersionOutput(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"v24.16.0\n":          "24.16.0", // node.
		"1.1.0\n":             "1.1.0",   // bun.
		"  v20.0.0 ":          "20.0.0",
		"":                    "",
		"v18.1.0\nextra line": "18.1.0", // only first line.
	}
	for input, want := range cases {
		got := parseVersionOutput(input)
		if got != want {
			t.Errorf("parseVersionOutput(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestParseGlibcVersion_StripsDistroPackaging(t *testing.T) {
	t.Parallel()

	// The packaging string (2.43-2ubuntu2) changes on every patch; only the
	// trailing version is stable. Both distros below must yield the bare version.
	cases := map[string]string{
		"ldd (Ubuntu GLIBC 2.43-2ubuntu2) 2.43\nmore\n": "2.43",
		"ldd (GNU libc) 2.35\n":                         "2.35",
		"ldd (Debian GLIBC 2.31-13+deb11u7) 2.31":       "2.31",
		"": "",
	}
	for input, want := range cases {
		got := parseGlibcVersion(input)
		if got != want {
			t.Errorf("parseGlibcVersion(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestFirstLine(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		input string
		want  string
	}{
		{name: "empty", input: "", want: ""},
		{name: "single line", input: "only", want: "only"},
		{name: "trims surrounding space", input: "  padded \t", want: "padded"},
		{name: "keeps first of many", input: "one \ntwo\nthree", want: "one"},
		{name: "skips leading blank lines", input: "\n\n  first\nsecond", want: "first"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			got := firstLine(test.input)
			if got != test.want {
				t.Errorf("firstLine(%q) = %q, want %q", test.input, got, test.want)
			}
		})
	}
}

func TestRunCmdOutput(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		canceled bool
		cmd      string
		args     []string
		want     string
	}{
		{name: "returns stdout", canceled: false, cmd: "sh", args: []string{"-c", "printf hello"}, want: "hello"},
		{name: "failing command yields empty", canceled: false, cmd: "sh", args: []string{"-c", "exit 3"}, want: ""},
		{name: "missing binary yields empty", canceled: false, cmd: "nextdeploy-no-such-tool", args: nil, want: ""},
		{name: "canceled context yields empty", canceled: true, cmd: "sh", args: []string{"-c", "printf hello"}, want: ""},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			if test.canceled {
				cancel()
			}

			got := runCmdOutput(ctx, test.cmd, test.args...)
			if got != test.want {
				t.Errorf("runCmdOutput(%s %v) = %q, want %q", test.cmd, test.args, got, test.want)
			}
		})
	}
}

func TestHash_StableAndSensitive(t *testing.T) {
	t.Parallel()

	first := fingerprintOf("24.16.0", "1.1.0", "2.43", "amd64", "linux")
	same := fingerprintOf("24.16.0", "1.1.0", "2.43", "amd64", "linux")
	otherNode := fingerprintOf("22.0.0", "1.1.0", "2.43", "amd64", "linux")

	if first.Hash() != same.Hash() {
		t.Error("identical fingerprints must hash equal")
	}

	if first.Hash() == otherNode.Hash() {
		t.Error("differing Node version must change the hash")
	}
}

func TestDriftWarnings(t *testing.T) {
	t.Parallel()

	base := fingerprintOf("24.16.0", "", "2.43", "amd64", "linux")

	// No change → no warnings.
	unchanged := DriftWarnings(base, base)
	if len(unchanged) != 0 {
		t.Errorf("expected no drift, got %v", unchanged)
	}

	// Node + glibc changed → two warnings naming the fields.
	moved := fingerprintOf("22.0.0", "", "2.31", "amd64", "linux")
	warnings := DriftWarnings(base, moved)

	joined := strings.Join(warnings, "\n")
	if !strings.Contains(joined, "node changed") || !strings.Contains(joined, "glibc changed") {
		t.Errorf("expected node+glibc drift, got %v", warnings)
	}

	if strings.Contains(joined, "arch changed") {
		t.Errorf("arch did not change; should not be reported: %v", warnings)
	}
}

func TestDriftWarnings_UnknownBaselineNotReported(t *testing.T) {
	t.Parallel()

	// A field that was empty (unknown) at baseline must not be flagged as drift.
	base := fingerprintOf("24.16.0", "", "2.43", "", "")
	now := fingerprintOf("24.16.0", "1.1.0", "2.43", "", "")

	warnings := DriftWarnings(base, now)
	if len(warnings) != 0 {
		t.Errorf("empty baseline field should not be drift, got %v", warnings)
	}
}

func TestDriftWarnings_NilSafe(t *testing.T) {
	t.Parallel()

	warnings := DriftWarnings(nil, fingerprintOf("", "", "", "", ""))
	if warnings != nil {
		t.Errorf("nil baseline should yield nil, got %v", warnings)
	}
}

func TestCaptureEnvFingerprint_AlwaysHasArchOS(t *testing.T) {
	t.Parallel()

	fp := CaptureEnvFingerprint()
	if fp.Arch != runtime.GOARCH || fp.OS != runtime.GOOS {
		t.Errorf("arch/os should come from the Go runtime: %+v", fp)
	}
}

func TestCheckRuntimeDrift_RecordsBaselineThenDetects(t *testing.T) {
	t.Parallel()

	state := NewStateManager(filepath.Join(t.TempDir(), "state.json"))

	// First call: no baseline → records, no warnings.
	first := CheckRuntimeDrift(state)
	if len(first) != 0 {
		t.Errorf("first call should record baseline with no warnings, got %v", first)
	}

	if state.GetFingerprint() == nil {
		t.Fatal("baseline fingerprint should be recorded")
	}

	// Simulate an out-of-band host change by mutating the stored baseline.
	base := state.GetFingerprint()
	state.SetFingerprint(fingerprintOf("0.0.0-old", "", base.Glibc, base.Arch, base.OS))

	// Next call: baseline differs from the live capture → drift warning.
	warnings := CheckRuntimeDrift(state)
	if len(warnings) == 0 || !strings.Contains(strings.Join(warnings, "\n"), "node changed") {
		t.Errorf("expected node drift warning, got %v", warnings)
	}
}

func TestCheckRuntimeDrift_SaveFailureStillRecordsInMemory(t *testing.T) {
	t.Parallel()

	// The state file's parent is a regular file, so Save cannot create it.
	blocker := filepath.Join(t.TempDir(), "blocker")

	err := os.WriteFile(blocker, []byte("not a directory"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	state := NewStateManager(filepath.Join(blocker, "state.json"))

	warnings := CheckRuntimeDrift(state)
	if len(warnings) != 0 {
		t.Errorf("first call must not warn even when saving fails, got %v", warnings)
	}

	if state.GetFingerprint() == nil {
		t.Error("baseline should stay recorded in memory after a failed save")
	}
}

func TestStateManager_FingerprintPersists(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "state.json")
	state := NewStateManager(path)
	state.SetFingerprint(fingerprintOf("24.16.0", "", "2.43", "amd64", "linux"))

	err := state.Save()
	if err != nil {
		t.Fatal(err)
	}
	// Reload from disk.
	reloaded := NewStateManager(path)

	fp := reloaded.GetFingerprint()
	if fp == nil || fp.Node != "24.16.0" || fp.Glibc != "2.43" {
		t.Errorf("fingerprint did not persist/reload: %+v", fp)
	}
}
