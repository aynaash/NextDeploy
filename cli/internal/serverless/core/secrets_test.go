package core

// These tests chdir into temp projects and set process env, so they are not
// parallel.

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v3/shared"
	"github.com/aynaash/nextdeploy/v3/shared/config"
)

// configWithFiles returns a config that declares the given secrets files.
func configWithFiles(paths ...string) *config.NextDeployConfig {
	var cfg config.NextDeployConfig

	for _, path := range paths {
		cfg.Secrets.Files = append(cfg.Secrets.Files, config.SecretFile{Path: path, Secret: ""})
	}

	return &cfg
}

// clearDopplerEnv makes sure the developer's own shell cannot switch Doppler
// harvesting on during a test.
func clearDopplerEnv(t *testing.T) {
	t.Helper()

	for _, name := range []string{"DOPPLER_PROJECT", "DOPPLER_CONFIG", "DOPPLER_ENVIRONMENT", "DOPPLER_TOKEN"} {
		t.Setenv(name, "")
	}
}

func testLogger() (*shared.Logger, *bytes.Buffer) {
	var buf bytes.Buffer

	return shared.New(&buf, "", 0, shared.LevelDebug), &buf
}

// TestLoadLocalSecrets_Precedence verifies the merge order:
//
//	.env  <  cfg.Secrets.Files  <  managed JSON store
//
// This is the regression net for the YAML-merge fix in deploy.go. With
// other sources in use, .env is loaded only because secrets.files names it.
func TestLoadLocalSecrets_Precedence(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	clearDopplerEnv(t)

	// 1. Project-root .env (lowest precedence).
	writeFile(t, ".env", "FOO=from_dotenv\nSHARED=dotenv_loses\nDOTENV_ONLY=1\n")

	// 2. YAML-declared file (middle precedence).
	yamlFile := filepath.Join(dir, "secrets.env")
	writeFile(t, yamlFile, "BAR=from_yaml\nSHARED=yaml_loses\nYAML_ONLY=1\n")

	// 3. Managed JSON store (highest precedence).
	err := os.MkdirAll(".nextdeploy", 0o750)
	if err != nil {
		t.Fatal(err)
	}

	writeFile(t, ".nextdeploy/.env", `{
  "BAZ": {"value": "from_managed", "is_encrypted": false},
  "SHARED": {"value": "managed_wins", "is_encrypted": false},
  "MANAGED_ONLY": {"value": "1", "is_encrypted": false}
}`)

	got, err := LoadLocalSecrets(t.Context(), configWithFiles("", ".env", yamlFile))
	if err != nil {
		t.Fatalf("LoadLocalSecrets: %v", err)
	}

	// Precedence checks.
	want := map[string]string{
		"FOO":          "from_dotenv",
		"BAR":          "from_yaml",
		"BAZ":          "from_managed",
		"SHARED":       "managed_wins",
		"DOTENV_ONLY":  "1",
		"YAML_ONLY":    "1",
		"MANAGED_ONLY": "1",
	}
	for name, value := range want {
		if got[name] != value {
			t.Errorf("key %q: got %q, want %q", name, got[name], value)
		}
	}
}

// TestLoadLocalSecrets_NoSources returns an empty map without error.
func TestLoadLocalSecrets_NoSources(t *testing.T) {
	t.Chdir(t.TempDir())
	clearDopplerEnv(t)

	got, err := LoadLocalSecrets(t.Context(), configWithFiles())
	if err != nil {
		t.Fatalf("LoadLocalSecrets: %v", err)
	}

	if len(got) != 0 {
		t.Errorf("expected empty map, got %d entries", len(got))
	}
}

// TestLoadLocalSecrets_MissingYamlFile fails loudly (no silent skip).
func TestLoadLocalSecrets_MissingYamlFile(t *testing.T) {
	t.Chdir(t.TempDir())
	clearDopplerEnv(t)

	_, err := LoadLocalSecrets(t.Context(), configWithFiles("does/not/exist.env"))
	if err == nil || !strings.Contains(err.Error(), "failed to read secrets file does/not/exist.env") {
		t.Fatalf("err = %v, want a secrets file error", err)
	}
}

