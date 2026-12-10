package daemon

import (
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
)

// testDatabaseURL is a fixture value with the shape of a real secret; it is
// not a credential for anything.
const testDatabaseURL = "postgres://u:p@localhost:5432/db" //nolint:gosec // G101: test fixture, not a credential.

// newSecretsTestHandler returns a handler whose secret store is a fresh temp
// dir. renderEnvFile/loadSecrets/saveSecrets all read handler.secretsDir.
func newSecretsTestHandler(t *testing.T) *CommandHandler {
	t.Helper()

	return secretsTestHandlerAt(t.TempDir())
}

// secretsTestHandlerAt returns a handler whose secret store is dir. Its other
// directories sit under dir too and do not exist, so secret syncs find no
// deployed release and never reach systemd.
func secretsTestHandlerAt(dir string) *CommandHandler {
	handler := new(CommandHandler)
	handler.secretsDir = dir
	handler.paths = sandboxPaths(dir)
	// set and unset take the app's deploy lock.
	handler.deployLocks = newAppLocker()

	return handler
}

func readSecretsTestFile(t *testing.T, path string) string {
	t.Helper()

	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}

	return string(data)
}

func TestRenderEnvFileWritesSortedQuotedEnv(t *testing.T) {
	handler := newSecretsTestHandler(t)

	// Seed the store through the real writer so the test also covers the
	// save→load round-trip.
	err := handler.saveSecrets("myapp", map[string]string{
		"ZED":          "last",
		"DATABASE_URL": testDatabaseURL,
		"TRICKY":       "he said \"hi\"\nline2\\end",
	})
	if err != nil {
		t.Fatalf("saveSecrets: %v", err)
	}

	releaseDir := t.TempDir()

	err = handler.renderEnvFile("myapp", releaseDir, map[string]string{
		"DOPPLER_TOKEN": "dp.st.abc",
		"SKIPPED":       "", // empty extras must not be written.
	})
	if err != nil {
		t.Fatalf("renderEnvFile: %v", err)
	}

	envPath := handler.renderedEnvPath("myapp", filepath.Base(releaseDir))
	data := readSecretsTestFile(t, envPath)

	want := `DATABASE_URL="` + testDatabaseURL + `"
DOPPLER_TOKEN="dp.st.abc"
TRICKY="he said \"hi\"\nline2\\end"
ZED="last"
`
	if data != want {
		t.Errorf("env file content mismatch\n got: %q\nwant: %q", data, want)
	}

	if strings.Contains(data, "SKIPPED") {
		t.Error("empty extra value was written; renderEnvFile must skip it")
	}

	info, err := os.Stat(envPath)
	if err != nil {
		t.Fatalf("stat env file: %v", err)
	}

	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("env file mode = %o, want 0600 (secrets must not be world-readable)", perm)
	}
}

func TestRenderEnvFileEmptyStoreWritesNothing(t *testing.T) {
	handler := newSecretsTestHandler(t)
	releaseDir := t.TempDir()

	err := handler.renderEnvFile("myapp", releaseDir, nil)
	if err != nil {
		t.Fatalf("renderEnvFile: %v", err)
	}

	_, statErr := os.Stat(handler.renderedEnvPath("myapp", filepath.Base(releaseDir)))
	if !os.IsNotExist(statErr) {
		t.Error("env file was created for an empty secret store; EnvironmentFile=- expects absence")
	}
}

func TestRenderEnvFileEmptyExtraOnlyWritesNothing(t *testing.T) {
	handler := newSecretsTestHandler(t)
	releaseDir := t.TempDir()

	// Empty store + extras whose values are all empty (the no-Doppler ship
	// path passes DOPPLER_TOKEN:"") → still no file.
	err := handler.renderEnvFile("myapp", releaseDir, map[string]string{"DOPPLER_TOKEN": ""})
	if err != nil {
		t.Fatalf("renderEnvFile: %v", err)
	}

	_, statErr := os.Stat(handler.renderedEnvPath("myapp", filepath.Base(releaseDir)))
	if !os.IsNotExist(statErr) {
		t.Error("env file was created from empty-valued extras only")
	}
}

func TestRenderEnvFileCorruptStoreFails(t *testing.T) {
	dir := t.TempDir()
	handler := secretsTestHandlerAt(dir)

	err := os.WriteFile(filepath.Join(dir, "myapp.json"), []byte("{not json"), 0o600)
	if err != nil {
		t.Fatalf("seed corrupt store: %v", err)
	}

	err = handler.renderEnvFile("myapp", t.TempDir(), nil)
	if err == nil {
		t.Error("renderEnvFile succeeded on a corrupt store; activation must fail rather than start secretless")
	}
}

