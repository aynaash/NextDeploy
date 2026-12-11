package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/cli/internal/fleet"
	"github.com/aynaash/nextdeploy/v2/cli/internal/server"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// fleetTestYAML is a VPS project with three servers.
const fleetTestYAML = `version: "1"
app:
  name: shop
  port: 3000
servers:
  - name: web-01
    host: 203.0.113.11
    username: deploy
  - name: web-02
    host: 203.0.113.12
    username: deploy
  - name: web-03
    host: 203.0.113.13
    username: deploy
`

const (
	fleetTestReleaseOld = "1765000000-aaaaaaa"
	fleetTestReleaseNew = "1765000100-bbbbbbb"
	fleetTestHelp       = "  activate --appName=<name> --releaseId=<id>\n"
	fleetTestChecksumA  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	fleetTestChecksumB  = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

var errFleetTestOldDaemon = errors.New("exit status 1")

// fleetTestSession is a server on release, with a current daemon.
func fleetTestSession(name, release string) *fakeSSHSession {
	session := newFakeSSHSession()
	session.serverName = name
	session.replies["readlink"] = "/opt/nextdeploy/apps/shop/releases/" + release + "\n"
	session.replies["nextdeployd status"] = "Status: Online\nPID: 42\n"
	session.replies["nextdeployd help"] = fleetTestHelp

	return session
}

// fleetTestDeps hands out sessions by server name; a missing name is an
// unreachable server.
func fleetTestDeps(t *testing.T, sessions map[string]*fakeSSHSession) remoteCommandDeps {
	t.Helper()

	deps := failingRemoteDeps(t)
	deps.openSSH = func(target string) (sshDeploySession, error) {
		session, ok := sessions[target]
		if !ok {
			return nil, errRemoteTestSSH
		}

		return session, nil
	}

	return deps
}

func TestSSHNodeCommands(t *testing.T) {
	t.Parallel()

	session := fleetTestSession("web-01", fleetTestReleaseOld)
	opens := 0
	node := newSSHNode("web-01", "shop", func(string) (sshDeploySession, error) {
		opens++

		return session, nil
	})

	live, err := node.ActiveRelease(t.Context(), "shop")
	if err != nil || live != fleetTestReleaseOld {
		t.Fatalf("ActiveRelease = %q, %v", live, err)
	}

	err = node.Stage(t.Context(), "app.tar.gz", fleetTestReleaseNew)
	if err != nil {
		t.Fatal(err)
	}

	err = node.Activate(t.Context(), "shop", fleetTestReleaseNew)
	if err != nil {
		t.Fatal(err)
	}

	err = node.RollbackTo(t.Context(), "shop", fleetTestReleaseOld)
	if err != nil {
		t.Fatal(err)
	}

	node.close()

	wantUpload := "app.tar.gz -> /opt/nextdeploy/uploads/nextdeploy_shop_1765000100.tar.gz"
	if len(session.uploads) != 1 || session.uploads[0] != wantUpload {
		t.Errorf("uploads = %q, want %q (the daemon's stale-upload sweep matches this shape)", session.uploads, wantUpload)
	}

	joined := strings.Join(session.commands, "\n")
	for _, want := range []string{
		"sudo readlink -- '/opt/nextdeploy/apps/shop/current' || sudo test ! -e '/opt/nextdeploy/apps/shop/current'",
		"nextdeployd stage --tarball='/opt/nextdeploy/uploads/nextdeploy_shop_1765000100.tar.gz' " +
			"--releaseId='1765000100-bbbbbbb' --socket-path=",
		"nextdeployd activate --appName='shop' --releaseId='1765000100-bbbbbbb'",
		"/usr/local/bin/nextdeployd help",
		"nextdeployd rollback --appName='shop' --toRelease='1765000000-aaaaaaa'",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("no command contains %q:\n%s", want, joined)
		}
	}

	if opens != 1 || session.closed != 1 {
		t.Errorf("opened %d, closed %d times; want one connection per node", opens, session.closed)
	}
}

