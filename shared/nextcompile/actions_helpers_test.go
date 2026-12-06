package nextcompile

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestModuleIDFromWorker(t *testing.T) {
	cases := map[string]string{
		`"9459"`:                            "9459",
		`{"moduleId":"1149","async":false}`: "1149",
		`{"moduleId":42}`:                   "42",
		`{"async":true}`:                    "",
		`[1,2]`:                             "",
	}
	for raw, want := range cases {
		if got := moduleIDFromWorker(json.RawMessage(raw)); got != want {
			t.Errorf("moduleIDFromWorker(%s) = %q, want %q", raw, got, want)
		}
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
		"shared":    {ID: "shared", Module: "a-mod", Export: "1", Runtime: ActionRuntimeNode},
		"empty":     {ID: "empty", Module: "edge-only", Export: "7", Runtime: ActionRuntimeEdge},
		"edge-only": {ID: "edge-only", Module: "z", Export: "3", Runtime: ActionRuntimeEdge},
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
