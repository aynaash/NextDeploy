package adapter

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
)

// TestShimSourcesArePinned guards the JavaScript (and regex) sources the
// esbuild plugins inject. They were moved out of adapter.go and some long
// lines were split with `+` to satisfy the Go line limit; these digests were
// taken from the original single-literal sources, so any byte change —
// including an accidental edit while re-wrapping — fails here.
func TestShimSourcesArePinned(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		value  string
		sha256 string
	}{
		{name: "legacyBannerJS", value: legacyBannerJS, sha256: "2ae37e5d96a79c9f9f62dfc6f457c33b7bc526f0198a337e56e7714be80701e7"},
		{name: "nextServerBannerJS", value: nextServerBannerJS, sha256: "756b72e06b6923e2a0bf5c4a070ff78fecf91498078484c9f2c1aaa880063c55"},
		{name: "trimStubJS", value: trimStubJS, sha256: "845cd827796612c58d74aaf69385cbc52eb24ee1485090f634537d2f0f0ee18e"},
		{name: "dynamicRequireHelper", value: dynamicRequireHelper, sha256: "94c615005c0e6168ee051ddda146cfff92e5f4cbe7488b463bff75375c90871c"},
		{name: "requireHookShimJS", value: requireHookShimJS, sha256: "e808032a5e63e08d05c1edec7e488701afc3d6dd1bbfb6971dac6d7d1a28bfef"},
		{name: "nodeEnvironmentShimJS", value: nodeEnvironmentShimJS, sha256: "3109d257f7d27c3617b45413d0d82fbddee9140f23305a889543080d4c0dae1d"},
		{name: "loadManifestShimJS", value: loadManifestShimJS, sha256: "ab455a479b166440c59421905ccb6f438b3521630e1cb783e86d27f24fcc9e04"},
		{name: "fastSetImmediateShimJS", value: fastSetImmediateShimJS, sha256: "85ee953f68e2aaf644b1dc92619ab426e48b7b42ef344ffe8386fa9970fdb6b4"},
		{name: "nodeStubJS", value: nodeStubJS, sha256: "e8880f9ed2f63fe2ec4f8d50ef08fec8f40bb9b0e27a8233cbf734c4eb951142"},
		{name: "nodeNativeBridgeJS", value: nodeNativeBridgeJS, sha256: "5917ea46dc533a01cb291067d5ec79c5ac36eb93c015bea07583f98e5cbdff5c"},
		{name: "nodeNativeRequireJS", value: nodeNativeRequireJS, sha256: "356ed58959b00e650b5ef855db0d3476864289f420efedf9fa1408c2ace7e601"},
		{name: "configTSRequireHookShimJS", value: configTSRequireHookShimJS, sha256: "f1b9eaf6ff8b5499a6631c225406cac56f24496888362aaa14cc3eb963f451f6"},
		{name: "serveStaticShimJS", value: serveStaticShimJS, sha256: "64963a3d80193cb1f77a5c9b0823bc8a2474525aaae9b1ce7950a0a9e66cf393"},
		{name: "trimFilter", value: trimFilter, sha256: "f9af621721c7a47e6e3899b82ed6a0d0b78ea1a96c099ff20560d208ce8c9ea2"},
	}
	for _, testCase := range cases {
		sum := sha256.Sum256([]byte(testCase.value))
		if got := hex.EncodeToString(sum[:]); got != testCase.sha256 {
			t.Errorf("%s changed: sha256 %s, want %s", testCase.name, got, testCase.sha256)
		}
	}
}

func TestShimSourcesKeepSplitLinesIntact(t *testing.T) {
	t.Parallel()

	// Spot-check the exact lines that are split across Go string literals.
	for _, want := range []string{
		`  if (typeof spec === "string" && spec.includes("__nextdeploy_cf_cache_handler__") && ` +
			`globalThis.__nextdeployCacheHandler) {`,
		`  const err = new Error("Cannot find module '" + spec + "' (dynamic runtime import is not ` +
			`supported in Cloudflare Workers)");`,
	} {
		if !strings.Contains(dynamicRequireHelper, "\n"+want+"\n") {
			t.Errorf("dynamicRequireHelper lost line %q", want)
		}
	}

	if !strings.Contains(loadManifestShimJS, "skipParse, handleMissing, useEval }) {\n") {
		t.Error("loadManifestShimJS split line rejoined incorrectly")
	}

	if !strings.HasSuffix(legacyBannerJS, `process.env.NEXT_RUNTIME = process.env.NEXT_RUNTIME || "edge";`) {
		t.Errorf("legacyBannerJS tail changed: %q", legacyBannerJS)
	}
}
