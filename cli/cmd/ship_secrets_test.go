package cmd

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v3/cli/internal/fleet"
	"github.com/aynaash/nextdeploy/v3/shared/config"
)

const (
	// shipSecretsTestValue is a secret value no command line may ever hold.
	shipSecretsTestValue = "postgres://u:VerySecretPassw0rd@db:5432/app" //nolint:gosec // G101: test fixture.
	// shipSecretsTestToken has the shape of a Doppler service token.
	shipSecretsTestToken = "dp.st.prd.ShipSecretsTestToken0123456789" //nolint:gosec // G101: test fixture.
	// shipSecretsTestPersonal has the shape of a Doppler personal token.
	shipSecretsTestPersonal = "dp.pt.ShipSecretsTestPersonal0123456789" //nolint:gosec // G101: test fixture.
	// shipSecretsTestEnvToken is a service token set as DOPPLER_TOKEN.
	shipSecretsTestEnvToken = "dp.st.from-env" //nolint:gosec // G101: test fixture.
)

var errShipSecretsTestDaemon = errors.New("exit status 1")

// shipSecretsTestNoDoppler clears the variables `doppler run` sets, so the
// developer's own shell never turns Doppler on in a test.
func shipSecretsTestNoDoppler(t *testing.T) {
	t.Helper()

	for _, name := range []string{"DOPPLER_PROJECT", "DOPPLER_CONFIG", "DOPPLER_ENVIRONMENT", shipDopplerTokenEnv} {
		t.Setenv(name, "")
	}

	t.Setenv(fleet.ActionsKeyEnv, "")
}

