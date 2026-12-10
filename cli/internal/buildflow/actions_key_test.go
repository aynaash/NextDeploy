package buildflow

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/cli/internal/fleet"
	"github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/nextbuild"
	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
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

	rebuilt, err := dep.ensureNextBuild(context.Background(), targetVPS, nextcore.OutputModeStandalone, "", vpsConfig(), log)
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

	_, err := dep.ensureNextBuild(context.Background(), targetVPS, nextcore.OutputModeStandalone, "", vpsConfig(), log)
	if err != nil {
		t.Fatal(err)
	}

	stamp, err := os.ReadFile(actionsKeyStampPath(""))
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(string(stamp), pinnedKey) || strings.TrimSpace(string(stamp)) != actionsKeyStamp(pinnedKey) {
		t.Fatalf("stamp = %q, want the key's hash and never the key", stamp)
	}

	if !builtWithPinnedKey("") {
		t.Error("a build made with the pinned key is not reported pinned")
	}

	// Same key: reused.
	rebuilt, err := dep.ensureNextBuild(context.Background(), targetVPS, nextcore.OutputModeStandalone, "", vpsConfig(), log)
	if err != nil || rebuilt {
		t.Fatalf("a build made with the same key was not reused: rebuilt=%v err=%v", rebuilt, err)
	}

	// Another key: rebuilt, on the Cloudflare paths too.
	t.Setenv(fleet.ActionsKeyEnv, otherKey)

	if builtWithPinnedKey("") || builtWithCurrentKey("") {
		t.Error("a build made with another key counts as pinned")
	}

	for _, engine := range []string{engineLegacy, "nextserver"} {
		writeFile(t, actionsKeyStampPath(""), actionsKeyStamp(pinnedKey))

		rebuilt, err = dep.ensureNextBuild(context.Background(), targetServerless, nextcore.OutputModeStandalone, "",
			serverlessConfig(providerCloudflare, engine), log)
		if err != nil || !rebuilt {
			t.Errorf("cloudflare %s reused a build made with another key: rebuilt=%v err=%v", engine, rebuilt, err)
		}
	}

	// No key now: an unstamped build counts as unpinned and is reused.
	t.Setenv(fleet.ActionsKeyEnv, "")

	err = os.Remove(actionsKeyStampPath(""))
	if err != nil {
		t.Fatal(err)
	}

	if !builtWithCurrentKey("") || builtWithPinnedKey("") {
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

	// The metadata step's build is the build: it ran with the key and is
	// stamped, so the standalone it left is reused.
	if !res.ActionsKeyPinned || fake.generateCalls != 1 || len(fake.builds) != 0 {
		t.Fatalf("pinned=%v metadata builds=%d builds=%v", res.ActionsKeyPinned, fake.generateCalls, fake.builds)
	}
}

// TestColdShipBuildsOnceWithAPinnedKey is the sim's fresh ship: the metadata
// step ran `next build` with the pinned key in the environment but left no
// stamp, so ensureNextBuild called it "a different Server Actions key" and
// built a second time. A cold build, in every output mode, runs once.
func TestColdShipBuildsOnceWithAPinnedKey(t *testing.T) {
	cases := []struct {
		name  string
		cfg   func() *config.NextDeployConfig
		mode  nextcore.OutputMode
		build func(t *testing.T)
	}{
		{"vps standalone", vpsConfig, nextcore.OutputModeStandalone, makeStandalone},
		{"vps default", vpsConfig, nextcore.OutputModeDefault, makeBuildID},
		{"vps export", vpsConfig, nextcore.OutputModeExport, makeBuildID},
		{
			"aws", func() *config.NextDeployConfig { return serverlessConfig("aws", "") },
			nextcore.OutputModeStandalone, makeStandalone,
		},
		{"cloudflare nextserver", func() *config.NextDeployConfig {
			return serverlessConfig(providerCloudflare, "nextserver")
		}, nextcore.OutputModeStandalone, makeStandalone},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			inTempProject(t)
			mkdir(t, "out")
			t.Setenv(fleet.ActionsKeyEnv, pinnedKey)

			fake := newFake()
			fake.generated = payloadFor(testCase.mode)
			fake.refreshed = fake.generated
			fake.onGenerate = func() {
				// `next build` empties .next, then writes its output.
				err := os.RemoveAll(".next")
				if err != nil {
					t.Fatal(err)
				}

				testCase.build(t)
			}

			log, buf := testLogger()

			res, err := fake.deps().run(context.Background(), opts(testCase.cfg(), log))
			if err != nil {
				t.Fatalf("run: %v", err)
			}

			if builds := fake.generateCalls + len(fake.builds); builds != 1 {
				t.Fatalf("a cold ship ran next build %d times (metadata %d, then %v):\n%s",
					builds, fake.generateCalls, fake.builds, buf.String())
			}

			if strings.Contains(buf.String(), "different Server Actions key") {
				t.Errorf("the build just made with the pinned key was called another key's:\n%s", buf.String())
			}

			if !res.ActionsKeyPinned {
				t.Error("the build made with the pinned key is not reported pinned")
			}
		})
	}
}

