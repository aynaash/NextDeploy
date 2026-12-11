package daemon

import (
	"path/filepath"
	"slices"
	"strconv"
	"testing"
)

func TestReleasesToKeep(t *testing.T) {
	t.Parallel()

	staged := func(ids ...string) map[string]struct{} {
		set := make(map[string]struct{}, len(ids))
		for _, id := range ids {
			set[id] = struct{}{}
		}

		return set
	}

	tests := []struct {
		name   string
		names  []string
		policy releaseRetention
		want   []string
	}{
		{
			name:   "plain history keeps the newest five",
			names:  []string{"100-a", "200-b", "300-c", "400-d", "500-e", "600-f", "700-g"},
			policy: releaseRetention{keep: 5, current: "700-g", previous: "600-f", staged: nil},
			want:   []string{"300-c", "400-d", "500-e", "600-f", "700-g"},
		},
		{
			name:  "stale stages never push the previous release out, and are removed",
			names: []string{"100-live", "200-s1", "300-s2", "400-s3", "500-s4", "600-new"},
			policy: releaseRetention{
				keep: 5, current: "600-new", previous: "100-live",
				staged: staged("200-s1", "300-s2", "400-s3", "500-s4"),
			},
			want: []string{"100-live", "600-new"},
		},
		{
			name:   "releases newer than live do not count toward the window",
			names:  []string{"100-a", "200-b", "300-c", "400-d", "500-e", "600-f", "700-g"},
			policy: releaseRetention{keep: 2, current: "300-c", previous: "700-g", staged: nil},
			want:   []string{"200-b", "300-c", "400-d", "500-e", "600-f", "700-g"},
		},
		{
			name:   "a new deploy after a multi-step rollback keeps the rolled-back-to release",
			names:  []string{"100-a", "200-b", "300-c", "400-d", "500-e", "600-f", "700-g", "800-h"},
			policy: releaseRetention{keep: 5, current: "800-h", previous: "200-b", staged: nil},
			want:   []string{"200-b", "400-d", "500-e", "600-f", "700-g", "800-h"},
		},
		{
			name:   "a staged release newer than live waits for its activate",
			names:  []string{"100-a", "200-live", "300-waiting"},
			policy: releaseRetention{keep: 5, current: "200-live", previous: "", staged: staged("300-waiting")},
			want:   []string{"100-a", "200-live", "300-waiting"},
		},
		{
			name:   "a staged release that is live or previous is protected",
			names:  []string{"100-prev", "200-live"},
			policy: releaseRetention{keep: 5, current: "200-live", previous: "100-prev", staged: staged("100-prev", "200-live")},
			want:   []string{"100-prev", "200-live"},
		},
		{
			name:   "without a live link the newest are kept and previous survives",
			names:  []string{"100-prev", "200-b", "300-c"},
			policy: releaseRetention{keep: 1, current: "", previous: "100-prev", staged: nil},
			want:   []string{"100-prev", "300-c"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			got := releasesToKeep(test.names, test.policy)
			if !slices.Equal(got, test.want) {
				t.Errorf("releasesToKeep() = %v, want %v", got, test.want)
			}
		})
	}
}

// writeSharedChunk puts a release's chunk into shared_static, as stage and
// activate do.
func writeSharedChunk(t *testing.T, handler *CommandHandler, releaseID string) string {
	t.Helper()

	path := filepath.Join(appDirOf(handler), "shared_static", "chunks", releaseID+".js")
	writeCommandHandlerFile(t, path, releaseID)

	return path
}

