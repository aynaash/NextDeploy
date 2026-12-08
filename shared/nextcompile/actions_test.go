package nextcompile

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDetectServerActions_NodeOnly(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, ".next", "server", upstreamActionManifestName),
		`{
			"node": {
				"abc123": { "workers": { "app/actions/page": "createPost" } },
				"def456": { "workers": { "app/dashboard/page": "deleteItem" } }
			},
			"edge": {},
			"encryption": { "key": "deadbeef" }
		}`)

	manifest, err := DetectServerActions(dir, ".next")
	if err != nil {
		t.Fatalf("DetectServerActions: %v", err)
	}

	if got := len(manifest.Actions); got != 2 {
		t.Errorf("action count: got %d, want 2", got)
	}

	if manifest.Actions["abc123"].Export != "createPost" {
		t.Errorf("abc123 export: %+v", manifest.Actions["abc123"])
	}

	if manifest.Actions["abc123"].Runtime != ActionRuntimeNode {
		t.Errorf("abc123 runtime: got %s", manifest.Actions["abc123"].Runtime)
	}
}

func TestDetectServerActions_NodePreferredOverEdge(t *testing.T) {
	dir := t.TempDir()
	// Same action ID in both runtimes — node must win.
	writeFile(t, filepath.Join(dir, ".next", "server", upstreamActionManifestName),
		`{
			"node": { "shared1": { "workers": { "mod-node": "fn" } } },
			"edge": { "shared1": { "workers": { "mod-edge": "fn" } } }
		}`)

	m, err := DetectServerActions(dir, ".next")
	if err != nil {
		t.Fatal(err)
	}

	got := m.Actions["shared1"]
	if got.Runtime != ActionRuntimeNode {
		t.Errorf("expected node runtime to win, got %s", got.Runtime)
	}

	if got.Module != "mod-node" {
		t.Errorf("expected node module, got %s", got.Module)
	}
}

func TestDetectServerActions_EdgeOnlyWhenNoNode(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, ".next", "server", upstreamActionManifestName),
		`{
			"node": {},
			"edge": { "only-edge": { "workers": { "mod-edge": "hit" } } }
		}`)

	m, err := DetectServerActions(dir, ".next")
	if err != nil {
		t.Fatal(err)
	}

	got := m.Actions["only-edge"]
	if got.Runtime != ActionRuntimeEdge {
		t.Errorf("expected edge runtime, got %s", got.Runtime)
	}

	if got.Module != "mod-edge" {
		t.Errorf("module: %s", got.Module)
	}
}

func TestDetectServerActions_Stable(t *testing.T) {
	// Multiple workers per action — pick the lex-smallest module. Run twice
	// to confirm the choice doesn't depend on map iteration order.
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, ".next", "server", upstreamActionManifestName),
		`{
			"node": {
				"multi": { "workers": { "zzz-mod": "alpha", "aaa-mod": "alpha", "mmm-mod": "alpha" } }
			},
			"edge": {}
		}`)

	for run := range 5 {
		manifest, err := DetectServerActions(dir, ".next")
		if err != nil {
			t.Fatal(err)
		}

		if got := manifest.Actions["multi"].Module; got != "aaa-mod" {
			t.Errorf("run %d picked %q, want aaa-mod", run, got)
		}
	}
}

func TestDetectServerActions_MissingFile(t *testing.T) {
	dir := t.TempDir()

	_, err := DetectServerActions(dir, ".next")
	if !errors.Is(err, ErrNoActionManifest) {
		t.Errorf("expected ErrNoActionManifest, got %v", err)
	}
}

func TestDetectServerActions_StandaloneFlatLayout(t *testing.T) {
	// Some standalone builds flatten server/ to the top — test that fallback.
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "server", upstreamActionManifestName),
		`{"node":{"flat":{"workers":{"m":"fn"}}},"edge":{}}`)

	m, err := DetectServerActions(dir, ".next")
	if err != nil {
		t.Fatalf("fallback failed: %v", err)
	}

	if _, ok := m.Actions["flat"]; !ok {
		t.Error("action missing from flat-layout read")
	}
}

