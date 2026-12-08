package nextcompile

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestModuleIDFromWorker(t *testing.T) {
	cases := map[string]workerRef{
		`"9459"`:                            {ID: "9459", Numeric: false, Async: false},
		`{"moduleId":"1149","async":false}`: {ID: "1149", Numeric: false, Async: false},
		`{"moduleId":42}`:                   {ID: "42", Numeric: true, Async: false},
		`{"moduleId":134228,"async":true}`:  {ID: "134228", Numeric: true, Async: true},
		`{"async":true}`:                    {ID: "", Numeric: false, Async: false},
		`[1,2]`:                             {ID: "", Numeric: false, Async: false},
	}
	for raw, want := range cases {
		if got := moduleIDFromWorker(json.RawMessage(raw)); got != want {
			t.Errorf("moduleIDFromWorker(%s) = %+v, want %+v", raw, got, want)
		}
	}
}

// Turbopack keys its module registry with a Map, so the numeric id 134228
// and the string "134228" are different modules there: the manifest must say
// which one the build used. An async worker returns a promise from require,
// which React's decoder unwraps only when told.
func TestParseUpstreamManifestKeepsModuleIDKindAndAsync(t *testing.T) {
	manifest, err := parseUpstreamManifest([]byte(`{"node":{
		"t":{"workers":{"app/page":{"moduleId":134228,"async":true}}},
		"w":{"workers":{"app/page":"9459"}}}}`))
	if err != nil {
		t.Fatal(err)
	}

	want := map[string]Action{
		"t": {ID: "t", Module: "app/page", Export: "134228", NumericExport: true, Async: true, Runtime: ActionRuntimeNode},
		"w": {ID: "w", Module: "app/page", Export: "9459", NumericExport: false, Async: false, Runtime: ActionRuntimeNode},
	}
	for id, a := range want {
		if got := manifest.Actions[id]; got != a {
			t.Errorf("action %s = %+v, want %+v", id, got, a)
		}
	}

	buf, err := json.Marshal(manifest.Actions["t"])
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(buf), `"numericExport":true`) || !strings.Contains(string(buf), `"async":true`) {
		t.Errorf("marshaled action %s lacks numericExport/async", buf)
	}

	buf, err = json.Marshal(manifest.Actions["w"])
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(string(buf), "numericExport") || strings.Contains(string(buf), "async") {
		t.Errorf("a plain string worker should marshal without the flags: %s", buf)
	}
}

func TestAddUpstreamActions(t *testing.T) {
	out := newEmptyActionManifest()
	node := map[string]upstreamEntry{
		"shared": {Workers: map[string]json.RawMessage{"b-mod": json.RawMessage(`"2"`), "a-mod": json.RawMessage(`"1"`)}, Layer: nil},
		"empty":  {Workers: map[string]json.RawMessage{}, Layer: nil},
	}
	edge := map[string]upstreamEntry{
		"shared":    {Workers: map[string]json.RawMessage{"edge-mod": json.RawMessage(`"9"`)}, Layer: nil},
		"empty":     {Workers: map[string]json.RawMessage{"edge-only": json.RawMessage(`"7"`)}, Layer: nil},
		"edge-only": {Workers: map[string]json.RawMessage{"z": json.RawMessage(`{"moduleId":"3"}`)}, Layer: nil},
	}

	addUpstreamActions(out, node, ActionRuntimeNode)
	addUpstreamActions(out, edge, ActionRuntimeEdge)

	want := map[string]Action{
		"shared":    {ID: "shared", Module: "a-mod", Export: "1", NumericExport: false, Async: false, Runtime: ActionRuntimeNode},
		"empty":     {ID: "empty", Module: "edge-only", Export: "7", NumericExport: false, Async: false, Runtime: ActionRuntimeEdge},
		"edge-only": {ID: "edge-only", Module: "z", Export: "3", NumericExport: false, Async: false, Runtime: ActionRuntimeEdge},
	}
	if len(out.Actions) != len(want) {
		t.Fatalf("actions = %+v, want %+v", out.Actions, want)
	}

	for actionID, action := range want {
		if out.Actions[actionID] != action {
			t.Errorf("%s = %+v, want %+v", actionID, out.Actions[actionID], action)
		}
	}
}

func TestParseUpstreamManifest_Malformed(t *testing.T) {
	_, err := parseUpstreamManifest([]byte("{"))
	if err == nil || !strings.Contains(err.Error(), "parse server-reference-manifest") {
		t.Errorf("want a parse error, got %v", err)
	}
}

func TestNewEmptyActionManifest(t *testing.T) {
	manifest := newEmptyActionManifest()
	if manifest.SchemaVersion != actionManifestSchemaVersion || manifest.Actions == nil || len(manifest.Actions) != 0 {
		t.Errorf("got %+v", manifest)
	}
}

func TestDetectServerActions_UnreadableCandidateIsAnError(t *testing.T) {
	dir := t.TempDir()
	// A directory where the manifest file should be: exists, but unreadable
	// as a file. Must surface, not be masked as "no actions".
	err := os.MkdirAll(filepath.Join(dir, ".next", "server", upstreamActionManifestName), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	_, err = DetectServerActions(dir, "")
	if err == nil || !strings.Contains(err.Error(), "read ") {
		t.Errorf("want a read error, got %v", err)
	}
}

func TestEmitActionManifest_ErrorPaths(t *testing.T) {
	blocked := writeScannerTestFile(t, t.TempDir(), "file", "")

	_, err := EmitActionManifest(nil, blocked)
	if err == nil || !strings.Contains(err.Error(), "mkdir _nextdeploy") {
		t.Errorf("want mkdir error, got %v", err)
	}

	outDir := t.TempDir()

	err = os.MkdirAll(filepath.Join(outDir, "_nextdeploy", "action_manifest.json"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	_, err = EmitActionManifest(nil, outDir)
	if err == nil || !strings.Contains(err.Error(), "write action manifest") {
		t.Errorf("want write error, got %v", err)
	}
}