func TestRenderEnvFileUnwritableDirFails(t *testing.T) {
	handler := newSecretsTestHandler(t)

	// A file where the rendered/ directory belongs blocks the write.
	err := os.WriteFile(filepath.Join(handler.secretsStoreDir(), renderedEnvDirName), nil, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = handler.renderEnvFile("myapp", filepath.Join(t.TempDir(), "absent"), map[string]string{"A": "1"})
	if err == nil || !strings.Contains(err.Error(), "write ") {
		t.Fatalf("err = %v, want write failure", err)
	}
}

func TestSecretsSaveLoadRoundTrip(t *testing.T) {
	handler := newSecretsTestHandler(t)

	input := map[string]string{"A": "1", "B": "two words", "C": ""}

	err := handler.saveSecrets("app-1", input)
	if err != nil {
		t.Fatalf("saveSecrets: %v", err)
	}

	out, err := handler.loadSecrets("app-1")
	if err != nil {
		t.Fatalf("loadSecrets: %v", err)
	}

	if len(out) != len(input) {
		t.Fatalf("round-trip size = %d, want %d", len(out), len(input))
	}

	for key, value := range input {
		if out[key] != value {
			t.Errorf("round-trip %s = %q, want %q", key, out[key], value)
		}
	}

	// Unknown app → empty map, not an error (first deploy has no store yet).
	empty, err := handler.loadSecrets("never-seen")
	if err != nil {
		t.Fatalf("loadSecrets(unknown): %v", err)
	}

	if len(empty) != 0 {
		t.Errorf("loadSecrets(unknown) = %v, want empty map", empty)
	}
}

func TestSecretsStoreIOErrors(t *testing.T) {
	t.Parallel()

	// A file where the store directory should be breaks both directions.
	handler := secretsTestHandlerAt(filepath.Join(t.TempDir(), "file"))

	err := os.WriteFile(handler.secretsDir, []byte("x"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = handler.saveSecrets("app", map[string]string{"A": "1"})
	if err == nil || !strings.Contains(err.Error(), "write secrets for app") {
		t.Errorf("save err = %v, want create failure", err)
	}

	_, err = handler.loadSecrets("app")
	if err == nil || !strings.Contains(err.Error(), "read secrets for app") {
		t.Errorf("load err = %v, want read failure", err)
	}

	// A directory where the app's file should be: MkdirAll passes, the
	// write fails.
	handler = newSecretsTestHandler(t)

	err = os.Mkdir(filepath.Join(handler.secretsDir, "app.json"), 0o700)
	if err != nil {
		t.Fatal(err)
	}

	err = handler.saveSecrets("app", map[string]string{"A": "1"})
	if err == nil || !strings.Contains(err.Error(), "write secrets for app") {
		t.Errorf("save err = %v, want write failure", err)
	}
}

func TestQuoteEnvValueSystemdEscaping(t *testing.T) {
	cases := []struct{ in, want string }{
		{`plain`, `"plain"`},
		{``, `""`},
		{`has "quotes"`, `"has \"quotes\""`},
		{"multi\nline", `"multi\nline"`},
		{`back\slash`, `"back\\slash"`},
		{"cr\rhere", `"cr\rhere"`},
	}
	for _, testCase := range cases {
		if got := quoteEnvValue(testCase.in); got != testCase.want {
			t.Errorf("quoteEnvValue(%q) = %s, want %s", testCase.in, got, testCase.want)
		}
	}
}

func TestFormatEnvFileSortsKeys(t *testing.T) {
	got := formatEnvFile(map[string]string{"B": "2", "A": "1"})
	if want := "A=\"1\"\nB=\"2\"\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestHandleSecretsLifecycle(t *testing.T) {
	handler := newSecretsTestHandler(t)

	steps := []struct {
		name        string
		args        map[string]any
		wantSuccess bool
		wantMessage string
	}{
		{
			name:        "set",
			args:        map[string]any{"action": "set", "appName": "app", "key": "B", "value": "2"},
			wantSuccess: true,
			wantMessage: "secret B set successfully",
		},
		{
			name:        "set another",
			args:        map[string]any{"action": "set", "appName": "app", "key": "A", "value": "1"},
			wantSuccess: true,
			wantMessage: "secret A set successfully",
		},
		{
			name:        "get",
			args:        map[string]any{"action": "get", "appName": "app", "key": "B"},
			wantSuccess: true,
			wantMessage: "2",
		},
		{
			name:        "list is sorted",
			args:        map[string]any{"action": "list", "appName": "app"},
			wantSuccess: true,
			wantMessage: "A\nB",
		},
		{
			name:        "unset",
			args:        map[string]any{"action": "unset", "appName": "app", "key": "B"},
			wantSuccess: true,
			wantMessage: "secret B unset successfully",
		},
		{
			name:        "get after unset",
			args:        map[string]any{"action": "get", "appName": "app", "key": "B"},
			wantSuccess: false,
			wantMessage: "secret B not found",
		},
		{
			name:        "unset missing",
			args:        map[string]any{"action": "unset", "appName": "app", "key": "B"},
			wantSuccess: false,
			wantMessage: "secret B not found",
		},
	}

	for _, step := range steps {
		resp := handler.handleSecrets(step.args)
		if resp.Success != step.wantSuccess || resp.Message != step.wantMessage {
			t.Errorf("%s: got {%v %q}, want {%v %q}", step.name, resp.Success, resp.Message,
				step.wantSuccess, step.wantMessage)
		}
	}
}

func TestHandleSecretsRejectsBadArguments(t *testing.T) {
	handler := newSecretsTestHandler(t)

	tests := []struct {
		name        string
		args        map[string]any
		wantMessage string
	}{
		{name: "no action", args: map[string]any{"appName": "app"}, wantMessage: "missing 'action' argument"},
		{name: "no app", args: map[string]any{"action": "list"}, wantMessage: "missing 'appName' argument"},
		{
			name:        "unknown action",
			args:        map[string]any{"action": "rotate", "appName": "app"},
			wantMessage: "unknown secrets action: rotate",
		},
		{name: "set no key", args: map[string]any{"action": "set", "appName": "app"}, wantMessage: errMissingKey},
		{
			name:        "set no value",
			args:        map[string]any{"action": "set", "appName": "app", "key": "A"},
			wantMessage: "missing 'value' argument",
		},
		{name: "get no key", args: map[string]any{"action": "get", "appName": "app"}, wantMessage: errMissingKey},
		{name: "unset no key", args: map[string]any{"action": "unset", "appName": "app"}, wantMessage: errMissingKey},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			resp := handler.handleSecrets(testCase.args)
			if resp.Success || resp.Message != testCase.wantMessage {
				t.Errorf("got {%v %q}, want failure %q", resp.Success, resp.Message, testCase.wantMessage)
			}
		})
	}

	resp := handler.handleSecrets(map[string]any{"action": "list", "appName": "../etc"})
	if resp.Success || !strings.Contains(resp.Message, "INVALID app.name") {
		t.Errorf("traversal app name: got {%v %q}", resp.Success, resp.Message)
	}
}

func TestHandleSecretsCorruptStore(t *testing.T) {
	dir := t.TempDir()

	err := os.WriteFile(filepath.Join(dir, "app.json"), []byte("{bad"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	handler := secretsTestHandlerAt(dir)

	for _, args := range []map[string]any{
		{"action": "set", "appName": "app", "key": "A", "value": "1"},
		{"action": "get", "appName": "app", "key": "A"},
		{"action": "unset", "appName": "app", "key": "A"},
		{"action": "list", "appName": "app"},
	} {
		resp := handler.handleSecrets(args)
		if resp.Success || !strings.HasPrefix(resp.Message, "failed to load secrets: ") {
			t.Errorf("%v: got {%v %q}, want load failure", args["action"], resp.Success, resp.Message)
		}
	}
}

func TestHandleSecretsSaveFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only directory")
	}

	dir := t.TempDir()

	// A store directory that can be read but not written: the load finds no
	// store, and the atomic save cannot create its temp file.
	err := os.Chmod(dir, secretsDirPerm&^0o200)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		chmodErr := os.Chmod(dir, secretsDirPerm)
		if chmodErr != nil {
			t.Error(chmodErr)
		}
	})

	handler := secretsTestHandlerAt(dir)

	resp := handler.handleSecrets(map[string]any{"action": "set", "appName": "app", "key": "A", "value": "1"})
	if resp.Success || !strings.HasPrefix(resp.Message, "failed to save secrets: ") {
		t.Fatalf("got {%v %q}, want save failure", resp.Success, resp.Message)
	}
}