// TestReuseStillNeedsTheStampOutsideStandalone: a default-mode build is now
// reused like a standalone one, so it must check the key the same way.
func TestReuseStillNeedsTheStampOutsideStandalone(t *testing.T) {
	inTempProject(t)
	makeBuildID(t)
	t.Setenv(fleet.ActionsKeyEnv, pinnedKey)

	fake := newFake()
	log, buf := testLogger()
	dep := fake.deps()

	for _, stamp := range []string{"", "sha256:0000\n"} {
		if stamp != "" {
			writeFile(t, actionsKeyStampPath(""), stamp)
		}

		rebuilt, err := dep.ensureNextBuild(context.Background(), targetVPS, nextcore.OutputModeDefault, "", vpsConfig(), log)
		if err != nil || !rebuilt {
			t.Fatalf("stamp %q: a build without the pinned key was reused: rebuilt=%v err=%v\n%s",
				stamp, rebuilt, err, buf.String())
		}
	}

	// runBuild stamped it: now it is reused.
	rebuilt, err := dep.ensureNextBuild(context.Background(), targetVPS, nextcore.OutputModeDefault, "", vpsConfig(), log)
	if err != nil || rebuilt {
		t.Fatalf("a default-mode build made with the key was not reused: rebuilt=%v err=%v", rebuilt, err)
	}
}

// TestMetadataBuildFailureLeavesNoStamp: a failed metadata build must not
// leave the old build's stamp behind.
func TestMetadataBuildFailureLeavesNoStamp(t *testing.T) {
	inTempProject(t)
	makeStandalone(t)
	t.Setenv(fleet.ActionsKeyEnv, pinnedKey)
	writeFile(t, actionsKeyStampPath(""), actionsKeyStamp(pinnedKey))

	fake := newFake()
	fake.generateErr = errFakeMetadata
	log, _ := testLogger()

	_, err := fake.deps().run(context.Background(), opts(vpsConfig(), log))
	if !errors.Is(err, errFakeMetadata) {
		t.Fatalf("err = %v, want the metadata error", err)
	}

	if builtWithCurrentKey("") {
		t.Error("a failed build kept the stamp of the build it replaced")
	}

	// A stamp that cannot be cleared stops the build before it runs.
	err = os.RemoveAll(".next")
	if err != nil {
		t.Fatal(err)
	}

	mkdir(t, actionsKeyStampPath("")+"/x")

	fake = newFake()

	_, err = fake.deps().run(context.Background(), opts(vpsConfig(), log))
	if err == nil || fake.generateCalls != 0 {
		t.Fatalf("ran the metadata build over a stamp it could not clear: err=%v calls=%d", err, fake.generateCalls)
	}
}

// makeBuildID creates .next/BUILD_ID, which every finished build leaves.
func makeBuildID(t *testing.T) {
	t.Helper()

	writeFile(t, defaultDistDir+"/"+buildIDFile, "build-1")
}

func TestStampFailuresAreHandled(t *testing.T) {
	inTempProject(t)
	t.Setenv(fleet.ActionsKeyEnv, pinnedKey)

	log, buf := testLogger()

	// No .next: the stamp cannot be written; a warning, not a failure.
	stampActionsKey("", log)

	if !strings.Contains(buf.String(), "Server Actions key") {
		t.Errorf("no warning:\n%s", buf.String())
	}

	// A non-empty directory in the stamp's place cannot be removed.
	mkdir(t, actionsKeyStampPath("")+"/x")

	err := clearActionsKeyStamp("")
	if err == nil {
		t.Error("clearActionsKeyStamp ignored a stamp it could not remove")
	}

	_, err = newFake().deps().runBuild(context.Background(), nextbuild.TargetVPS, "", log)
	if err == nil {
		t.Error("runBuild ran over a stamp it could not clear")
	}

	if builtActionsKeyStamp("") != noActionsKeyStamp {
		t.Error("an unreadable stamp must count as unpinned")
	}

	err = os.RemoveAll(".next")
	if err != nil {
		t.Fatal(err)
	}

	writeFile(t, actionsKeyStampPath(""), "\n")

	if builtActionsKeyStamp("") != noActionsKeyStamp {
		t.Error("an empty stamp must count as unpinned")
	}
}