func TestSSHNodeFailures(t *testing.T) {
	t.Parallel()

	dead := newSSHNode("web-02", "shop", func(string) (sshDeploySession, error) { return nil, errRemoteTestSSH })

	_, err := dead.ActiveRelease(t.Context(), "shop")
	if !errors.Is(err, fleet.ErrUnreachable) {
		t.Errorf("dead server err = %v, want ErrUnreachable", err)
	}

	oldSession := fleetTestSession("web-01", fleetTestReleaseOld)
	oldSession.replies["nextdeployd stage"] = "Unknown command: stage\n"
	oldSession.replies["nextdeployd help"] = "  ship --tarball=<path>\n"
	oldSession.failOn["nextdeployd stage"] = errFleetTestOldDaemon

	old := newSSHNode("web-01", "shop", func(string) (sshDeploySession, error) { return oldSession, nil })

	err = old.Stage(t.Context(), "app.tar.gz", fleetTestReleaseNew)
	if !errors.Is(err, errDaemonTooOld) || !strings.Contains(err.Error(), "upgrade-daemon --server web-01") {
		t.Errorf("old daemon stage err = %v", err)
	}

	err = old.RollbackTo(t.Context(), "shop", fleetTestReleaseOld)
	if !errors.Is(err, errDaemonTooOld) {
		t.Errorf("old daemon rollback err = %v: it would ignore --toRelease", err)
	}

	if strings.Contains(strings.Join(oldSession.commands, "\n"), "--toRelease") {
		t.Error("--toRelease was sent to a daemon that would ignore it")
	}

	if got := parseActiveRelease(""); got != "" {
		t.Errorf("no current link = %q, want first deploy", got)
	}
}

func TestRollbackAllRefusesMixedFleet(t *testing.T) {
	chdirWithNextDeployYAML(t, fleetTestYAML)

	sessions := map[string]*fakeSSHSession{
		"web-01": fleetTestSession("web-01", fleetTestReleaseNew),
		"web-02": fleetTestSession("web-02", fleetTestReleaseOld),
		"web-03": fleetTestSession("web-03", fleetTestReleaseNew),
	}

	opts := rollbackTestOptions(1, "", "")
	opts.all = true

	var err error

	_, stderr := captureCmdStreams(t, func() {
		err = runRollback(opts, fleetTestDeps(t, sessions).withAllServers(true))
	})
	wantExitCode(t, err, 1)

	if !strings.Contains(stderr, "servers are on different releases") || !strings.Contains(stderr, "--release") {
		t.Errorf("stderr = %s", stderr)
	}

	for name, session := range sessions {
		if strings.Contains(strings.Join(session.commands, "\n"), "nextdeployd rollback") {
			t.Errorf("%s was rolled back on a mixed fleet", name)
		}
	}
}

func TestRollbackReleaseIsVerified(t *testing.T) {
	// The fake never moves, so a rollback "succeeds" without landing: that
	// must be reported, not trusted.
	chdirWithNextDeployYAML(t, remoteTestVPSYAML)

	session := fleetTestSession("prod", fleetTestReleaseNew)
	sessions := map[string]*fakeSSHSession{"prod": session}

	opts := rollbackTestOptions(1, "", "")
	opts.release = fleetTestReleaseOld

	var err error

	_, stderr := captureCmdStreams(t, func() { err = runRollback(opts, fleetTestDeps(t, sessions)) })
	wantExitCode(t, err, 1)

	if !strings.Contains(stderr, "did not land") {
		t.Errorf("stderr = %s", stderr)
	}

	if !strings.Contains(strings.Join(session.commands, "\n"), "--toRelease='"+fleetTestReleaseOld+"'") {
		t.Errorf("commands = %q", session.commands)
	}
}

