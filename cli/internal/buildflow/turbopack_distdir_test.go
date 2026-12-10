package buildflow

import (
	"strings"
	"testing"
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
	makeStandalone(t)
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
