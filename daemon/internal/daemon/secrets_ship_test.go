package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v3/shared/config"
)

// testRuntimeToken has the shape of a Doppler service token; it is not one.
const (
	testRuntimeToken  = "dp.st.prd.runtime-test" //nolint:gosec // G101: test fixture, not a credential.
	testExplicitToken = "dp.st.explicit"         //nolint:gosec // G101: test fixture, not a credential.
	testOldToken      = "dp.st.old"              //nolint:gosec // G101: test fixture, not a credential.
)

// liveReleaseHandler is a handler whose app "app" has a live release r1 and
// no systemd unit, so a restart fails with "no active service". It returns
// the env file path of r1.
func liveReleaseHandler(t *testing.T) (handler *CommandHandler, envPath string) {
	t.Helper()

	handler = newSecretsTestHandler(t)
	release := filepath.Join(handler.paths.apps, "app", "releases", "r1")

	err := os.MkdirAll(release, 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.Symlink(release, filepath.Join(handler.paths.apps, "app", "current"))
	if err != nil {
		t.Fatal(err)
	}

	handler.processManager = new(ProcessManager)
	handler.processManager.systemdDir = t.TempDir()
	envPath = handler.renderedEnvPath("app", "r1")

	return handler, envPath
}

// A ship writes secrets with deferRestart just before it activates the new
// release: the store changes, the live release keeps its env file and is
// not restarted.
func TestSecretsDeferRestartLeavesLiveReleaseAlone(t *testing.T) {
	handler, envPath := liveReleaseHandler(t)

	resp := handler.handleSecrets(map[string]any{
		"action": "set", "appName": "app", "key": "A", "value": "1", argDeferRestart: "true",
	})
	if !resp.Success || resp.Message != "secret A stored; it applies when the next release starts" {
		t.Fatalf("deferred set: got {%v %q}", resp.Success, resp.Message)
	}

	_, err := os.Stat(envPath)
	if !os.IsNotExist(err) {
		t.Fatalf("the live release's env file was rendered by a deferred set (stat err %v)", err)
	}

	stored, err := handler.loadSecrets("app")
	if err != nil || stored["A"] != "1" {
		t.Fatalf("store = %v, %v; want A=1", stored, err)
	}

	resp = handler.handleSecrets(map[string]any{
		"action": "unset", "appName": "app", "key": "A", argDeferRestart: "true",
	})
	if !resp.Success || !strings.HasPrefix(resp.Message, "secret A removed from the store") {
		t.Fatalf("deferred unset: got {%v %q}", resp.Success, resp.Message)
	}

	// Any other value of the argument is an ordinary set, which restarts.
	resp = handler.handleSecrets(map[string]any{
		"action": "set", "appName": "app", "key": "B", "value": "2", argDeferRestart: "yes",
	})
	if !strings.HasPrefix(resp.Message, "secret set but sync failed") {
		t.Fatalf("set with deferRestart=yes: got {%v %q}, want a restart attempt", resp.Success, resp.Message)
	}
}

// Setting a key to the value it already has writes nothing and restarts
// nothing; ship counts the answer as unchanged.
func TestSetSecretUnchangedValueSkipsRestart(t *testing.T) {
	handler, envPath := liveReleaseHandler(t)

	err := handler.saveSecrets("app", map[string]string{"A": "1"})
	if err != nil {
		t.Fatal(err)
	}

	resp := handler.handleSecrets(map[string]any{"action": "set", "appName": "app", "key": "A", "value": "1"})
	if !resp.Success || resp.Message != "secret A unchanged" {
		t.Fatalf("got {%v %q}, want unchanged", resp.Success, resp.Message)
	}

	_, err = os.Stat(envPath)
	if !os.IsNotExist(err) {
		t.Fatalf("an unchanged set re-rendered the env file (stat err %v)", err)
	}
}

func TestRuntimeDopplerToken(t *testing.T) {
	handler := newSecretsTestHandler(t)

	token, err := handler.runtimeDopplerToken("app", "")
	if err != nil || token != "" {
		t.Fatalf("empty store: (%q, %v), want no token", token, err)
	}

	err = handler.saveSecrets("app", map[string]string{config.DopplerRuntimeTokenSecret: testRuntimeToken})
	if err != nil {
		t.Fatal(err)
	}

	token, err = handler.runtimeDopplerToken("app", "")
	if err != nil || token != testRuntimeToken {
		t.Fatalf("stored: (%q, %v), want the stored token", token, err)
	}

	// The --dopplerToken a ship was given wins over the stored one.
	token, err = handler.runtimeDopplerToken("app", testExplicitToken)
	if err != nil || token != testExplicitToken {
		t.Fatalf("explicit: (%q, %v), want the explicit token", token, err)
	}
}

// The stored runtime token reaches the app as DOPPLER_TOKEN, never under
// its store name, and the unit runs the app under `doppler run`.
func TestStartCandidateUsesStoredRuntimeToken(t *testing.T) {
	sbx := newSandbox(t)

	err := sbx.ch.saveSecrets(testApp, map[string]string{
		config.DopplerRuntimeTokenSecret: testRuntimeToken, "API_KEY": "v1",
	})
	if err != nil {
		t.Fatal(err)
	}

	releaseDir := sbx.newRelease(t, "r1", nil)
	act := sbx.activation(releaseDir)
	act.ctx.OutputMode = "bogus" // stop right after the env file and unit command are resolved.

	err = act.startCandidate()
	if err == nil || !strings.Contains(err.Error(), "generate service file") {
		t.Fatalf("err = %v, want the service file error that ends this test run", err)
	}

	env := readString(t, sbx.ch.renderedEnvPath(testApp, filepath.Base(releaseDir)))
	want := `API_KEY="v1"` + "\n" + dopplerTokenEnv + `="` + testRuntimeToken + `"` + "\n"

	if env != want {
		t.Fatalf("env file = %q, want %q", env, want)
	}

	execStart, err := resolveExecStart(processOutputModeStandalone, "", testRuntimeToken)
	if err != nil || !strings.Contains(execStart, "doppler run -- ") {
		t.Fatalf("ExecStart with a token = %q, %v; want it under doppler run", execStart, err)
	}
}

// A `secrets set` restart keeps the stored runtime token as DOPPLER_TOKEN,
// and the stored token wins over one carried from the current env file.
func TestSyncAppSecretsPrefersStoredRuntimeToken(t *testing.T) {
	sbx := newSandbox(t)
	releaseDir := sbx.newRelease(t, "r1", nil)
	linkCurrent(t, releaseDir)

	err := sbx.ch.renderEnvFile(testApp, releaseDir, map[string]string{dopplerTokenEnv: testOldToken})
	if err != nil {
		t.Fatal(err)
	}

	secrets := map[string]string{config.DopplerRuntimeTokenSecret: testRuntimeToken}

	err = sbx.ch.saveSecrets(testApp, secrets)
	if err != nil {
		t.Fatal(err)
	}

	// No unit exists, so the restart fails after the env file is written.
	err = sbx.ch.syncAppSecrets(testApp, secrets)
	if err == nil || !strings.Contains(err.Error(), "no active service") {
		t.Fatalf("err = %v, want the restart to fail for want of a unit", err)
	}

	env := readString(t, sbx.ch.renderedEnvPath(testApp, filepath.Base(releaseDir)))
	if env != dopplerTokenEnv+`="`+testRuntimeToken+`"`+"\n" {
		t.Fatalf("env file = %q, want only the stored token as DOPPLER_TOKEN", env)
	}
}