func TestSetSecretReportsSyncFailure(t *testing.T) {
	handler := newSecretsTestHandler(t)
	apps := handler.paths.apps

	release := filepath.Join(apps, "app", "releases", "r1")

	err := os.MkdirAll(release, 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.Symlink(release, filepath.Join(apps, "app", "current"))
	if err != nil {
		t.Fatal(err)
	}

	handler.processManager = new(ProcessManager)
	handler.processManager.systemdDir = t.TempDir() // no units → no active service.

	resp := handler.handleSecrets(map[string]any{"action": "set", "appName": "app", "key": "A", "value": "1"})
	if !resp.Success || !strings.HasPrefix(resp.Message, "secret set but sync failed: no active service for app") {
		t.Fatalf("got {%v %q}, want success with sync failure", resp.Success, resp.Message)
	}

	// The env file was rendered for the live release before the restart failed.
	if got := readSecretsTestFile(t, handler.renderedEnvPath("app", "r1")); got != "A=\"1\"\n" {
		t.Errorf("env file = %q", got)
	}

	resp = handler.handleSecrets(map[string]any{"action": "unset", "appName": "app", "key": "A"})
	if !resp.Success || !strings.HasPrefix(resp.Message, "secret unset but sync failed: ") {
		t.Fatalf("got {%v %q}, want success with sync failure", resp.Success, resp.Message)
	}
}

func TestSecretsStoreDirDefaultsToServerPath(t *testing.T) {
	t.Parallel()

	// The production path is pinned literally: it is where existing servers
	// keep their secrets.
	if got := new(CommandHandler).secretsStoreDir(); got != "/opt/nextdeploy/secrets" {
		t.Errorf("zero handler store = %q, want /opt/nextdeploy/secrets", got)
	}

	if got := secretsTestHandlerAt("/tmp/x").secretsStoreDir(); got != "/tmp/x" {
		t.Errorf("configured store = %q, want /tmp/x", got)
	}
}

func TestNumericOwner(t *testing.T) {
	t.Parallel()

	uid, gid, err := numericOwner(&user.User{Uid: "998", Gid: "997", Username: "nextdeploy", Name: "", HomeDir: ""})
	if err != nil || uid != 998 || gid != 997 {
		t.Errorf("numeric = (%d, %d, %v), want (998, 997, nil)", uid, gid, err)
	}

	_, _, err = numericOwner(&user.User{Uid: "S-1-5-21", Gid: "1", Username: "win", Name: "", HomeDir: ""})
	if err == nil || !strings.Contains(err.Error(), `non-numeric uid "S-1-5-21"`) {
		t.Errorf("bad uid err = %v", err)
	}

	_, _, err = numericOwner(&user.User{Uid: "1", Gid: "grp", Username: "odd", Name: "", HomeDir: ""})
	if err == nil || !strings.Contains(err.Error(), `non-numeric gid "grp"`) {
		t.Errorf("bad gid err = %v", err)
	}
}

// Regression: `secrets set/unset` re-rendered the env file from the store
// alone and dropped the ship-time DOPPLER_TOKEN, so the next restart ran
// `doppler run` without a token and the app lost every Doppler secret.
func TestSecretsSetUnsetKeepShipTimeDopplerToken(t *testing.T) {
	sbx := newSandbox(t)
	releaseDir := sbx.newRelease(t, "r1", nil)
	linkCurrent(t, releaseDir)

	shipValue := `dp.st.ship"time`

	err := sbx.ch.renderEnvFile(testApp, releaseDir, map[string]string{dopplerTokenEnv: shipValue})
	if err != nil {
		t.Fatalf("renderEnvFile: %v", err)
	}

	envPath := sbx.ch.renderedEnvPath(testApp, filepath.Base(releaseDir))
	wantLine := dopplerTokenEnv + `="dp.st.ship\"time"`

	sbx.ch.handleSecrets(map[string]any{"action": "set", "appName": testApp, "key": "API_KEY", "value": "v1"})

	env := readSecretsTestFile(t, envPath)
	if !strings.Contains(env, wantLine) || !strings.Contains(env, `API_KEY="v1"`) {
		t.Fatalf("after set, env file = %q; want the DOPPLER_TOKEN kept and API_KEY added", env)
	}

	sbx.ch.handleSecrets(map[string]any{"action": "unset", "appName": testApp, "key": "API_KEY"})

	env = readSecretsTestFile(t, envPath)
	if env != wantLine+"\n" {
		t.Fatalf("after unset, env file = %q; want only the DOPPLER_TOKEN", env)
	}
}

func TestRenderedEnvValue(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "r.env")

	if got := renderedEnvValue(path, "DOPPLER_TOKEN"); got != "" {
		t.Fatalf("missing file: got %q", got)
	}

	tricky := "a\\b\"c\nd\re"
	content := formatEnvFile(map[string]string{"A": "1", "DOPPLER_TOKEN": tricky}) + "garbage\nUNQUOTED=x\n"

	err := os.WriteFile(path, []byte(content), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	if got := renderedEnvValue(path, "DOPPLER_TOKEN"); got != tricky {
		t.Fatalf("got %q, want %q", got, tricky)
	}

	if got := renderedEnvValue(path, "UNQUOTED"); got != "x" {
		t.Fatalf("unquoted: got %q", got)
	}

	if got := renderedEnvValue(path, "NOPE"); got != "" {
		t.Fatalf("absent key: got %q", got)
	}
}