func TestRollbackFleetFlagValidation(t *testing.T) {
	for _, testCase := range []struct {
		name string
		yaml string
		opts *rollbackOptions
		want string
	}{
		{name: "bad release", yaml: remoteTestVPSYAML, want: "invalid release id", opts: &rollbackOptions{
			steps: 1, toCommit: "", environment: "", server: "", all: false, release: "latest",
		}},
		{name: "release and to", yaml: remoteTestVPSYAML, want: "cannot be combined", opts: &rollbackOptions{
			steps: 1, toCommit: "abc", environment: "", server: "", all: false, release: fleetTestReleaseOld,
		}},
		{name: "all on serverless", yaml: remoteTestCloudflareYAML, want: "for VPS targets", opts: &rollbackOptions{
			steps: 1, toCommit: "", environment: "", server: "", all: true, release: "",
		}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			chdirWithNextDeployYAML(t, testCase.yaml)

			var err error

			_, stderr := captureCmdStreams(t, func() { err = runRollback(testCase.opts, failingRemoteDeps(t)) })
			wantExitCode(t, err, 1)

			if !strings.Contains(stderr, testCase.want) {
				t.Errorf("stderr missing %q:\n%s", testCase.want, stderr)
			}
		})
	}
}

func TestStatusAllReportsEveryServer(t *testing.T) {
	chdirWithNextDeployYAML(t, fleetTestYAML)

	sessions := map[string]*fakeSSHSession{
		"web-01": fleetTestSession("web-01", fleetTestReleaseNew),
		"web-02": fleetTestSession("web-02", fleetTestReleaseOld),
	}

	opts := statusOptions{jsonOutput: true, environment: "", server: "", all: true}

	var err error

	stdout, _ := captureCmdStreams(t, func() {
		err = runStatus(t.Context(), opts, fleetTestDeps(t, sessions).withAllServers(true))
	})
	wantExitCode(t, err, 1)

	var rep statusFleetReport

	jsonErr := json.Unmarshal([]byte(stdout), &rep)
	if jsonErr != nil {
		t.Fatalf("stdout is not the report: %v\n%s", jsonErr, stdout)
	}

	if rep.Healthy || !rep.MixedReleases || len(rep.Servers) != 3 || len(rep.Releases) != 2 {
		t.Errorf("report = %+v", rep)
	}

	if !rep.Servers[0].Reachable || rep.Servers[0].Service != statusOnline || rep.Servers[0].Release != fleetTestReleaseNew {
		t.Errorf("web-01 = %+v", rep.Servers[0])
	}

	if rep.Servers[2].Reachable || !strings.Contains(rep.Servers[2].Error, "server unreachable") {
		t.Errorf("web-03 = %+v", rep.Servers[2])
	}
}

func TestSecretsSetAllComparesChecksums(t *testing.T) {
	secretsTestDir(t, fleetTestYAML, "")

	sessions := map[string]*fakeSSHSession{
		"web-01": fleetTestSession("web-01", fleetTestReleaseNew),
		"web-02": fleetTestSession("web-02", fleetTestReleaseNew),
		"web-03": fleetTestSession("web-03", fleetTestReleaseNew),
	}
	sessions["web-01"].replies["checksum"] = fleetTestChecksumA + "\n"
	sessions["web-02"].replies["checksum"] = fleetTestChecksumA + "\n"
	sessions["web-03"].replies["checksum"] = fleetTestChecksumB + "\n"

	var err error

	_, stderr := captureCmdStreams(t, func() {
		err = runSecretAction(secretsActionSet, []string{"API_KEY=x"}, "", fleetTestDeps(t, sessions).withAllServers(true))
	})
	wantExitCode(t, err, 1)

	if !strings.Contains(stderr, "Secrets differ across servers (web-01,web-02=aaaaaaaaaaaa; web-03=bbbbbbbbbbbb)") {
		t.Errorf("stderr = %s", stderr)
	}

	for name, session := range sessions {
		if len(session.stdins) != 1 || session.stdins[0] != "x" {
			t.Errorf("%s stdins = %q", name, session.stdins)
		}
	}

	sessions["web-03"].replies["checksum"] = fleetTestChecksumA + "\n"

	_, stderr = captureCmdStreams(t, func() {
		err = runSecretAction(secretsActionSet, []string{"API_KEY=x"}, "", fleetTestDeps(t, sessions).withAllServers(true))
	})
	wantExitCode(t, err, 0)

	if !strings.Contains(stderr, "Every server holds the same secrets") {
		t.Errorf("stderr = %s", stderr)
	}
}

