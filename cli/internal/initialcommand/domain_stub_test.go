package initialcommand

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

func TestInsertDomainStub_AddsAfterName(t *testing.T) {
	input := `# header comment
app:
  name: NextDeploy

serverless:
  provider: cloudflare
`

	out, added := insertDomainStub(input)
	if !added {
		t.Fatal("expected stub to be added")
	}
	// The active domain field lands right after the name line.
	if !strings.Contains(out, "  name: NextDeploy\n  domain:") {
		t.Errorf("domain field not placed after name line:\n%s", out)
	}
	// Existing content preserved.
	for _, frag := range []string{"# header comment", "serverless:", "provider: cloudflare"} {
		if !strings.Contains(out, frag) {
			t.Errorf("lost existing content %q", frag)
		}
	}
	// Still valid YAML, and the empty default leaves domain unset.
	var cfg config.NextDeployConfig

	err := yaml.Unmarshal([]byte(out), &cfg)
	if err != nil {
		t.Fatalf("result is not valid YAML: %v\n%s", err, out)
	}

	if cfg.App.Domain.Name != "" {
		t.Errorf("default stub should leave domain empty, got %q", cfg.App.Domain.Name)
	}
}

func TestInsertDomainStub_ExactOutput(t *testing.T) {
	input := "app:\n  name: web\n  port: 3000\nother:\n  name: x\n"
	want := "app:\n  name: web\n" + domainStub + "  port: 3000\nother:\n  name: x\n"

	out, added := insertDomainStub(input)
	if !added || out != want {
		t.Errorf("added=%v\ngot:\n%q\nwant:\n%q", added, out, want)
	}
}

func TestInsertDomainStub_NoopWhenDomainPresent(t *testing.T) {
	for _, input := range []string{
		"app:\n  name: web\n  domain: example.com\n",
		"app:\n  name: web\n  domain:\n    name: example.com\n",
		"app:\n  domain: example.com\n  name: web\n",
	} {
		out, added := insertDomainStub(input)
		if added || out != input {
			t.Errorf("should be a no-op when domain already set:\n%s", input)
		}
	}
}

func TestInsertDomainStub_NoopWithoutAnchor(t *testing.T) {
	for _, input := range []string{
		"serverless:\n  provider: cloudflare\n",
		"app:\n  port: 3000\nother:\n  name: x\n",
	} {
		out, added := insertDomainStub(input)
		if added || out != input {
			t.Errorf("should be a no-op when there is no app/name anchor:\n%s", input)
		}
	}
}

func TestFindAppNameLine(t *testing.T) {
	tests := []struct {
		name       string
		lines      []string
		wantIdx    int
		wantDomain bool
	}{
		{name: "name", lines: []string{"app:", "  name: a"}, wantIdx: 1, wantDomain: false},
		{name: "comment does not end block", lines: []string{"app:", "# c", "  name: a"}, wantIdx: 2, wantDomain: false},
		{
			name: "domain in other block ignored", lines: []string{"app:", "  name: a", "x:", "  domain: b"},
			wantIdx: 1, wantDomain: false,
		},
		{name: "domain", lines: []string{"app:", "  name: a", "  domain: b"}, wantIdx: 1, wantDomain: true},
		{name: "no app", lines: []string{"  name: a"}, wantIdx: -1, wantDomain: false},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			idx, hasDomain := findAppNameLine(tcase.lines)
			if idx != tcase.wantIdx || hasDomain != tcase.wantDomain {
				t.Errorf("got (%d, %v), want (%d, %v)", idx, hasDomain, tcase.wantIdx, tcase.wantDomain)
			}
		})
	}
}

func TestYAMLKeyHelpers(t *testing.T) {
	for line, want := range map[string]bool{"app:": true, "": false, "  name:": false, "\tx": false, "# c": false} {
		if got := isTopLevelYAMLKey(line); got != want {
			t.Errorf("isTopLevelYAMLKey(%q) = %v, want %v", line, got, want)
		}
	}

	for line, want := range map[string]bool{"  domain: x": true, "domain: x": false, "  name: x": false} {
		if got := isIndentedDomainKey(line); got != want {
			t.Errorf("isIndentedDomainKey(%q) = %v, want %v", line, got, want)
		}
	}
}

func TestAddDomainStubToFile(t *testing.T) {
	dir := t.TempDir()

	_, err := addDomainStubToFile(filepath.Join(dir, "missing.yml"))
	if err == nil {
		t.Fatal("expected an error for a missing file")
	}

	withDomain := filepath.Join(dir, "with-domain.yml")
	writeTestFile(t, withDomain, "app:\n  name: a\n  domain: a.com\n")

	added, err := addDomainStubToFile(withDomain)
	if err != nil || added {
		t.Fatalf("file with a domain: added=%v err=%v, want unchanged", added, err)
	}

	without := filepath.Join(dir, "without.yml")
	writeTestFile(t, without, "app:\n  name: a\n")

	added, err = addDomainStubToFile(without)
	if err != nil || !added {
		t.Fatalf("file without a domain: added=%v err=%v, want added", added, err)
	}

	if got := readTestFile(t, without); got != "app:\n  name: a\n"+domainStub {
		t.Errorf("got %q", got)
	}
}

func TestAddDomainStubToFileWriteError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}

	path := filepath.Join(t.TempDir(), "readonly.yml")
	writeTestFile(t, path, "app:\n  name: a\n")

	err := os.Chmod(path, 0o400)
	if err != nil {
		t.Fatal(err)
	}

	_, err = addDomainStubToFile(path)
	if err == nil || !strings.Contains(err.Error(), "write") {
		t.Fatalf("got %v, want a write error", err)
	}
}
