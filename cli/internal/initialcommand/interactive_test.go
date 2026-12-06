package initialcommand

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/cli/internal/scaffold"
)

const (
	choiceVPS        = "VPS (Virtual Private Server - SSH)"
	choiceAWS        = "Serverless (AWS CloudFront & Lambda)"
	choiceCloudflare = "Serverless (Cloudflare Workers + R2)"

	newChoiceCloudflare = "Cloudflare Workers (Edge Serverless + D1 SQLite / Hyperdrive + R2)"
	newChoiceVPS        = "VPS / Self-Hosted (Fullstack Node.js + Go Sidecar + Caddy)"
	newChoiceAWS        = "AWS Serverless (Lambda + CloudFront + S3)"
)

func TestRunExistingProjectInteractive(t *testing.T) {
	tests := []struct {
		name     string
		selects  []string
		confirms []bool
		want     []string
	}{
		{
			name: "vps with sidecar", selects: []string{choiceVPS}, confirms: []bool{true},
			want: []string{"target_type: vps", "enabled: true # Opt in"},
		},
		{
			name: "vps without sidecar", selects: []string{choiceVPS}, confirms: []bool{false},
			want: []string{"target_type: vps", "enabled: false # Opt in"},
		},
		{
			name: "aws", selects: []string{choiceAWS}, confirms: nil,
			want: []string{"target_type: serverless", "provider: aws"},
		},
		{
			name: "cloudflare sniff", selects: []string{choiceCloudflare, labelUseExisting}, confirms: nil,
			want: []string{"provider: cloudflare"},
		},
		{
			name: "cloudflare scaffold", selects: []string{choiceCloudflare, labelScaffoldInfra, labelDBNone}, confirms: nil,
			want: []string{"provider: cloudflare"},
		},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			dir := chdirWithNextApp(t)

			runner, _ := newTestRunner(newFakePrompter(tcase.selects, tcase.confirms))

			err := runner.run(newInitCmd("", "", "", ""))
			if err != nil {
				t.Fatalf("run: %v", err)
			}

			content := readTestFile(t, filepath.Join(dir, configFileName))
			for _, want := range tcase.want {
				if !strings.Contains(content, want) {
					t.Errorf("nextdeploy.yml missing %q:\n%s", want, content)
				}
			}
		})
	}
}

func TestRunExistingProjectPromptErrors(t *testing.T) {
	t.Run("target prompt", func(t *testing.T) {
		chdirWithNextApp(t)

		runner, _ := newTestRunner(failingPrompter())

		err := runner.run(newInitCmd("", "", "", ""))
		if !errors.Is(err, errScriptedPrompt) {
			t.Fatalf("got %v, want errScriptedPrompt", err)
		}
	})

	t.Run("sidecar confirm", func(t *testing.T) {
		chdirWithNextApp(t)

		runner, _ := newTestRunner(newFakePrompter([]string{choiceVPS}, nil))

		err := runner.run(newInitCmd("", "", "", ""))
		if !errors.Is(err, errNoAnswer) {
			t.Fatalf("got %v, want the confirm error", err)
		}
	})

	t.Run("invalid target flag", func(t *testing.T) {
		chdirWithNextApp(t)

		runner, _ := newTestRunner(newFakePrompter(nil, nil))

		err := runner.run(newInitCmd("heroku", "", "", ""))
		if !errors.Is(err, errInvalidTarget) {
			t.Fatalf("got %v, want errInvalidTarget", err)
		}

		if err.Error() != `--target must be one of: vps, aws, cloudflare (got "heroku")` {
			t.Errorf("error text changed: %q", err)
		}
	})
}