func TestUpgradeTargets(t *testing.T) {
	t.Parallel()

	named, unnamed := new(config.ServerConfig), new(config.ServerConfig)
	named.Name, unnamed.Host = "web-01", "203.0.113.12"
	servers := []config.ServerConfig{*named, *unnamed}

	got := upgradeTargets(servers, upgradeDaemonOptions{server: "", all: true})
	if strings.Join(got, ",") != "web-01,203.0.113.12" {
		t.Errorf("--all targets = %q", got)
	}

	got = upgradeTargets(servers[:1], upgradeDaemonOptions{server: "", all: false})
	if len(got) != 1 || got[0] != "" {
		t.Errorf("single target = %q, want the --server value unchanged", got)
	}
}

func TestShipAllRefusesUnreachableBeforeTheBuild(t *testing.T) {
	chdirWithNextDeployYAML(t, fleetTestYAML)

	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}

	opts := shipTestJSONOptions()
	opts.all = true

	run, _, jsonBuf := shipTestRunWith(opts)
	sessions := map[string]*fakeSSHSession{
		"web-01": fleetTestSession("web-01", fleetTestReleaseOld),
		"web-03": fleetTestSession("web-03", fleetTestReleaseOld),
	}
	run.openSSH = fleetTestDeps(t, sessions).openSSH

	err = run.fleetPreflight(t.Context(), cfg)
	wantExitCode(t, err, 1)

	rep := decodeShipReport(t, jsonBuf)
	if rep.Stage != "connect" || !strings.Contains(rep.Error, "--allow-partial") || rep.Server != shipServerAll {
		t.Errorf("report = %+v", rep)
	}

	if rep.Fleet == nil || rep.Fleet.Nodes[1].State != fleet.StateFailed || rep.Fleet.FailedPhase != fleet.PhaseInspect {
		t.Errorf("fleet = %+v", rep.Fleet)
	}

	// --allow-partial goes ahead and reports the skipped server.
	opts.allowPartial = true
	run, _, jsonBuf = shipTestRunWith(opts)
	run.openSSH = fleetTestDeps(t, sessions).openSSH

	err = run.fleetPreflight(t.Context(), cfg)
	if err != nil {
		t.Fatalf("preflight with --allow-partial: %v", err)
	}

	if jsonBuf.Len() != 0 || run.rep.Fleet == nil || !run.rep.Fleet.Partial || !run.rep.Fleet.Nodes[1].Skipped {
		t.Errorf("fleet = %+v", run.rep.Fleet)
	}
}

func TestShipAllAllowPartialDoesNotSkipAKeyError(t *testing.T) {
	chdirWithNextDeployYAML(t, fleetTestYAML)

	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}

	opts := shipTestJSONOptions()
	opts.all, opts.allowPartial = true, true

	run, _, jsonBuf := shipTestRunWith(opts)
	open := fleetTestDeps(t, map[string]*fakeSSHSession{
		"web-01": fleetTestSession("web-01", fleetTestReleaseOld),
		"web-03": fleetTestSession("web-03", fleetTestReleaseOld),
	}).openSSH
	run.openSSH = func(target string) (sshDeploySession, error) {
		if target == "web-02" {
			// What server.New returns for a key_path that does not exist.
			return nil, fmt.Errorf("open SSH session: %w",
				fmt.Errorf("failed to connect to deployment server web-02: %w", server.ErrLocalSSHConfig))
		}

		return open(target)
	}

	err = run.fleetPreflight(t.Context(), cfg)
	wantExitCode(t, err, 1)

	rep := decodeShipReport(t, jsonBuf)
	if rep.Stage != "config" || rep.Fleet == nil || rep.Fleet.Partial || rep.Fleet.Nodes[1].Skipped ||
		!strings.Contains(rep.Error, "nextdeploy.yml") || !strings.Contains(rep.Error, "--allow-partial only skips") {
		t.Errorf("report = %+v, fleet = %+v", rep, rep.Fleet)
	}
}