func TestEmitActionManifest_RoundTrip(t *testing.T) {
	dir := t.TempDir()
	manifest := &ActionManifest{
		SchemaVersion: actionManifestSchemaVersion,
		Actions: map[string]Action{
			"a1": {ID: "a1", Module: "mod-1", Export: "doThing", NumericExport: false, Async: false, Runtime: ActionRuntimeNode},
		},
		EncryptionKey: "",
	}

	path, err := EmitActionManifest(manifest, dir)
	if err != nil {
		t.Fatal(err)
	}

	expected := filepath.Join(dir, "_nextdeploy", "action_manifest.json")
	if path != expected {
		t.Errorf("path: got %s, want %s", path, expected)
	}

	data, err := os.ReadFile(path) // #nosec G304
	if err != nil {
		t.Fatal(err)
	}

	var back ActionManifest

	err = json.Unmarshal(data, &back)
	if err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, data)
	}

	if back.Actions["a1"].Export != "doThing" {
		t.Errorf("round trip lost export: %+v", back.Actions)
	}

	if back.Actions["a1"].Runtime != ActionRuntimeNode {
		t.Errorf("round trip lost runtime: %+v", back.Actions)
	}
}

func TestEmitActionManifest_EmptyStillWritten(t *testing.T) {
	dir := t.TempDir()

	path, err := EmitActionManifest(nil, dir)
	if err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(path) // #nosec G304
	if err != nil {
		t.Fatal(err)
	}

	var back ActionManifest

	err = json.Unmarshal(data, &back)
	if err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}

	if len(back.Actions) != 0 {
		t.Errorf("expected empty actions, got %+v", back.Actions)
	}

	if back.SchemaVersion != actionManifestSchemaVersion {
		t.Errorf("schema version missing: %s", back.SchemaVersion)
	}
}

// Next encrypts the variables a closure-bound inline "use server" function
// captures, with the key from server-reference-manifest.json. Without the key
// the compiled action's decryptActionBoundArgs throws, so it must reach the
// Worker's action manifest.
func TestDetectServerActions_CarriesEncryptionKey(t *testing.T) {
	// An obviously fake 32-byte key, built at runtime so it reads as a fixture.
	fakeKey := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32)))
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, ".next", "server", upstreamActionManifestName),
		`{"node": {"abc123": {"workers": {"app/page": {"moduleId": "7", "async": false}}}}, "edge": {},
		  "encryptionKey": "`+fakeKey+`"}`)

	manifest, err := DetectServerActions(dir, ".next")
	if err != nil {
		t.Fatalf("DetectServerActions: %v", err)
	}

	if manifest.EncryptionKey != fakeKey {
		t.Fatalf("encryption key: got %q", manifest.EncryptionKey)
	}

	out := t.TempDir()

	path, err := EmitActionManifest(manifest, out)
	if err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(path) // #nosec G304 -- test temp dir
	if err != nil {
		t.Fatal(err)
	}

	var back map[string]any

	err = json.Unmarshal(data, &back)
	if err != nil {
		t.Fatal(err)
	}

	if back["encryptionKey"] != fakeKey {
		t.Fatalf("emitted manifest lost the key: %s", data)
	}
}

// Draft mode compares the __prerender_bypass cookie with the build's
// previewModeId. Nothing set Payload.PreviewModeID outside tests, so every
// deployed Worker had an empty one and draft mode could never turn on.
func TestDetectPreviewModeID(t *testing.T) {
	dir := t.TempDir()

	if got := DetectPreviewModeID(dir, ""); got != "" {
		t.Fatalf("no prerender-manifest: got %q, want empty", got)
	}

	writeFile(t, filepath.Join(dir, ".next", "prerender-manifest.json"),
		`{"version":4,"routes":{},"preview":{"previewModeId":"9f2c","previewModeSigningKey":"k","previewModeEncryptionKey":"e"}}`)

	if got := DetectPreviewModeID(dir, ""); got != "9f2c" {
		t.Fatalf("previewModeId: got %q, want 9f2c", got)
	}

	writeFile(t, filepath.Join(dir, "build", "prerender-manifest.json"), `{"preview":{"previewModeId":"custom"}}`)

	if got := DetectPreviewModeID(dir, "build"); got != "custom" {
		t.Fatalf("custom distDir: got %q, want custom", got)
	}

	writeFile(t, filepath.Join(dir, "bad", "prerender-manifest.json"), `{not json`)

	if got := DetectPreviewModeID(dir, "bad"); got != "" {
		t.Fatalf("malformed manifest: got %q, want empty", got)
	}
}
