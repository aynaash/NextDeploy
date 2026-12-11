package daemon

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Fleet deploy halves: stage (unpack + share chunks, no traffic change) and
// activate (start, health gate, flip). Every external tool is a stand-in, as
// in command_handler_flow_test.go.

const (
	stageTestReleaseA = "1764700000-aaaaaaa"
	stageTestReleaseB = "1764700100-bbbbbbb"
)

// skipAsRoot skips a test that stages a release: as root, staging writes a
// real integrity manifest under /var/lib/nextdeploy.
func skipAsRoot(t *testing.T) {
	t.Helper()

	if os.Geteuid() == 0 {
		t.Skip("as root, staging writes a real integrity manifest under /var/lib/nextdeploy")
	}
}

// writeStageUpload writes an upload named the way the CLI names it, holding
// the test app's metadata and one static chunk.
func writeStageUpload(t *testing.T, handler *CommandHandler, stamp, chunk string) string {
	t.Helper()

	tarball := filepath.Join(handler.paths.uploads, "nextdeploy_"+commandHandlerTestApp+"_"+stamp+".tar.gz")
	writeShipTarballForTest(t, tarball, map[string]string{
		"metadata.json":                        flowMetadata(),
		".next/static/chunks/" + chunk + ".js": chunk,
	})

	return tarball
}

func stageArgs(tarball, releaseID string) map[string]any {
	return map[string]any{"tarball": tarball, argReleaseID: releaseID}
}

func appDirOf(handler *CommandHandler) string {
	return filepath.Join(handler.paths.apps, commandHandlerTestApp)
}

func TestHandleStageUnpacksSharesChunksAndLeavesTrafficAlone(t *testing.T) {
	skipAsRoot(t)

	handler := newFlowSandbox(t)
	systemd := useFlowSystemd(t, handler, nil)

	// A partial upload abandoned long ago, and one another CLI is writing now.
	stale := filepath.Join(handler.paths.uploads, "nextdeploy_"+commandHandlerTestApp+"_1700000000.tar.gz")
	fresh := filepath.Join(handler.paths.uploads, "nextdeploy_"+commandHandlerTestApp+"_1700000001.tar.gz")

	writeCommandHandlerFile(t, stale, "partial")
	writeCommandHandlerFile(t, fresh, "partial")

	staleTime := time.Now().Add(-2 * staleUploadAge)

	err := os.Chtimes(stale, staleTime, staleTime)
	if err != nil {
		t.Fatal(err)
	}

	tarball := writeStageUpload(t, handler, "1764700000", "new")

	resp := handler.handleStage(stageArgs(tarball, stageTestReleaseA))
	if !resp.Success || resp.Message != "Staged release "+stageTestReleaseA+" for "+commandHandlerTestApp {
		t.Fatalf("handleStage = %+v", resp)
	}

	release := filepath.Join(appDirOf(handler), "releases", stageTestReleaseA)
	if got := readCommandHandlerFile(t, filepath.Join(release, "metadata.json")); got != flowMetadata() {
		t.Errorf("staged metadata = %q", got)
	}

	if got := readCommandHandlerFile(t, filepath.Join(appDirOf(handler), "shared_static", "chunks", "new.js")); got != "new" {
		t.Errorf("chunk not shared before activation: %q", got)
	}

	if commandHandlerPathExists(filepath.Join(appDirOf(handler), "current")) {
		t.Error("stage created or moved the current symlink")
	}

	if commandHandlerPathExists(tarball) {
		t.Error("the upload should be removed once it is staged")
	}

	if commandHandlerPathExists(stale) {
		t.Error("the stale partial upload survived the stage")
	}

	if !commandHandlerPathExists(fresh) {
		t.Error("stage removed a fresh upload that may still be in progress")
	}

	if calls := systemd.recorded(); len(calls) != 0 {
		t.Errorf("stage ran systemctl %v; it must not start anything", calls)
	}
}

func TestHandleStageSameReleaseTwiceIsANoOp(t *testing.T) {
	skipAsRoot(t)

	handler := newFlowSandbox(t)

	first := handler.handleStage(stageArgs(writeStageUpload(t, handler, "1764700000", "one"), stageTestReleaseA))
	if !first.Success {
		t.Fatal(first.Message)
	}

	// A retried `ship --all` uploads again under the same release id.
	second := handler.handleStage(stageArgs(writeStageUpload(t, handler, "1764700001", "two"), stageTestReleaseA))
	if !second.Success {
		t.Fatalf("restaging the same release should succeed: %s", second.Message)
	}

	release := filepath.Join(appDirOf(handler), "releases", stageTestReleaseA)
	if !commandHandlerPathExists(filepath.Join(release, ".next", "static", "chunks", "one.js")) {
		t.Error("the first staged copy should be kept, not replaced")
	}

	if commandHandlerPathExists(filepath.Join(release, ".next", "static", "chunks", "two.js")) {
		t.Error("a retry unpacked over an existing release")
	}
}