// shipSecretsTestProject is a VPS project dir holding a .env with content.
func shipSecretsTestProject(t *testing.T, dotenv string) {
	t.Helper()

	rootTestProject(t, "")
	shipSecretsTestNoDoppler(t)

	if dotenv == "" {
		return
	}

	err := os.WriteFile(".env", []byte(dotenv), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

// shipSecretsTestRuntime is a VPS config with secrets.doppler.runtime on.
func shipSecretsTestRuntime(token string) *config.NextDeployConfig {
	cfg := shipTestVPSConfig("")
	cfg.Secrets.Doppler = new(config.DopplerConfig)
	cfg.Secrets.Doppler.Runtime = true
	cfg.Secrets.Doppler.Token = token

	return cfg
}

func TestShipSkipSecretsFlag(t *testing.T) {
	t.Parallel()

	if newShipCmd().Flags().Lookup(skipSecretsFlag) == nil {
		t.Fatalf("ship has no --%s flag", skipSecretsFlag)
	}
}

func TestLoadShipSecrets(t *testing.T) {
	shipSecretsTestProject(t, "DATABASE_URL="+shipSecretsTestValue+"\nNEXT_PUBLIC_SITE=x\nNEXT_PUBLIC_KEEP=y\n"+
		"DOPPLER_CONFIG_LEFTOVER=z\nNEXTDEPLOY_DOPPLER_TOKEN=dp.pt.nope\n")

	cfg := shipTestVPSConfig("")
	cfg.Secrets.Doppler = new(config.DopplerConfig)
	cfg.Secrets.Doppler.Include = []string{"NEXT_PUBLIC_KEEP"}
	run, logBuf, _ := shipTestRunWith(shipTestNoFlags())

	err := run.loadShipSecrets(t.Context(), cfg)
	if err != nil || run.secrets == nil {
		t.Fatalf("err %v, secrets %v\n%s", err, run.secrets, logBuf.String())
	}

	got := slices.Sorted(func(yield func(string) bool) {
		for key := range run.secrets.values {
			if !yield(key) {
				return
			}
		}
	})
	if !slices.Equal(got, []string{"DATABASE_URL", "NEXT_PUBLIC_KEEP"}) || run.secrets.runtime {
		t.Fatalf("values %v (runtime %v), want DATABASE_URL and the included NEXT_PUBLIC_KEEP", got,
			run.secrets.runtime)
	}

	if !strings.Contains(logBuf.String(), "DOPPLER_CONFIG_LEFTOVER, NEXTDEPLOY_DOPPLER_TOKEN, NEXT_PUBLIC_SITE") {
		t.Errorf("the dropped names are not logged:\n%s", logBuf.String())
	}

	if strings.Contains(logBuf.String(), shipSecretsTestValue) {
		t.Errorf("a secret value was logged:\n%s", logBuf.String())
	}
}

// --skip-secrets, a serverless target and a project with no source at all
// leave the step out; only --skip-secrets says so.
func TestLoadShipSecretsSkips(t *testing.T) {
	shipSecretsTestProject(t, "A=1\n")

	opts := shipTestNoFlags()
	opts.skipSecrets = true
	run, logBuf, _ := shipTestRunWith(opts)

	err := run.loadShipSecrets(t.Context(), shipTestVPSConfig(""))
	if err != nil || run.secrets != nil || !strings.Contains(logBuf.String(), "not synced (--skip-secrets)") {
		t.Fatalf("--skip-secrets: err %v, secrets %v\n%s", err, run.secrets, logBuf.String())
	}

	serverlessCfg := shipTestVPSConfig("")
	serverlessCfg.TargetType = targetServerless
	run, _, _ = shipTestRunWith(shipTestNoFlags())

	err = run.loadShipSecrets(t.Context(), serverlessCfg)
	if err != nil || run.secrets != nil {
		t.Fatalf("serverless: err %v, secrets %v", err, run.secrets)
	}

	err = os.Remove(".env")
	if err != nil {
		t.Fatal(err)
	}

	run, logBuf, _ = shipTestRunWith(shipTestNoFlags())

	err = run.loadShipSecrets(t.Context(), shipTestVPSConfig(""))
	if err != nil || run.secrets != nil || logBuf.Len() != 0 {
		t.Fatalf("no source: err %v, secrets %v, log %q; want a silent skip", err, run.secrets, logBuf.String())
	}
}

func TestLoadShipSecretsRefuses(t *testing.T) {
	tests := []struct {
		name      string
		dotenv    string
		cfg       func() *config.NextDeployConfig
		env       string
		wantStage string
		wantError string
	}{
		{
			name: "declared file missing", dotenv: "",
			cfg: func() *config.NextDeployConfig {
				cfg := shipTestVPSConfig("")
				cfg.Secrets.Files = []config.SecretFile{{Path: "missing.env", Secret: ""}}

				return cfg
			},
			env: "", wantStage: shipStageSecrets, wantError: "Secrets are declared but failed to load",
		},
		{
			name: "unusable Server Actions key", dotenv: fleet.ActionsKeyEnv + "=short\n",
			cfg: func() *config.NextDeployConfig { return shipTestVPSConfig("") },
			env: "", wantStage: shipStageSecrets, wantError: "nothing was built or deployed",
		},
		{
			name: "personal Doppler token refused", dotenv: "",
			cfg: func() *config.NextDeployConfig { return shipSecretsTestRuntime("") },
			env: shipSecretsTestPersonal, wantStage: "config", wantError: "a dp.pt. token",
		},
		{
			name: "runtime without a token", dotenv: "",
			cfg: func() *config.NextDeployConfig { return shipSecretsTestRuntime("") },
			env: "", wantStage: "config", wantError: "there is no Doppler service token",
		},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			shipSecretsTestProject(t, tcase.dotenv)
			t.Setenv(shipDopplerTokenEnv, tcase.env)
			// A DOPPLER_TOKEN turns Doppler on: keep the real doppler CLI out.
			t.Setenv("PATH", t.TempDir())

			run, _, _ := shipTestRunWith(shipTestNoFlags())

			err := run.loadShipSecrets(t.Context(), tcase.cfg())
			if rootTestExitCode(err) != 1 || run.rep.Stage != tcase.wantStage ||
				!strings.Contains(run.rep.Error, tcase.wantError) {
				t.Fatalf("err %v, stage %q, error %q", err, run.rep.Stage, run.rep.Error)
			}

			if strings.Contains(run.rep.Error, shipSecretsTestPersonal) {
				t.Errorf("the refused token is in the error: %s", run.rep.Error)
			}
		})
	}
}

