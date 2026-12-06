package nextcompile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorkerExtensionExports(t *testing.T) {
	cases := []struct {
		name string
		in   []string
		want string
	}{
		{name: "none", in: nil, want: ""},
		{name: "blank skipped", in: []string{"", "   "}, want: ""},
		{
			name: "trimmed and quoted",
			in:   []string{" ./ext/do.ts ", "./ext/wf.ts"},
			want: "export * from \"./ext/do.ts\";\nexport * from \"./ext/wf.ts\";\n",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := workerExtensionExports(testCase.in); got != testCase.want {
				t.Errorf("got %q, want %q", got, testCase.want)
			}
		})
	}
}

func TestEmitWorkerEntry(t *testing.T) {
	path, err := EmitWorkerEntry(t.TempDir(), "./ext/do.ts")
	if err != nil {
		t.Fatal(err)
	}

	if filepath.Base(path) != "worker_entry.mjs" {
		t.Errorf("path = %s", path)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	if perm := info.Mode().Perm(); perm != compiledArtifactFilePerm {
		t.Errorf("perm = %o, want %o", perm, compiledArtifactFilePerm)
	}

	body, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(body), `export * from "./ext/do.ts";`) {
		t.Errorf("extension export missing:\n%s", body)
	}
}

func TestEmitWorkerEntry_MkdirFailure(t *testing.T) {
	blocked := writeScannerTestFile(t, t.TempDir(), "file", "")

	_, err := EmitWorkerEntry(blocked)
	if err == nil || !strings.Contains(err.Error(), "mkdir _nextdeploy") {
		t.Errorf("want mkdir error, got %v", err)
	}
}

// The queue error line is split across two Go source lines purely for lll;
// the emitted JS must still be the original single line.
func TestEntryTemplate_QueueErrorLineIntact(t *testing.T) {
	want := `      throw new Error("Queue handler /api/queue/" + (batch.queue || "") + " failed (" + res.status + "): ` +
		`" + body.slice(0, 200));` + "\n"
	if !strings.Contains(entryTemplate, want) {
		t.Error("queue error line changed in entryTemplate")
	}
}
