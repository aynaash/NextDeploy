package buildflow

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/cli/internal/fleet"
	"github.com/aynaash/nextdeploy/v2/shared/nextbuild"
)

// Two valid AES-256 keys (base64 of 32 bytes).
const (
	pinnedKey = "AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE="
	otherKey  = "BwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwc="
)

// TestIncrementalSkipRebuildsWhenTheActionsKeyChanged is finding 9: the sim
// pinned a key, said so, and shipped a .next built without it. The commit
// and config were unchanged, so the build was reused; every action got an
// ID the pinned key never produces.
func TestIncrementalSkipRebuildsWhenTheActionsKeyChanged(t *testing.T) {
	inTempProject(t)
	makeStandalone(t)
	// Built before the key was pinned: another key's stamp.
	writeFile(t, ".next/nextdeploy-actions-key", "sha256:0000\n")
	t.Setenv(fleet.ActionsKeyEnv, pinnedKey)

	fake := newFake()
	fake.stateErr = nil // Commit and config unchanged.

	log, buf := testLogger()
	dep := fake.deps()

	_, skipped, err := dep.incrementalSkip(opts(serverlessConfig("aws", ""), log))
	if err != nil {
		t.Fatalf("incrementalSkip: %v", err)
	}

	if skipped {
		t.Fatalf("a build made with another Server Actions key was reused:\n%s", buf.String())
	}
}

// TestEnsureNextBuildRebuildsABuildMadeWithoutTheKey is finding 9's second
// half: ensureNextBuild skipped whenever .next/standalone existed.
func TestEnsureNextBuildRebuildsABuildMadeWithoutTheKey(t *testing.T) {
	inTempProject(t)
	makeStandalone(t)
	t.Setenv(fleet.ActionsKeyEnv, pinnedKey)

	fake := newFake()
	log, buf := testLogger()
	dep := fake.deps()

	rebuilt, err := dep.ensureNextBuild(context.Background(), targetVPS, vpsConfig(), log)
	if err != nil {
		t.Fatalf("ensureNextBuild: %v", err)
	}

	if !rebuilt || len(fake.builds) != 1 || fake.builds[0] != nextbuild.TargetVPS {
		t.Fatalf("an unpinned build was reused under a pinned key: rebuilt=%v builds=%v\n%s",
			rebuilt, fake.builds, buf.String())
	}
}

func TestActionsKeyStampFollowsTheBuild(t *testing.T) {
	inTempProject(t)
	makeStandalone(t)
	t.Setenv(fleet.ActionsKeyEnv, pinnedKey)

	fake := newFake()
	log, _ := testLogger()
	dep := fake.deps()

	_, err := dep.ensureNextBuild(context.Background(), targetVPS, vpsConfig(), log)
	if err != nil {
		t.Fatal(err)
	}

	stamp, err := os.ReadFile(actionsKeyStampFile)
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(string(stamp), pinnedKey) || strings.TrimSpace(string(stamp)) != actionsKeyStamp(pinnedKey) {
		t.Fatalf("stamp = %q, want the key's hash and never the key", stamp)
	}

	if !builtWithPinnedKey() {
		t.Error("a build made with the pinned key is not reported pinned")
	}

	// Same key: reused.
	rebuilt, err := dep.ensureNextBuild(context.Background(), targetVPS, vpsConfig(), log)
	if err != nil || rebuilt {
		t.Fatalf("a build made with the same key was not reused: rebuilt=%v err=%v", rebuilt, err)
	}

	// Another key: rebuilt, on the Cloudflare paths too.
	t.Setenv(fleet.ActionsKeyEnv, otherKey)

	if builtWithPinnedKey() || builtWithCurrentKey() {
		t.Error("a build made with another key counts as pinned")
	}

	for _, engine := range []string{engineLegacy, "nextserver"} {
		writeFile(t, actionsKeyStampFile, actionsKeyStamp(pinnedKey))

		rebuilt, err = dep.ensureNextBuild(context.Background(), targetServerless,
			serverlessConfig(providerCloudflare, engine), log)
		if err != nil || !rebuilt {
			t.Errorf("cloudflare %s reused a build made with another key: rebuilt=%v err=%v", engine, rebuilt, err)
		}
	}

	// No key now: an unstamped build counts as unpinned and is reused.
	t.Setenv(fleet.ActionsKeyEnv, "")

	err = os.Remove(actionsKeyStampFile)
	if err != nil {
		t.Fatal(err)
	}

	if !builtWithCurrentKey() || builtWithPinnedKey() {
		t.Error("an unstamped build with no key set must be reused and never called pinned")
	}
}

func TestActionsKeyStampOfNoKey(t *testing.T) {
	if actionsKeyStamp("") != noActionsKeyStamp {
		t.Errorf("no key = %q", actionsKeyStamp(""))
	}

	if actionsKeyStamp(pinnedKey) == actionsKeyStamp(otherKey) {
		t.Error("two keys share a stamp")
	}
}

func TestRunReportsWhetherTheBuildIsPinned(t *testing.T) {
	inTempProject(t)
	makeStandalone(t)
	t.Setenv(fleet.ActionsKeyEnv, pinnedKey)

	fake := newFake()
	log, _ := testLogger()
	dep := fake.deps()

	res, err := dep.run(context.Background(), opts(serverlessConfig("aws", ""), log))
	if err != nil {
		t.Fatal(err)
	}

	if !res.ActionsKeyPinned || len(fake.builds) != 1 {
		t.Fatalf("pinned=%v builds=%v", res.ActionsKeyPinned, fake.builds)
	}
}

func TestStampFailuresAreHandled(t *testing.T) {
	inTempProject(t)
	t.Setenv(fleet.ActionsKeyEnv, pinnedKey)

	log, buf := testLogger()

	// No .next: the stamp cannot be written; a warning, not a failure.
	stampActionsKey(log)

	if !strings.Contains(buf.String(), "Server Actions key") {
		t.Errorf("no warning:\n%s", buf.String())
	}

	// A non-empty directory in the stamp's place cannot be removed.
	mkdir(t, actionsKeyStampFile+"/x")

	err := clearActionsKeyStamp()
	if err == nil {
		t.Error("clearActionsKeyStamp ignored a stamp it could not remove")
	}

	_, err = newFake().deps().runBuild(context.Background(), nextbuild.TargetVPS, log)
	if err == nil {
		t.Error("runBuild ran over a stamp it could not clear")
	}

	if builtActionsKeyStamp() != noActionsKeyStamp {
		t.Error("an unreadable stamp must count as unpinned")
	}

	err = os.RemoveAll(".next")
	if err != nil {
		t.Fatal(err)
	}

	writeFile(t, actionsKeyStampFile, "\n")

	if builtActionsKeyStamp() != noActionsKeyStamp {
		t.Error("an empty stamp must count as unpinned")
	}
}