// With secrets.doppler.runtime, the service token joins the values under its
// store name; DOPPLER_TOKEN beats secrets.doppler.token.
func TestLoadShipSecretsRuntimeToken(t *testing.T) {
	shipSecretsTestProject(t, "")

	run, _, _ := shipTestRunWith(shipTestNoFlags())

	err := run.loadShipSecrets(t.Context(), shipSecretsTestRuntime(shipSecretsTestToken))
	if err != nil || run.secrets == nil || !run.secrets.runtime ||
		run.secrets.values[config.DopplerRuntimeTokenSecret] != shipSecretsTestToken {
		t.Fatalf("err %v, secrets %+v", err, run.secrets)
	}

	token, err := dopplerRuntimeToken(shipSecretsTestRuntime(shipSecretsTestPersonal),
		func(string) string { return shipSecretsTestEnvToken })
	if err != nil || token != shipSecretsTestEnvToken {
		t.Fatalf("token %q, err %v; want DOPPLER_TOKEN to win", token, err)
	}
}

func TestShipSecretsForBuild(t *testing.T) {
	t.Parallel()

	secrets := &shipSecrets{values: map[string]string{"A": "1", fleet.ActionsKeyEnv: "local"}, runtime: false}

	var warned []string

	warn := func(format string, _ ...any) { warned = append(warned, format) }

	if got := secrets.forBuild("", warn); len(got) != 2 {
		t.Errorf("no build key: %v", got)
	}

	if got := secrets.forBuild("local", warn); len(got) != 2 {
		t.Errorf("same key: %v", got)
	}

	got := secrets.forBuild("pinned", warn)
	if _, found := got[fleet.ActionsKeyEnv]; found || len(warned) != 1 || len(secrets.values) != 2 {
		t.Errorf("a differing key must be left out (got %v, warnings %d) without touching the set", got,
			len(warned))
	}
}

// requireNoValueOnCommandLine fails when any remote command holds value.
func requireNoValueOnCommandLine(t *testing.T, commands []string, value string) {
	t.Helper()

	for _, command := range commands {
		if strings.Contains(command, value) {
			t.Fatalf("a secret value is on a remote command line (visible in ps on the server): %s", command)
		}
	}
}

// The single-server ship writes the secrets before it asks the daemon to
// start the release, every value on stdin and none on a command line.
func TestShipDeployVPSToSyncsSecretsFirst(t *testing.T) {
	rootTestProject(t, "")
	shipSecretsTestNoDoppler(t)

	tarball := makeTarball(t, map[string]string{"metadata.json": `{"app_name":"shop"}`})
	srv := shipTestFakeServer()
	run, logBuf, _ := shipTestRunWith(shipTestNoFlags())
	run.secrets = &shipSecrets{
		values:  map[string]string{"DATABASE_URL": shipSecretsTestValue, config.DopplerRuntimeTokenSecret: shipSecretsTestToken},
		runtime: false,
	}

	err := run.deployVPSTo(t.Context(), shipTestVPSConfig(""), shipTestResult(tarball), srv)
	if err != nil {
		t.Fatalf("deployVPSTo: %v\n%s", err, logBuf.String())
	}

	setAt, shipAt := -1, -1

	for i, command := range srv.commands {
		switch {
		case strings.Contains(command, "--key='DATABASE_URL' --stdin --defer-restart"):
			setAt = i
		case strings.Contains(command, "nextdeployd ship --tarball="):
			shipAt = i
		default:
			// Other daemon calls: the order of these two is what matters.
		}
	}

	if setAt < 0 || shipAt < 0 || setAt > shipAt {
		t.Fatalf("want the deferred set before the daemon ship, got:\n%s", strings.Join(srv.commands, "\n"))
	}

	requireNoValueOnCommandLine(t, srv.commands, shipSecretsTestValue)
	requireNoValueOnCommandLine(t, srv.commands, shipSecretsTestToken)

	if !slices.Contains(srv.stdins, shipSecretsTestValue) {
		t.Errorf("the value did not go over stdin: %q", srv.stdins)
	}

	if len(run.rep.Secrets) != 1 || run.rep.Secrets[0].Server != "production" ||
		len(run.rep.Secrets[0].Pushed) != 2 {
		t.Errorf("report secrets = %+v", run.rep.Secrets)
	}

	if strings.Contains(logBuf.String(), shipSecretsTestValue) || strings.Contains(logBuf.String(), shipSecretsTestToken) {
		t.Errorf("a secret value was logged:\n%s", logBuf.String())
	}
}

