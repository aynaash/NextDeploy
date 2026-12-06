package nextcompile

import (
	"os"
	"path/filepath"
	"testing"
)

// C4 — parse the REAL server-reference-manifest.json captured from Next 14.2 and
// Next 15.1 builds (testdata/fixtures). Next 14's `workers` value is a bare
// string moduleId; Next 15's is a {moduleId, async} object. Both must parse
// (the old map[string]string aborted on the Next 15 object), and both must set
// Module to the module path and Export to the moduleId.
func TestParseUpstreamManifest_RealFixtures(t *testing.T) {
	cases := []struct {
		dir          string
		wantModuleID string
	}{
		{"next14", "9459"},
		{"next15", "1149"},
	}
	for _, testCase := range cases {
		t.Run(testCase.dir, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join("testdata", "fixtures", testCase.dir, "server-reference-manifest.json"))
			if err != nil {
				t.Fatalf("read fixture: %v", err)
			}

			manifest, err := parseUpstreamManifest(data)
			if err != nil {
				t.Fatalf("parse %s manifest: %v", testCase.dir, err)
			}

			if len(manifest.Actions) == 0 {
				t.Fatalf("%s: expected at least one action, got none", testCase.dir)
			}

			for actionID, action := range manifest.Actions {
				if action.Module != "app/page" {
					t.Errorf("%s action %s: Module = %q, want the module path \"app/page\"", testCase.dir, actionID, action.Module)
				}

				if action.Export != testCase.wantModuleID {
					t.Errorf("%s action %s: Export(moduleId) = %q, want %q", testCase.dir, actionID, action.Export, testCase.wantModuleID)
				}

				if action.Runtime != ActionRuntimeNode {
					t.Errorf("%s action %s: Runtime = %q, want node", testCase.dir, actionID, action.Runtime)
				}
			}
		})
	}
}