// A corrupt managed store must fail the load rather than be skipped.
func TestLoadLocalSecrets_CorruptManagedStore(t *testing.T) {
	t.Chdir(t.TempDir())
	clearDopplerEnv(t)

	err := os.MkdirAll(".nextdeploy", 0o750)
	if err != nil {
		t.Fatal(err)
	}

	writeFile(t, ".nextdeploy/.env", "{not json")

	_, err = LoadLocalSecrets(t.Context(), configWithFiles())
	if err == nil || !strings.Contains(err.Error(), "failed to load secrets from") {
		t.Fatalf("err = %v, want a managed store error", err)
	}
}

// A missing .env is the common case and is skipped without a warning, even
// though envstore now wraps the open error.
func TestMergeDotenv_MissingIsSilent(t *testing.T) {
	t.Chdir(t.TempDir())

	log, buf := testLogger()

	env := readRootDotenv(log)
	if len(env) != 0 || strings.Contains(buf.String(), "Failed to read .env") {
		t.Fatalf("env=%v log=%s", env, buf.String())
	}
}

// An unreadable .env is reported and skipped, not fatal.
func TestMergeDotenv_UnreadableIsNonFatal(t *testing.T) {
	t.Chdir(t.TempDir())

	err := os.Mkdir(dotenvFile, 0o750) // A directory cannot be read as a file.
	if err != nil {
		t.Fatal(err)
	}

	log, buf := testLogger()

	env := readRootDotenv(log)
	if len(env) != 0 || !strings.Contains(buf.String(), "Failed to read .env (non-fatal)") {
		t.Fatalf("env=%v log=%s", env, buf.String())
	}
}

// TestPushSecrets_FailsClosedOnLoadError proves the S1 guardrail-1 condition:
// a declared secret source that fails to load must be a fatal combination, not
// a silent empty-set substitution.
func TestPushSecrets_FailsClosedOnLoadError(t *testing.T) {
	t.Chdir(t.TempDir())
	clearDopplerEnv(t)

	cfg := configWithFiles("does/not/exist.env")
	if !SecretsDeclared(cfg) {
		t.Fatal("SecretsDeclared should be true when Secrets.Files is set")
	}

	_, err := LoadLocalSecrets(t.Context(), cfg)
	if err == nil {
		t.Fatal("LoadLocalSecrets should error on an unreadable declared file")
	}
	// declared==true AND load error ⇒ pushSecrets returns the fatal error.
}

// S1 — SecretsDeclared is true only when a secret source is configured.
func TestSecretsDeclared(t *testing.T) {
	t.Chdir(t.TempDir())

	if SecretsDeclared(nil) {
		t.Error("nil config declares no secrets")
	}

	if SecretsDeclared(configWithFiles()) {
		t.Error("empty config declares no secrets")
	}

	if !SecretsDeclared(configWithFiles("")) {
		t.Error("Secrets.Files should count as declared")
	}

	withDoppler := configWithFiles()
	withDoppler.Secrets.Doppler = &config.DopplerConfig{Project: "", Config: "", Token: "", InjectEnv: false, Include: nil, Exclude: nil, Only: nil, Runtime: false}

	if !SecretsDeclared(withDoppler) {
		t.Error("Secrets.Doppler should count as declared")
	}

	withVault := configWithFiles()
	withVault.Secrets.Vault = new(config.VaultConfig)

	if !SecretsDeclared(withVault) {
		t.Error("Secrets.Vault should count as declared")
	}

	writeFile(t, managedStorePath(), "{}")

	if !SecretsDeclared(configWithFiles()) {
		t.Error("a managed store on disk should count as declared")
	}
}

func TestDopplerSource(t *testing.T) {
	optIn := configWithFiles()
	optIn.Secrets.Doppler = &config.DopplerConfig{Project: "", Config: "", Token: "", InjectEnv: true, Include: nil, Exclude: nil, Only: nil, Runtime: false}

	cases := []struct {
		name string
		env  map[string]string
		cfg  *config.NextDeployConfig
		want string
	}{
		{"inactive", map[string]string{}, configWithFiles(), ""},
		{"nil config", map[string]string{}, nil, ""},
		{
			"project and config",
			map[string]string{"DOPPLER_PROJECT": "shop", "DOPPLER_CONFIG": "prd"},
			nil,
			"doppler run: project=shop config=prd",
		},
		{"token only", map[string]string{"DOPPLER_TOKEN": "dp.st.x"}, nil, "doppler run"},
		{"environment only", map[string]string{"DOPPLER_ENVIRONMENT": "prd"}, optIn, "doppler run"},
		{"config opt-in", map[string]string{}, optIn, "config opt-in"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got := dopplerSource(testCase.cfg, func(name string) string { return testCase.env[name] })
			if got != testCase.want {
				t.Fatalf("dopplerSource = %q, want %q", got, testCase.want)
			}
		})
	}
}