func TestSelectExistingProjectTargetFromWrangler(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	writeTestFile(t, filepath.Join(dir, "wrangler.toml"), "")

	prompt := newFakePrompter(nil, nil)
	runner, _ := newTestRunner(prompt)

	got, err := runner.selectExistingProjectTarget("")
	if err != nil {
		t.Fatal(err)
	}

	if got != targetCloudflare || len(prompt.asked) != 0 {
		t.Errorf("got %q after %d prompts, want cloudflare without prompting", got, len(prompt.asked))
	}
}

func TestRunNewProjectInteractive(t *testing.T) {
	tests := []struct {
		name     string
		selects  []string
		confirms []bool
		want     string
	}{
		{name: "cloudflare", selects: []string{newChoiceCloudflare, labelDBBYO}, confirms: nil, want: "provider: cloudflare"},
		{name: "vps", selects: []string{newChoiceVPS}, confirms: []bool{false}, want: "target: vps"},
		{name: "aws", selects: []string{newChoiceAWS}, confirms: nil, want: "provider: aws"},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir)

			runner, logs := newTestRunner(newFakePrompter(tcase.selects, tcase.confirms))

			err := runner.run(newInitCmd("", "", "", ""))
			if err != nil {
				t.Fatalf("run: %v", err)
			}

			if content := readTestFile(t, filepath.Join(dir, configFileName)); !strings.Contains(content, tcase.want) {
				t.Errorf("nextdeploy.yml missing %q:\n%s", tcase.want, content)
			}

			if !strings.Contains(logs.String(), "Next steps:") {
				t.Errorf("expected next steps in the log:\n%s", logs)
			}
		})
	}
}

func TestRunNewProjectErrors(t *testing.T) {
	t.Run("platform prompt", func(t *testing.T) {
		t.Chdir(t.TempDir())

		runner, _ := newTestRunner(failingPrompter())

		err := runner.runNewProjectInit("app", "", "")
		if !errors.Is(err, errScriptedPrompt) {
			t.Fatalf("got %v, want errScriptedPrompt", err)
		}
	})

	t.Run("sidecar confirm", func(t *testing.T) {
		t.Chdir(t.TempDir())

		runner, _ := newTestRunner(newFakePrompter([]string{newChoiceVPS}, nil))

		err := runner.runNewProjectInit("app", "", "")
		if !errors.Is(err, errNoAnswer) {
			t.Fatalf("got %v, want the confirm error", err)
		}
	})

	t.Run("invalid platform flag", func(t *testing.T) {
		t.Chdir(t.TempDir())

		runner, _ := newTestRunner(newFakePrompter(nil, nil))

		err := runner.runNewProjectInit("app", "fly", "")
		if !errors.Is(err, errInvalidTarget) {
			t.Fatalf("got %v, want errInvalidTarget", err)
		}

		if err.Error() != `--target/--platform must be one of: vps, aws, cloudflare (got "fly")` {
			t.Errorf("error text changed: %q", err)
		}
	})
}

func TestNewVPSGoSidecar(t *testing.T) {
	prompt := newFakePrompter(nil, []bool{false})
	runner, _ := newTestRunner(prompt)

	enabled, err := runner.newVPSGoSidecar("vps")
	if err != nil || !enabled || len(prompt.asked) != 0 {
		t.Fatalf("flag-driven: enabled=%v err=%v prompts=%d, want true without prompting", enabled, err, len(prompt.asked))
	}

	enabled, err = runner.newVPSGoSidecar("")
	if err != nil || enabled {
		t.Fatalf("interactive: enabled=%v err=%v, want the scripted false", enabled, err)
	}
}