func TestShipAllAllowPartialNeverSkipsAHostKeyMismatch(t *testing.T) {
	chdirWithNextDeployYAML(t, fleetTestYAML)

	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}

	opts := shipTestJSONOptions()
	opts.all, opts.allowPartial = true, true

	run, _, jsonBuf := shipTestRunWith(opts)
	open := fleetTestDeps(t, map[string]*fakeSSHSession{
		"web-01": fleetTestSession("web-01", fleetTestReleaseOld),
		"web-03": fleetTestSession("web-03", fleetTestReleaseOld),
	}).openSSH
	run.openSSH = func(target string) (sshDeploySession, error) {
		if target == "web-02" {
			// What connectSSH returns when the server's key is not the pinned one.
			return nil, fmt.Errorf("open SSH session: %w: %w", server.ErrHostKeyRejected, server.ErrLocalSSHConfig)
		}

		return open(target)
	}

	err = run.fleetPreflight(t.Context(), cfg)
	wantExitCode(t, err, 1)

	rep := decodeShipReport(t, jsonBuf)
	if rep.Stage != "config" || rep.Fleet == nil || rep.Fleet.Partial || rep.Fleet.Nodes[1].Skipped ||
		!strings.Contains(rep.Error, "web-02") || !strings.Contains(rep.Error, "never skips a server whose host key") {
		t.Errorf("report = %+v, fleet = %+v", rep, rep.Fleet)
	}
}

func TestSSHNodeKeyErrorIsNotUnreachable(t *testing.T) {
	t.Parallel()

	node := newSSHNode("web-02", "shop", func(string) (sshDeploySession, error) {
		return nil, fmt.Errorf("open: %w", server.ErrLocalSSHConfig)
	})

	err := node.connect()
	if errors.Is(err, fleet.ErrUnreachable) || !errors.Is(err, server.ErrLocalSSHConfig) {
		t.Errorf("connect = %v", err)
	}

	node = newSSHNode("web-02", "shop", func(string) (sshDeploySession, error) { return nil, errRemoteTestSSH })

	err = node.connect()
	if !errors.Is(err, fleet.ErrUnreachable) {
		t.Errorf("dial failure = %v", err)
	}
}

func TestShipServerFlagChecks(t *testing.T) {
	for _, testCase := range []struct {
		name string
		yaml string
		edit func(*shipOptions)
		want string
	}{
		{
			name: "allow-partial alone", yaml: fleetTestYAML,
			edit: func(o *shipOptions) { o.allowPartial = true }, want: "--allow-partial only applies to --all",
		},
		{
			name: "all with server", yaml: fleetTestYAML,
			edit: func(o *shipOptions) { o.all, o.server = true, "web-01" }, want: "cannot combine --all with --server",
		},
		{
			name: "all on serverless", yaml: remoteTestCloudflareYAML,
			edit: func(o *shipOptions) { o.all = true }, want: "--all is for VPS targets",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			chdirWithNextDeployYAML(t, testCase.yaml)

			cfg, err := config.Load()
			if err != nil {
				t.Fatal(err)
			}

			opts := shipTestJSONOptions()
			testCase.edit(&opts)

			run, _, jsonBuf := shipTestRunWith(opts)

			err = run.checkServerFlags(cfg)
			wantExitCode(t, err, 1)

			rep := decodeShipReport(t, jsonBuf)
			if rep.Stage != "config" || !strings.Contains(rep.Error, testCase.want) {
				t.Errorf("report = %+v, want %q", rep, testCase.want)
			}
		})
	}
}