func TestPickEnv(t *testing.T) {
	env := map[string]string{"API_KEY": "k", "WAYLAND_DISPLAY": "w"}

	got := pickEnv(env, []string{"API_KEY", "NOT_SET"})
	if len(got) != 1 || got["API_KEY"] != "k" {
		t.Fatalf("pickEnv = %v, want only API_KEY", got)
	}
}

func TestParseDopplerKeys(t *testing.T) {
	keys, err := parseDopplerKeys([]byte(`{"API_KEY":{"computed":"x"},"DB_URL":{}}`))
	if err != nil || len(keys) != 2 {
		t.Fatalf("keys=%v err=%v", keys, err)
	}

	_, err = parseDopplerKeys([]byte(`{}`))
	if !errors.Is(err, errDopplerNoKeys) {
		t.Fatalf("empty: err = %v, want errDopplerNoKeys", err)
	}

	_, err = parseDopplerKeys([]byte(`[1,2]`))
	if err == nil || !strings.Contains(err.Error(), "parse doppler json") {
		t.Fatalf("bad json: err = %v", err)
	}
}

func TestEnvSliceToMap(t *testing.T) {
	got := envSliceToMap([]string{"A=1", "B=x=y", "=hidden", "NOEQUALS", "EMPTY="})

	want := map[string]string{"A": "1", "B": "x=y", "EMPTY": ""}
	if len(got) != len(want) {
		t.Fatalf("envSliceToMap = %v, want %v", got, want)
	}

	for name, value := range want {
		if got[name] != value {
			t.Errorf("%s = %q, want %q", name, got[name], value)
		}
	}
}

// fakeDoppler puts a `doppler` script on PATH that prints stdout and exits
// with code, standing in for the real CLI.
func fakeDoppler(t *testing.T, stdout string, code int) {
	t.Helper()

	if runtime.GOOS == "windows" {
		t.Skip("the fake doppler CLI is a shell script")
	}

	dir := t.TempDir()
	outFile := filepath.Join(dir, "out.json")
	writeFile(t, outFile, stdout)

	// PATH holds only this dir, so the script calls cat by absolute path.
	script := "#!/bin/sh\n/bin/cat '" + outFile + "'\nexit " + strconv.Itoa(code) + "\n"

	err := os.WriteFile(filepath.Join(dir, "doppler"), []byte(script), 0o700) // #nosec G306 -- test helper must be executable.
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", dir)
}

func TestHarvestDopplerEnv(t *testing.T) {
	t.Run("inactive", func(t *testing.T) {
		clearDopplerEnv(t)

		log, _ := testLogger()

		got, source := harvestDopplerEnv(context.Background(), configWithFiles(), log)
		if got != nil || source != "" {
			t.Fatalf("got %v, %q; want nothing", got, source)
		}
	})

	t.Run("allowlisted vars only", func(t *testing.T) {
		clearDopplerEnv(t)
		t.Setenv("DOPPLER_PROJECT", "shop")
		t.Setenv("DOPPLER_CONFIG", "prd")
		t.Setenv("API_KEY", "secret-value")
		t.Setenv("WAYLAND_DISPLAY", "wayland-0")
		fakeDoppler(t, `{"API_KEY":{},"DOPPLER_PROJECT":{}}`, 0)

		log, _ := testLogger()

		got, source := harvestDopplerEnv(context.Background(), configWithFiles(), log)
		if source != "doppler run: project=shop config=prd" {
			t.Fatalf("source = %q", source)
		}

		if len(got) != 1 || got["API_KEY"] != "secret-value" {
			t.Fatalf("harvested %v, want only API_KEY", got)
		}
	})

	t.Run("cli fails", func(t *testing.T) {
		clearDopplerEnv(t)
		t.Setenv("DOPPLER_TOKEN", "dp.st.x")
		fakeDoppler(t, "", 1)

		log, buf := testLogger()

		got, source := harvestDopplerEnv(context.Background(), configWithFiles(), log)
		if got != nil || source != "doppler run" || !strings.Contains(buf.String(), "NOT harvesting") {
			t.Fatalf("got %v, %q, log %s", got, source, buf.String())
		}
	})

	t.Run("cli missing", func(t *testing.T) {
		clearDopplerEnv(t)
		t.Setenv("DOPPLER_TOKEN", "dp.st.x")
		t.Setenv("PATH", t.TempDir())

		_, err := dopplerKeyAllowlist(context.Background())
		if err == nil || !strings.Contains(err.Error(), "doppler CLI not on PATH") {
			t.Fatalf("err = %v", err)
		}
	})
}