func TestResolveCloudflareMode(t *testing.T) {
	tests := []struct {
		name     string
		flagMode string
		wrangler bool
		selects  []string
		want     string
		wantErr  error
	}{
		{name: "flag scaffold", flagMode: "Scaffold", wrangler: false, selects: nil, want: modeScaffold, wantErr: nil},
		{name: "flag existing", flagMode: "existing", wrangler: false, selects: nil, want: modeSniff, wantErr: nil},
		{name: "flag invalid", flagMode: "nope", wrangler: false, selects: nil, want: "", wantErr: errInvalidMode},
		{name: "wrangler config", flagMode: "", wrangler: true, selects: nil, want: modeSniff, wantErr: nil},
		{name: "prompt scaffold", flagMode: "", wrangler: false, selects: []string{labelScaffoldInfra}, want: modeScaffold, wantErr: nil},
		{name: "prompt existing", flagMode: "", wrangler: false, selects: []string{labelUseExisting}, want: modeSniff, wantErr: nil},
		{name: "prompt error", flagMode: "", wrangler: false, selects: nil, want: "", wantErr: errNoAnswer},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir)

			if tcase.wrangler {
				writeTestFile(t, filepath.Join(dir, "wrangler.jsonc"), "{}")
			}

			runner, _ := newTestRunner(newFakePrompter(tcase.selects, nil))

			got, err := runner.resolveCloudflareMode(tcase.flagMode)
			if !errors.Is(err, tcase.wantErr) {
				t.Fatalf("error = %v, want %v", err, tcase.wantErr)
			}

			if got != tcase.want {
				t.Errorf("got %q, want %q", got, tcase.want)
			}
		})
	}
}

func TestRunCloudflareInitPropagatesModeError(t *testing.T) {
	t.Chdir(t.TempDir())

	runner, _ := newTestRunner(failingPrompter())

	err := runner.runCloudflareInit("app", "", "", "15.1.0")
	if !errors.Is(err, errScriptedPrompt) {
		t.Fatalf("got %v, want errScriptedPrompt", err)
	}
}

func TestResolveDBVariant(t *testing.T) {
	tests := []struct {
		name    string
		flagDB  string
		prompt  *fakePrompter
		want    scaffold.DBVariant
		wantErr error
	}{
		{name: "flag", flagDB: " D1 ", prompt: newFakePrompter(nil, nil), want: scaffold.DBD1, wantErr: nil},
		{name: "invalid flag", flagDB: "mysql", prompt: newFakePrompter(nil, nil), want: "", wantErr: errInvalidDB},
		{name: "prompt none", flagDB: "", prompt: newFakePrompter([]string{labelDBNone}, nil), want: scaffold.DBNone, wantErr: nil},
		{name: "prompt byo", flagDB: "", prompt: newFakePrompter([]string{labelDBBYO}, nil), want: scaffold.DBBYO, wantErr: nil},
		{name: "prompt d1", flagDB: "", prompt: newFakePrompter([]string{labelDBD1}, nil), want: scaffold.DBD1, wantErr: nil},
		{name: "prompt error", flagDB: "", prompt: failingPrompter(), want: "", wantErr: errScriptedPrompt},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			runner, _ := newTestRunner(tcase.prompt)

			got, err := runner.resolveDBVariant(tcase.flagDB)
			if !errors.Is(err, tcase.wantErr) {
				t.Fatalf("error = %v, want %v", err, tcase.wantErr)
			}

			if got != tcase.want {
				t.Errorf("got %q, want %q", got, tcase.want)
			}
		})
	}
}

func TestRunScaffoldPropagatesDBError(t *testing.T) {
	t.Chdir(t.TempDir())

	runner, _ := newTestRunner(newFakePrompter(nil, nil))

	err := runner.runScaffold(cloudflareScaffold{appName: "app", flagDB: "oracle", nextVersion: "", infraOnly: false})
	if !errors.Is(err, errInvalidDB) {
		t.Fatalf("got %v, want errInvalidDB", err)
	}
}