func TestHandleStageKeepsOldChunks(t *testing.T) {
	skipAsRoot(t)

	handler := newFlowSandbox(t)

	for releaseID, chunk := range map[string]string{stageTestReleaseA: "v1", stageTestReleaseB: "v2"} {
		resp := handler.handleStage(stageArgs(writeStageUpload(t, handler, releaseID[:10], chunk), releaseID))
		if !resp.Success {
			t.Fatal(resp.Message)
		}
	}

	for _, chunk := range []string{"v1", "v2"} {
		if !commandHandlerPathExists(filepath.Join(appDirOf(handler), "shared_static", "chunks", chunk+".js")) {
			t.Errorf("chunk %s missing from shared_static: a browser on that release would get a 404", chunk)
		}
	}
}

func TestHandleStageRejections(t *testing.T) {
	handler := newFlowSandbox(t)
	tarball := writeStageUpload(t, handler, "1764700000", "x")

	requireFailure(t, handler.handleStage(map[string]any{"tarball": tarball}), errMissingReleaseIDArg.Error())
	requireFailureContaining(t, handler.handleStage(stageArgs(tarball, "../../etc")), "invalid release id")
	requireFailureContaining(t, handler.handleStage(stageArgs("/etc/passwd", stageTestReleaseA)), "uploads directory")

	release, acquired := handler.deployLocks.tryAcquire(commandHandlerTestApp)
	if !acquired {
		t.Fatal("setup: could not take the app lock")
	}

	requireFailure(t, handler.handleStage(stageArgs(tarball, stageTestReleaseA)),
		appOperationBusyMessage(commandHandlerTestApp))
	release()

	if !commandHandlerPathExists(tarball) {
		t.Error("a refused stage removed the upload")
	}
}

func TestHandleActivateRejections(t *testing.T) {
	handler := newFlowSandbox(t)

	requireFailure(t, handler.handleActivate(map[string]any{argReleaseID: stageTestReleaseA}),
		errMissingAppNameArg.Error())
	requireFailure(t, handler.handleActivate(map[string]any{"appName": commandHandlerTestApp}),
		errMissingReleaseIDArg.Error())
	requireFailureContaining(t,
		handler.handleActivate(map[string]any{"appName": commandHandlerTestApp, argReleaseID: "../x"}),
		"invalid release id")
	requireFailureContaining(t,
		handler.handleActivate(map[string]any{"appName": commandHandlerTestApp, argReleaseID: stageTestReleaseA}),
		"is not staged on this server")

	writeCommandHandlerDir(t, filepath.Join(appDirOf(handler), "releases", stageTestReleaseA))
	requireFailureContaining(t,
		handler.handleActivate(map[string]any{"appName": commandHandlerTestApp, argReleaseID: stageTestReleaseA}),
		"is not staged on this server")

	release, acquired := handler.deployLocks.tryAcquire(commandHandlerTestApp)
	if !acquired {
		t.Fatal("setup: could not take the app lock")
	}
	defer release()

	requireFailure(t,
		handler.handleActivate(map[string]any{"appName": commandHandlerTestApp, argReleaseID: stageTestReleaseA}),
		appOperationBusyMessage(commandHandlerTestApp))
}