func TestPushSecrets(t *testing.T) {
	shipSecretsTestNoDoppler(t)

	newStore := func(session *fakeSSHSession) secretsVPSStore {
		return secretsVPSStore{srv: session, host: "web-01", appName: "shop"}
	}

	t.Run("nothing to write", func(t *testing.T) {
		session := newFakeSSHSession()
		run, _, _ := shipTestRunWith(shipTestNoFlags())

		err := run.pushSecrets(t.Context(), newStore(session))
		if err != nil || len(session.commands) != 0 {
			t.Fatalf("err %v, commands %q", err, session.commands)
		}
	})

	t.Run("unchanged keys are counted and a stale runtime token is removed", func(t *testing.T) {
		session := newFakeSSHSession()
		session.replies["--action=list"] = "A\n" + config.DopplerRuntimeTokenSecret + "\n"
		session.replies["--key='A' --stdin"] = "secret A unchanged\n"
		run, logBuf, _ := shipTestRunWith(shipTestNoFlags())
		run.secrets = &shipSecrets{values: map[string]string{"A": "1", "B": "2"}, runtime: false}

		err := run.pushSecrets(t.Context(), newStore(session))
		if err != nil {
			t.Fatal(err)
		}

		if !strings.Contains(logBuf.String(), "Secrets → web-01: pushed 1 (B), 1 unchanged") ||
			!strings.Contains(logBuf.String(), "removed the stored Doppler runtime token") {
			t.Errorf("log:\n%s", logBuf.String())
		}

		wantUnset := "--action=unset --appName='shop' --key='" + config.DopplerRuntimeTokenSecret + "' --defer-restart"

		if !slices.ContainsFunc(session.commands, func(c string) bool { return strings.Contains(c, wantUnset) }) {
			t.Errorf("no deferred unset of the runtime token:\n%s", strings.Join(session.commands, "\n"))
		}
	})

	t.Run("all unchanged", func(t *testing.T) {
		session := newFakeSSHSession()
		session.output = "secret A unchanged\n"
		run, logBuf, _ := shipTestRunWith(shipTestNoFlags())
		run.secrets = &shipSecrets{values: map[string]string{"A": "1"}, runtime: false}

		err := run.pushSecrets(t.Context(), newStore(session))
		if err != nil || !strings.Contains(logBuf.String(), "pushed 0 (none), 1 unchanged") {
			t.Fatalf("err %v\n%s", err, logBuf.String())
		}
	})

	t.Run("runtime on a current daemon", func(t *testing.T) {
		session := newFakeSSHSession()
		session.replies["nextdeployd help"] = "  secrets ... [--defer-restart: store only]\n"
		run, _, _ := shipTestRunWith(shipTestNoFlags())
		run.secrets = &shipSecrets{
			values: map[string]string{config.DopplerRuntimeTokenSecret: shipSecretsTestToken}, runtime: true,
		}

		err := run.pushSecrets(t.Context(), newStore(session))
		if err != nil || len(run.rep.Secrets) != 1 || !run.rep.Secrets[0].DopplerRuntime {
			t.Fatalf("err %v, report %+v", err, run.rep.Secrets)
		}

		requireNoValueOnCommandLine(t, session.commands, shipSecretsTestToken)

		if !slices.Equal(session.stdins, []string{shipSecretsTestToken}) {
			t.Errorf("stdins = %q, want only the token", session.stdins)
		}
	})

	failures := []struct {
		name      string
		runtime   bool
		prepare   func(session *fakeSSHSession)
		wantError string
	}{
		{
			name: "runtime on an old daemon", runtime: true,
			prepare:   func(session *fakeSSHSession) { session.replies["nextdeployd help"] = fleetTestHelp },
			wantError: "nextdeployd on this server is too old",
		},
		{
			name: "runtime, help fails", runtime: true,
			prepare:   func(session *fakeSSHSession) { session.failOn["nextdeployd help"] = errShipSecretsTestDaemon },
			wantError: "secrets.doppler.runtime on web-01",
		},
		{
			name: "list fails", runtime: false,
			prepare:   func(session *fakeSSHSession) { session.failOn["--action=list"] = errShipSecretsTestDaemon },
			wantError: "Could not check for a stored Doppler runtime token",
		},
		{
			name: "a set fails", runtime: false,
			prepare:   func(session *fakeSSHSession) { session.failOn["--action=set"] = errShipSecretsTestDaemon },
			wantError: "1 secret(s) failed to sync",
		},
	}

	for _, tcase := range failures {
		t.Run(tcase.name, func(t *testing.T) {
			session := newFakeSSHSession()
			tcase.prepare(session)

			run, _, _ := shipTestRunWith(shipTestNoFlags())
			run.secrets = &shipSecrets{values: map[string]string{"A": "1"}, runtime: tcase.runtime}

			err := run.pushSecrets(t.Context(), newStore(session))
			if rootTestExitCode(err) != 1 || run.rep.Stage != shipStageSecrets ||
				!strings.Contains(run.rep.Error, tcase.wantError) {
				t.Fatalf("err %v, stage %q, error %q", err, run.rep.Stage, run.rep.Error)
			}
		})
	}
}