func TestShipFleetStage(t *testing.T) {
	t.Parallel()

	for phase, want := range map[string]string{
		fleet.PhaseInspect: "connect", fleet.PhaseStage: "upload", fleet.PhaseActivate: "activate",
	} {
		if got := shipFleetStage(phase); got != want {
			t.Errorf("shipFleetStage(%q) = %q, want %q", phase, got, want)
		}
	}
}

func decodeShipReport(t *testing.T, buf *bytes.Buffer) shipReport {
	t.Helper()

	var rep shipReport

	err := json.Unmarshal(buf.Bytes(), &rep)
	if err != nil {
		t.Fatalf("not a ship report: %v\n%s", err, buf.String())
	}

	return rep
}

func TestMCPFleetArguments(t *testing.T) {
	tests := []struct {
		tool    string
		args    map[string]any
		want    string
		wantErr string
	}{
		{
			tool: mcpToolShip, args: map[string]any{mcpArgEnvironment: "pr-7", mcpArgAllServers: true},
			want:    "ship --json --verify --environment pr-7 --all",
			wantErr: "",
		},
		{
			tool:    mcpToolShip,
			args:    map[string]any{mcpArgEnvironment: "pr-7", mcpArgAllServers: true, mcpArgAllowPartial: true},
			want:    "ship --json --verify --allow-partial --environment pr-7 --all",
			wantErr: "",
		},
		{
			tool: mcpToolShip, args: map[string]any{mcpArgEnvironment: "pr-7", mcpArgAllowPartial: true},
			want:    "",
			wantErr: "allow_partial only applies",
		},
		{
			tool:    mcpToolShip,
			args:    map[string]any{mcpArgEnvironment: "pr-7", mcpArgAllServers: true, mcpArgServer: "web-01"},
			want:    "",
			wantErr: "not both",
		},
		{
			tool: mcpToolStatus, args: map[string]any{mcpArgAllServers: true},
			want:    "status --json --all",
			wantErr: "",
		},
		{
			tool:    mcpToolRollback,
			args:    map[string]any{mcpArgEnvironment: "staging", mcpArgRelease: fleetTestReleaseOld, mcpArgAllServers: true},
			want:    "rollback --release " + fleetTestReleaseOld + " --environment staging --all",
			wantErr: "",
		},
		{
			tool:    mcpToolRollback,
			args:    map[string]any{mcpArgEnvironment: "staging", mcpArgRelease: "--force"},
			want:    "",
			wantErr: "invalid release id",
		},
		{
			tool:    mcpToolRollback,
			args:    map[string]any{mcpArgEnvironment: "staging", mcpArgRelease: fleetTestReleaseOld, "steps": 2},
			want:    "",
			wantErr: "use release on its own",
		},
	}

	for _, testCase := range tests {
		cli := newMCPFakeCLI(0, `{"status":"success"}`, "")
		payload, isErr := callTool(t, cli, testCase.tool, testCase.args)

		if testCase.wantErr != "" {
			text := fmt.Sprint(payload)
			if !isErr || !strings.Contains(text, testCase.wantErr) || len(cli.calls) != 0 {
				t.Errorf("%s %v: payload = %s, want error %q", testCase.tool, testCase.args, text, testCase.wantErr)
			}

			continue
		}

		if got := strings.Join(cli.lastArgs(), " "); got != testCase.want {
			t.Errorf("%s argv = %q, want %q", testCase.tool, got, testCase.want)
		}
	}
}

func TestMCPFleetToolsAdvertiseAllServers(t *testing.T) {
	for _, tool := range getMCPTools() {
		schema, isMap := tool.InputSchema.(map[string]any)
		if !isMap {
			t.Fatalf("%s: schema is %T", tool.Name, tool.InputSchema)
		}

		props, hasProps := schema["properties"].(map[string]any)
		if !hasProps {
			t.Fatalf("%s: schema has no properties", tool.Name)
		}

		_, has := props[mcpArgAllServers]

		want := tool.Name == mcpToolShip || tool.Name == mcpToolStatus || tool.Name == mcpToolRollback
		if has != want {
			t.Errorf("%s: all_servers advertised = %v, want %v", tool.Name, has, want)
		}
	}
}