func TestRunScaffoldLogsSkippedFiles(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	writeTestFile(t, filepath.Join(dir, configFileName), "app:\n  name: keep\n")

	runner, logs := newTestRunner(newFakePrompter(nil, nil))

	err := runner.runScaffold(cloudflareScaffold{appName: "app", flagDB: "none", nextVersion: "", infraOnly: true})
	if err != nil {
		t.Fatalf("runScaffold: %v", err)
	}

	if !strings.Contains(logs.String(), "Kept existing file (not overwritten): nextdeploy.yml") {
		t.Errorf("expected skipped-file warning:\n%s", logs)
	}

	if got := readTestFile(t, filepath.Join(dir, configFileName)); got != "app:\n  name: keep\n" {
		t.Errorf("existing nextdeploy.yml was overwritten:\n%s", got)
	}
}

func TestWriteSniffedConfig(t *testing.T) {
	t.Run("fresh directory", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)

		runner, _ := newTestRunner(newFakePrompter(nil, nil))

		err := runner.writeSniffedConfig("app:\n  name: new\n")
		if err != nil {
			t.Fatal(err)
		}

		if got := readTestFile(t, filepath.Join(dir, configFileName)); got != "app:\n  name: new\n" {
			t.Errorf("got %q", got)
		}
	})

	t.Run("existing config gets a domain stub and a suggestion file", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		writeTestFile(t, filepath.Join(dir, configFileName), "app:\n  name: old\n")

		runner, logs := newTestRunner(newFakePrompter(nil, nil))

		err := runner.writeSniffedConfig("app:\n  name: new\n")
		if err != nil {
			t.Fatal(err)
		}

		if got := readTestFile(t, filepath.Join(dir, configFileName)); !strings.Contains(got, "  name: old\n  domain:") {
			t.Errorf("domain stub not added to existing config:\n%s", got)
		}

		if got := readTestFile(t, filepath.Join(dir, suggestedConfigFileName)); got != "app:\n  name: new\n" {
			t.Errorf("suggestion file = %q", got)
		}

		if !strings.Contains(logs.String(), "Added app.domain") {
			t.Errorf("expected domain log:\n%s", logs)
		}
	})

	t.Run("unreadable existing config only warns", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		mkdirTest(t, filepath.Join(dir, configFileName))

		runner, logs := newTestRunner(newFakePrompter(nil, nil))

		err := runner.writeSniffedConfig("x: 1\n")
		if err != nil {
			t.Fatal(err)
		}

		if !strings.Contains(logs.String(), "Could not add a domain block") {
			t.Errorf("expected a warning:\n%s", logs)
		}
	})

	t.Run("suggestion write failure", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		writeTestFile(t, filepath.Join(dir, configFileName), "app:\n  name: old\n  domain: a.com\n")
		mkdirTest(t, filepath.Join(dir, suggestedConfigFileName))

		runner, _ := newTestRunner(newFakePrompter(nil, nil))

		err := runner.writeSniffedConfig("x: 1\n")
		if err == nil || !strings.Contains(err.Error(), "failed to save suggestion") {
			t.Fatalf("got %v, want a suggestion save error", err)
		}
	})

	t.Run("config write failure", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)

		// A dangling symlink makes Stat fail while the write through it fails too.
		err := os.Symlink(filepath.Join(dir, "missing", "target"), filepath.Join(dir, configFileName))
		if err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}

		runner, _ := newTestRunner(newFakePrompter(nil, nil))

		err = runner.writeSniffedConfig("x: 1\n")
		if err == nil || !strings.Contains(err.Error(), "failed to save configuration") {
			t.Fatalf("got %v, want a save error", err)
		}
	})
}

func TestRunSniffExistingLogsSecrets(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	writeTestFile(t, filepath.Join(dir, packageJSONFile),
		`{"name":"web","dependencies":{"next":"15.1.0","next-auth":"5.0.0"}}`)

	runner, logs := newTestRunner(newFakePrompter(nil, nil))

	err := runner.runSniffExisting("web")
	if err != nil {
		t.Fatalf("runSniffExisting: %v", err)
	}

	for _, want := range []string{"nextdeploy secrets set AUTH_SECRET <value>", "Setup complete"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("log missing %q:\n%s", want, logs)
		}
	}
}