// ship --all writes the secrets to every server before any is staged.
func TestShipFleetSyncsSecretsToEveryServer(t *testing.T) {
	chdirWithNextDeployYAML(t, fleetTestYAML)
	shipSecretsTestNoDoppler(t)

	err := os.WriteFile("app.tar.gz", []byte("not really a tarball"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}

	sessions := map[string]*fakeSSHSession{
		"web-01": fleetTestSession("web-01", fleetTestReleaseOld),
		"web-02": fleetTestSession("web-02", fleetTestReleaseOld),
		"web-03": fleetTestSession("web-03", fleetTestReleaseOld),
	}

	opts := shipTestJSONOptions()
	opts.all = true

	run, logBuf, _ := shipTestRunWith(opts)
	run.openSSH = fleetTestDeps(t, sessions).openSSH
	run.secrets = &shipSecrets{values: map[string]string{"DATABASE_URL": shipSecretsTestValue}, runtime: false}

	_, err = run.deployBuilt(t.Context(), cfg, shipTestResult("app.tar.gz"))
	if err != nil {
		t.Fatalf("deploy: %v\n%s", err, logBuf.String())
	}

	for name, session := range sessions {
		setAt := slices.IndexFunc(session.commands, func(c string) bool {
			return strings.Contains(c, "--key='DATABASE_URL' --stdin --defer-restart")
		})
		stageAt := slices.IndexFunc(session.commands, func(c string) bool { return strings.Contains(c, " stage ") })

		if setAt < 0 || stageAt < 0 || setAt > stageAt {
			t.Errorf("%s: want the deferred set before stage:\n%s", name, strings.Join(session.commands, "\n"))
		}

		if !slices.Contains(session.stdins, shipSecretsTestValue) {
			t.Errorf("%s: value not sent on stdin: %q", name, session.stdins)
		}

		requireNoValueOnCommandLine(t, session.commands, shipSecretsTestValue)
	}

	if len(run.rep.Secrets) != len(sessions) {
		t.Errorf("report secrets = %+v, want one entry per server", run.rep.Secrets)
	}
}

func TestPushFleetSecretsUnreachable(t *testing.T) {
	chdirWithNextDeployYAML(t, fleetTestYAML)

	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}

	run, _, _ := shipTestRunWith(shipTestNoFlags())
	run.openSSH = fleetTestDeps(t, map[string]*fakeSSHSession{}).openSSH

	nodes, err := run.shipFleetNodes(cfg)
	if err != nil {
		t.Fatal(err)
	}

	err = run.pushFleetSecrets(t.Context(), nodes)
	if err != nil {
		t.Fatalf("no secrets to write must not dial: %v", err)
	}

	run.secrets = &shipSecrets{values: map[string]string{"A": "1"}, runtime: false}

	err = run.pushFleetSecrets(t.Context(), nodes)
	if rootTestExitCode(err) != 1 || run.rep.Stage != shipStageSecrets || !strings.Contains(run.rep.Error, "web-01") {
		t.Fatalf("err %v, stage %q, error %q", err, run.rep.Stage, run.rep.Error)
	}
}