// TestActivationKeepsThePreviousReleaseDespiteStaleStages is finding 1: four
// fleet deploys that staged and never activated used to fill the keep-5
// window, so activating a new release deleted the release live a moment ago
// and its chunks. A fleet RollbackTo(previous) then failed, and open tabs got
// ChunkLoadError.
func TestActivationKeepsThePreviousReleaseDespiteStaleStages(t *testing.T) {
	skipAsRoot(t)
	installFlowCaddyTools(t, "", 0)

	handler := newFlowSandbox(t)
	useFlowSystemd(t, handler, nil)

	const live = "1764700000-aaaaaaa"

	writeFlowReleases(t, handler, live)
	liveChunk := writeSharedChunk(t, handler, live)

	stale := make([]string, 0, 4)

	for index := range 4 {
		stamp := strconv.Itoa(1764700100 + index*100)
		releaseID := stamp + "-s" + strconv.Itoa(index)

		resp := handler.handleStage(stageArgs(writeStageUpload(t, handler, stamp, "s"+strconv.Itoa(index)), releaseID))
		if !resp.Success {
			t.Fatal(resp.Message)
		}

		stale = append(stale, releaseID)
	}

	const next = "1764700900-bbbbbbb"

	if r := handler.handleStage(stageArgs(writeStageUpload(t, handler, "1764700900", "next"), next)); !r.Success {
		t.Fatal(r.Message)
	}

	resp := handler.handleActivate(map[string]any{"appName": commandHandlerTestApp, argReleaseID: next})
	if !resp.Success {
		t.Fatal(resp.Message)
	}

	releases := filepath.Join(appDirOf(handler), "releases")
	if !commandHandlerPathExists(filepath.Join(releases, live)) {
		t.Error("the release live before the deploy was pruned; a fleet rollback to it would fail")
	}

	if !commandHandlerPathExists(liveChunk) {
		t.Error("the previous release's chunks were pruned from shared_static")
	}

	for _, releaseID := range stale {
		if commandHandlerPathExists(filepath.Join(releases, releaseID)) {
			t.Errorf("stale staged release %s survived; it was never live", releaseID)
		}

		if commandHandlerPathExists(filepath.Join(appDirOf(handler), stagedMarkersDir, releaseID)) {
			t.Errorf("staged marker of pruned release %s survived", releaseID)
		}
	}

	if commandHandlerPathExists(filepath.Join(appDirOf(handler), stagedMarkersDir, next)) {
		t.Error("the activated release is still marked as staged")
	}
}

// TestActivationAfterRollbackKeepsTheRolledBackToRelease: roll back several
// releases, then deploy. The release live before the deploy is older than the
// newest five and used to be pruned.
func TestActivationAfterRollbackKeepsTheRolledBackToRelease(t *testing.T) {
	skipAsRoot(t)
	installFlowCaddyTools(t, "", 0)

	handler := newFlowSandbox(t)
	useFlowSystemd(t, handler, nil)

	ids := make([]string, 0, 7)
	for index := range 7 {
		ids = append(ids, strconv.Itoa(1764700000+index*100)+"-r"+strconv.Itoa(index))
	}

	writeFlowReleases(t, handler, ids...)

	target := ids[1]
	targetChunk := writeSharedChunk(t, handler, target)

	resp := handler.handleRollback(map[string]any{"appName": commandHandlerTestApp, argToRelease: target})
	if !resp.Success {
		t.Fatal(resp.Message)
	}

	const next = "1764709000-ccccccc"

	if r := handler.handleStage(stageArgs(writeStageUpload(t, handler, "1764709000", "next"), next)); !r.Success {
		t.Fatal(r.Message)
	}

	resp = handler.handleActivate(map[string]any{"appName": commandHandlerTestApp, argReleaseID: next})
	if !resp.Success {
		t.Fatal(resp.Message)
	}

	if !commandHandlerPathExists(filepath.Join(appDirOf(handler), "releases", target)) {
		t.Errorf("release %s, live before the deploy, was pruned", target)
	}

	if !commandHandlerPathExists(targetChunk) {
		t.Errorf("release %s's chunks were pruned from shared_static", target)
	}
}

// A failed ship leaves a release that was never live: it is marked staged.
func TestMarkAndClearStagedMarker(t *testing.T) {
	t.Parallel()

	appDir := t.TempDir()
	markReleaseStaged(appDir, "1764700000-aaaaaaa")

	got := readStagedMarkers(appDir)
	if _, ok := got["1764700000-aaaaaaa"]; !ok || len(got) != 1 {
		t.Fatalf("readStagedMarkers() = %v", got)
	}

	// Anything that is not a release id is ignored.
	writeCommandHandlerFile(t, filepath.Join(appDir, stagedMarkersDir, "notes.txt"), "x")

	clearStagedMarker(appDir, "1764700000-aaaaaaa")
	clearStagedMarker(appDir, "1764700000-aaaaaaa") // already gone: quiet.

	if left := readStagedMarkers(appDir); len(left) != 0 {
		t.Errorf("after clear = %v", left)
	}

	// The marker dir path is a file: marking fails quietly, reading finds none.
	blocked := t.TempDir()
	writeCommandHandlerFile(t, filepath.Join(blocked, stagedMarkersDir), "file")
	markReleaseStaged(blocked, "1764700000-aaaaaaa")

	if none := readStagedMarkers(blocked); len(none) != 0 {
		t.Errorf("markers under a file = %v", none)
	}
}
