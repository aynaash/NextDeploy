package nextcore

import (
	"os"
	"path/filepath"
	"testing"
)

// The raw next.config scan used to match only `output: 'export'` and
// `output: "export"` with exactly one space, so other valid spellings were
// missed when the config could not be evaluated.
func TestRawNextConfigDeclaresExportSpellings(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		src  string
		want bool
	}{
		{"single quote one space", `module.exports = { output: 'export' }`, true},
		{"double quote one space", `export default { output: "export" }`, true},
		{"no space", `export default {output:'export'}`, true},
		{"space before colon", `export default { output :  "export" }`, true},
		{"tab and newline", "export default {\n\toutput:\n\t\t'export',\n}", true},
		{"backtick", "export default { output: `export` }", true},
		{"quoted key", `export default { "output": "export" }`, true},
		{"standalone", `export default { output: 'standalone' }`, false},
		{"other key", `export default { myoutput: 'export' }`, false},
		{"export prefix only", `export default { output: 'exported' }`, false},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()

			err := os.WriteFile(filepath.Join(dir, nextConfigMJSFileName), []byte(testCase.src), 0o600)
			if err != nil {
				t.Fatal(err)
			}

			got := rawNextConfigDeclaresExport(dir)
			if got != testCase.want {
				t.Errorf("rawNextConfigDeclaresExport(%q) = %v, want %v", testCase.src, got, testCase.want)
			}
		})
	}
}
