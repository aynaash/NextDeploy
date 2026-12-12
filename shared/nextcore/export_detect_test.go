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

// next.config.mts is a config file Next loads (CONFIG_FILES, when Node strips
// types natively), but the raw scan read only .js, .mjs and .ts, so an
// export-mode app configured in next.config.mts was not detected.
func TestRawNextConfigDeclaresExportReadsEveryConfigName(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"next.config.js", "next.config.mjs", "next.config.ts", "next.config.mts"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()

			err := os.WriteFile(filepath.Join(dir, name), []byte(`export default { output: 'export' }`), 0o600)
			if err != nil {
				t.Fatal(err)
			}

			if !rawNextConfigDeclaresExport(dir) {
				t.Errorf("%s declaring output: 'export' was not detected", name)
			}

			if !hasNextJSStructure(dir) {
				t.Errorf("%s is not taken as a Next.js marker", name)
			}
		})
	}
}

// Next loads only the first config file in CONFIG_FILES order, so a stray
// next.config.mts beside the next.config.js Next really uses doesn't count.
func TestRawNextConfigDeclaresExportReadsOnlyTheLoadedFile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	for name, src := range map[string]string{
		"next.config.js":  `module.exports = { output: 'standalone' }`,
		"next.config.mts": `export default { output: 'export' }`,
	} {
		err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}

	if rawNextConfigDeclaresExport(dir) {
		t.Error("next.config.mts was read although Next loads next.config.js first")
	}
}
