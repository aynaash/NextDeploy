package buildflow

import (
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/cli/internal/fleet"
	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

// A custom next.config distDir moves Turbopack's chunks to
// <distDir>/server/chunks. Detection hard-coded .next, so a Turbopack build
// in build/ looked like Webpack and the legacy Cloudflare engine skipped the
// `next build --webpack` it needs.
func TestSkipAllowed_LegacyEngineSeesTurbopackInCustomDistDir(t *testing.T) {
	inTempProject(t)

	log, _ := testLogger()
	legacy := opts(serverlessConfig(providerCloudflare, engineLegacy), log)

	writeFile(t, metadataSource, `{"dist_dir":"build"}`)

	if !skipAllowed(legacy) {
		t.Fatal("legacy engine without Turbopack output should allow the skip")
	}

	writeFile(t, "build/server/chunks/ssr/[turbopack]_runtime.js", "// chunk")

	if skipAllowed(legacy) {
		t.Error("legacy engine on Turbopack output in distDir build/ must rebuild")
	}
}

func TestLastBuildDistDir(t *testing.T) {
	inTempProject(t)

	if got := lastBuildDistDir(); got != "" {
		t.Errorf("no metadata: lastBuildDistDir() = %q, want \"\"", got)
	}

	writeFile(t, metadataSource, `not json`)

	if got := lastBuildDistDir(); got != "" {
		t.Errorf("bad metadata: lastBuildDistDir() = %q, want \"\"", got)
	}

	writeFile(t, metadataSource, `{"dist_dir":"build"}`)

	if got := lastBuildDistDir(); got != "build" {
		t.Errorf("lastBuildDistDir() = %q, want build", got)
	}
}

// ensureNextBuild gets distDir from the fresh metadata; the nextserver branch
// must look for Turbopack chunks there too.
func TestEnsureCloudflareBuild_TurbopackInCustomDistDir(t *testing.T) {
	inTempProject(t)
	writeFile(t, "build/standalone/server.js", "// server")
	writeFile(t, "build/server/chunks/[root-of-the-server]__abc._.js", "// chunk")

	fake := newFake()
	log, buf := testLogger()
	dep := fake.deps()

	rebuilt, err := dep.ensureCloudflareBuild(t.Context(), serverlessConfig(providerCloudflare, "nextserver"), "build", log)
	if err != nil || rebuilt {
		t.Fatalf("ensureCloudflareBuild = %v, %v; want no rebuild", rebuilt, err)
	}

	if !strings.Contains(buf.String(), "Existing Turbopack standalone detected") {
		t.Errorf("log does not name the Turbopack standalone:\n%s", buf.String())
	}
}

// Regression: the reuse checks looked for .next/standalone, .next/BUILD_ID
// and .next/nextdeploy-actions-key whatever next.config `distDir` said, so
// with `distDir: 'build'` no build was ever found and every ship ran
// `next build` again. They now look in the build's distDir.
func TestEnsureNextBuildReusesABuildInCustomDistDir(t *testing.T) {
	for _, test := range []struct {
		name   string
		mode   nextcore.OutputMode
		marker string
	}{
		{name: "standalone", mode: nextcore.OutputModeStandalone, marker: "build/standalone/server.js"},
		{name: "default output", mode: nextcore.OutputModeDefault, marker: "build/" + buildIDFile},
	} {
		t.Run(test.name, func(t *testing.T) {
			inTempProject(t)
			writeFile(t, test.marker, "x")

			fake := newFake()
			log, buf := testLogger()

			rebuilt, err := fake.deps().ensureNextBuild(t.Context(), targetVPS, test.mode, "build", vpsConfig(), log)
			if err != nil || rebuilt || len(fake.builds) != 0 {
				t.Fatalf("ensureNextBuild = %v, %v (builds %v); want the build in build/ reused\n%s",
					rebuilt, err, fake.builds, buf.String())
			}
		})
	}
}

// The Server Actions key stamp goes into the distDir the build used, so a
// pinned key is recognized on the next ship instead of forcing a rebuild.
func TestActionsKeyStampFollowsDistDir(t *testing.T) {
	inTempProject(t)
	t.Setenv(fleet.ActionsKeyEnv, pinnedKey)
	mkdir(t, "build")

	log, buf := testLogger()
	stampActionsKey("build", log)

	if !builtWithPinnedKey("build") {
		t.Fatalf("stamp in build/ not recognized:\n%s", buf.String())
	}

	if builtWithPinnedKey("") {
		t.Error("a stamp in build/ also counted for .next")
	}

	err := clearActionsKeyStamp("build")
	if err != nil || builtWithPinnedKey("build") {
		t.Errorf("clearActionsKeyStamp(build) = %v, stamp still recognized: %v", err, builtWithPinnedKey("build"))
	}
}