// TestStageActivateAndRollBackToAnExactRelease walks one server through a
// fleet deploy and a fleet rollback: stage A, activate A, re-activate A (a
// retry), stage B, activate B, roll back to exactly A.
func TestStageActivateAndRollBackToAnExactRelease(t *testing.T) {
	skipAsRoot(t)
	installFlowCaddyTools(t, "", 0)

	handler := newFlowSandbox(t)
	systemd := useFlowSystemd(t, handler, nil)
	releases := filepath.Join(appDirOf(handler), "releases")

	activate := func(releaseID string) string {
		t.Helper()

		resp := handler.handleActivate(map[string]any{"appName": commandHandlerTestApp, argReleaseID: releaseID})
		if !resp.Success {
			t.Fatalf("activate %s: %s", releaseID, resp.Message)
		}

		return resp.Message
	}

	if r := handler.handleStage(stageArgs(writeStageUpload(t, handler, "1764700000", "a"), stageTestReleaseA)); !r.Success {
		t.Fatal(r.Message)
	}

	if msg := activate(stageTestReleaseA); msg != "Successfully activated release "+stageTestReleaseA+" for "+commandHandlerTestApp {
		t.Errorf("activate A = %q", msg)
	}

	if got := flowCurrentTarget(t, handler); got != filepath.Join(releases, stageTestReleaseA) {
		t.Fatalf("current -> %q after activating A", got)
	}

	if msg := activate(stageTestReleaseA); !strings.Contains(msg, "already active") {
		t.Errorf("re-activating the live release = %q, want a no-op", msg)
	}

	if r := handler.handleStage(stageArgs(writeStageUpload(t, handler, "1764700100", "b"), stageTestReleaseB)); !r.Success {
		t.Fatal(r.Message)
	}

	if got := flowCurrentTarget(t, handler); got != filepath.Join(releases, stageTestReleaseA) {
		t.Fatalf("staging B moved current to %q", got)
	}

	activate(stageTestReleaseB)

	if !slices.Contains(systemd.recorded(), "start "+flowUnitName(stageTestReleaseB)) {
		t.Errorf("systemctl calls = %v, want B started", systemd.recorded())
	}

	resp := handler.handleRollback(map[string]any{"appName": commandHandlerTestApp, argToRelease: stageTestReleaseA})
	if !resp.Success {
		t.Fatalf("rollback --toRelease: %s", resp.Message)
	}

	if got := flowCurrentTarget(t, handler); got != filepath.Join(releases, stageTestReleaseA) {
		t.Errorf("current -> %q after rolling back to A", got)
	}

	// B is now newer than the live release: a plain rollback must not pick it.
	requireFailureContaining(t, handler.handleRollback(map[string]any{"appName": commandHandlerTestApp}),
		"not enough releases")
}

// TestHandleActivateFailedGateKeepsThePreviousRelease is what lets the CLI
// skip rolling back the server that failed: the daemon already did.
func TestHandleActivateFailedGateKeepsThePreviousRelease(t *testing.T) {
	skipAsRoot(t)
	installFlowCaddyTools(t, "", 0)

	handler := newFlowSandbox(t)
	dirs := writeFlowReleases(t, handler, "1764600000-ccccccc")
	useFlowSystemd(t, handler, map[string]error{"start": errFlowSystemctl})

	if r := handler.handleStage(stageArgs(writeStageUpload(t, handler, "1764700000", "a"), stageTestReleaseA)); !r.Success {
		t.Fatal(r.Message)
	}

	requireFailureContaining(t,
		handler.handleActivate(map[string]any{"appName": commandHandlerTestApp, argReleaseID: stageTestReleaseA}),
		"failed to start service")

	if got := flowCurrentTarget(t, handler); got != dirs[0] {
		t.Errorf("current -> %q after a failed gate, want the previous release %q", got, dirs[0])
	}
}

func TestPruneSharedStaticKeepsTheLiveAndPreviousReleaseAssets(t *testing.T) {
	t.Parallel()

	appDir := t.TempDir()
	releases := filepath.Join(appDir, "releases")
	ids := []string{"100-prev", "200-s1", "300-live"}

	for _, id := range ids {
		writeCommandHandlerFile(t, filepath.Join(releases, id, "metadata.json"), `{"dist_dir":".next"}`)
		writeCommandHandlerFile(t, filepath.Join(releases, id, ".next", "static", id+".js"), id)
		writeCommandHandlerFile(t, filepath.Join(appDir, "shared_static", id+".js"), id)
	}

	err := os.Symlink(filepath.Join(releases, "300-live"), filepath.Join(appDir, "current"))
	if err != nil {
		t.Fatal(err)
	}

	err = pruneSharedStaticAt(appDir, 1, "100-prev")
	if err != nil {
		t.Fatal(err)
	}

	for id, want := range map[string]bool{"100-prev": true, "200-s1": false, "300-live": true} {
		if got := commandHandlerPathExists(filepath.Join(appDir, "shared_static", id+".js")); got != want {
			t.Errorf("shared_static/%s.js kept = %v, want %v", id, got, want)
		}
	}
}

func TestValidateReleaseID(t *testing.T) {
	t.Parallel()

	for _, good := range []string{"1764700000-abc1234", "1764700000-nogit", "176470000-a"} {
		err := validateReleaseID(good)
		if err != nil {
			t.Errorf("validateReleaseID(%q) = %v", good, err)
		}
	}

	for _, bad := range []string{"", "abc", "1764700000", "1764700000-ABC", "../../etc", "1764700000-a/../x", "--steps=5"} {
		err := validateReleaseID(bad)
		if err == nil {
			t.Errorf("validateReleaseID(%q) accepted a bad id", bad)
		}
	}
}