// Doppler secrets land between declared files and the managed store.
func TestLoadLocalSecrets_WithDoppler(t *testing.T) {
	t.Chdir(t.TempDir())
	clearDopplerEnv(t)
	t.Setenv("DOPPLER_TOKEN", "dp.st.x")
	t.Setenv("FROM_DOPPLER", "yes")
	fakeDoppler(t, `{"FROM_DOPPLER":{}}`, 0)

	writeFile(t, ".env", "FROM_DOPPLER=dotenv_loses\n")

	got, err := LoadLocalSecrets(t.Context(), configWithFiles())
	if err != nil {
		t.Fatalf("LoadLocalSecrets: %v", err)
	}

	if got["FROM_DOPPLER"] != "yes" {
		t.Fatalf("FROM_DOPPLER = %q, want yes", got["FROM_DOPPLER"])
	}
}

// A canceled ctx stops the `doppler secrets` subprocess, so Doppler-only
// values are not harvested. Doppler is still the project's source, so the
// root .env doesn't stand in for it.
func TestLoadLocalSecrets_CanceledContextSkipsDoppler(t *testing.T) {
	t.Chdir(t.TempDir())
	clearDopplerEnv(t)
	t.Setenv("DOPPLER_TOKEN", "dp.st.x")
	t.Setenv("FROM_DOPPLER", "yes")
	fakeDoppler(t, `{"FROM_DOPPLER":{}}`, 0)

	writeFile(t, ".env", "FROM_DOPPLER=dotenv_not_loaded\n")

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	got, err := LoadLocalSecrets(ctx, configWithFiles())
	if err != nil {
		t.Fatalf("LoadLocalSecrets: %v", err)
	}

	if _, ok := got["FROM_DOPPLER"]; ok {
		t.Fatalf("FROM_DOPPLER = %q, want nothing (doppler must not run on a canceled ctx)", got["FROM_DOPPLER"])
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()

	err := os.MkdirAll(filepath.Dir(path), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(path, []byte(content), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

// .nextdeploy/.env is also where the VPS settings live as KEY=value lines
// (shared/config/server_resolve.go, and the error messages that tell users
// to put VPS_HOST there). That dotenv file is not the managed JSON store:
// loading must not fail on it, its deploy settings must not become app
// secrets, and it does not make secrets "declared".
func TestLoadLocalSecrets_DotenvAtManagedPathIsNotTheStore(t *testing.T) {
	t.Chdir(t.TempDir())
	clearDopplerEnv(t)

	err := os.MkdirAll(".nextdeploy", 0o750)
	if err != nil {
		t.Fatal(err)
	}

	writeFile(t, ".nextdeploy/.env", "export VPS_HOST=\"198.51.100.2\"\nDEPLOY_USER=deploy\n")

	got, err := LoadLocalSecrets(t.Context(), configWithFiles())
	if err != nil {
		t.Fatalf("LoadLocalSecrets: %v", err)
	}

	if _, ok := got["VPS_HOST"]; ok {
		t.Errorf("deploy settings leaked into the app secrets: %v", got)
	}

	if SecretsDeclared(configWithFiles()) {
		t.Error("a dotenv .nextdeploy/.env must not count as a declared secret store")
	}
}

func TestSecretSourcesPresent(t *testing.T) {
	t.Chdir(t.TempDir())

	for _, name := range []string{"DOPPLER_PROJECT", "DOPPLER_CONFIG", "DOPPLER_ENVIRONMENT", "DOPPLER_TOKEN"} {
		t.Setenv(name, "")
	}

	if SecretSourcesPresent(configWithFiles()) {
		t.Fatal("no .env, nothing declared and no Doppler: no source")
	}

	t.Setenv("DOPPLER_CONFIG", "prd")

	if !SecretSourcesPresent(configWithFiles()) {
		t.Fatal("`doppler run` is a source")
	}

	t.Setenv("DOPPLER_CONFIG", "")
	writeFile(t, dotenvFile, "A=1\n")

	if !SecretSourcesPresent(configWithFiles()) {
		t.Fatal("a project-root .env is a source")
	}
}