// A declared secret source that can't be read stops the ship before the build.
func TestShipBeforeBuildStopsOnSecrets(t *testing.T) {
	shipSecretsTestProject(t, "")

	cfg := shipTestVPSConfig("")
	cfg.Secrets.Files = []config.SecretFile{{Path: "missing.env", Secret: ""}}
	run, _, _ := shipTestRunWith(shipTestNoFlags())

	err := run.beforeBuild(t.Context(), cfg)
	if rootTestExitCode(err) != 1 || run.rep.Stage != shipStageSecrets {
		t.Fatalf("err %v, stage %q", err, run.rep.Stage)
	}
}

// A server that refuses the secrets gets no upload.
func TestShipDeployVPSToStopsOnSecrets(t *testing.T) {
	rootTestProject(t, "")

	tarball := makeTarball(t, map[string]string{"metadata.json": `{"app_name":"shop"}`})
	srv := shipTestFailingServer(nil, nil, nil, errShipTestExec)
	run, _, _ := shipTestRunWith(shipTestNoFlags())
	run.secrets = &shipSecrets{values: map[string]string{"A": "1"}, runtime: false}

	err := run.deployVPSTo(t.Context(), shipTestVPSConfig(""), shipTestResult(tarball), srv)
	if rootTestExitCode(err) != 1 || run.rep.Stage != shipStageSecrets || len(srv.uploads) != 0 {
		t.Fatalf("err %v, stage %q, uploads %q", err, run.rep.Stage, srv.uploads)
	}
}

// ship --all stops before staging anything when one server refuses the secrets.
func TestShipFleetStopsOnSecrets(t *testing.T) {
	chdirWithNextDeployYAML(t, fleetTestYAML)
	shipSecretsTestNoDoppler(t)

	err := os.WriteFile("app.tar.gz", []byte("not really a tarball"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}

	sessions := map[string]*fakeSSHSession{
		"web-01": fleetTestSession("web-01", fleetTestReleaseOld),
		"web-02": fleetTestSession("web-02", fleetTestReleaseOld),
		"web-03": fleetTestSession("web-03", fleetTestReleaseOld),
	}
	sessions["web-02"].failOn["--action=set"] = errShipSecretsTestDaemon

	opts := shipTestJSONOptions()
	opts.all = true

	run, _, _ := shipTestRunWith(opts)
	run.openSSH = fleetTestDeps(t, sessions).openSSH
	run.secrets = &shipSecrets{values: map[string]string{"A": "1"}, runtime: false}

	_, err = run.deployBuilt(t.Context(), cfg, shipTestResult("app.tar.gz"))
	if rootTestExitCode(err) != 1 || run.rep.Stage != shipStageSecrets {
		t.Fatalf("err %v, stage %q", err, run.rep.Stage)
	}

	for name, session := range sessions {
		if len(session.uploads) != 0 {
			t.Errorf("%s was uploaded to after a secrets failure", name)
		}
	}
}
