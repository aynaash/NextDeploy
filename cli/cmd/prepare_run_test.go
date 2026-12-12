package cmd

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// TestPreparePlaybookIsEmbedded is the regression test for the lost
// //go:embed directive: without it preparePlaybookYAML was empty and
// `prepare` wrote a blank playbook to the temp dir and ran it.
func TestPreparePlaybookIsEmbedded(t *testing.T) {
	onDisk, err := os.ReadFile(filepath.Join("ansible", "playbooks", "prepare.yml"))
	if err != nil {
		t.Fatal(err)
	}

	if preparePlaybookYAML == "" {
		t.Fatal("preparePlaybookYAML is empty: the //go:embed directive is missing")
	}

	if preparePlaybookYAML != string(onDisk) {
		t.Error("embedded playbook differs from ansible/playbooks/prepare.yml")
	}

	if !strings.Contains(preparePlaybookYAML, "hosts:") {
		t.Error("embedded playbook does not look like an Ansible playbook")
	}
}

// prepareFakeBinDir makes PATH a fresh, empty directory and returns it, so
// only the fake tools a test writes there can be found. TMPDIR and HOME move
// into the test's temp tree too.
func prepareFakeBinDir(t *testing.T) string {
	t.Helper()

	if runtime.GOOS == "windows" {
		t.Skip("fake tools are POSIX shell scripts")
	}

	prepareRequireSh(t)

	bin := t.TempDir()
	t.Setenv("PATH", bin)
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("HOME", t.TempDir())

	return bin
}

// prepareFakeTool writes an executable /bin/sh script called name into dir.
func prepareFakeTool(t *testing.T, dir, name, body string) {
	t.Helper()

	path := filepath.Join(dir, name)

	err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = os.Chmod(path, 0o700) //nolint:gosec // a fake tool on a test-only PATH has to be executable
	if err != nil {
		t.Fatal(err)
	}
}

// prepareReadFile returns the content of path, failing the test if it can't.
func prepareReadFile(t *testing.T, path string) string {
	t.Helper()

	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}

	return string(data)
}

// prepareTestServer is server "prod" at 203.0.113.7 with login "deploy".
func prepareTestServer() *config.ServerConfig {
	server := prepareTestRootServer("203.0.113.7")
	server.Name = "prod"
	server.Username = "deploy"

	return server
}

func TestWriteInventoryCredentials(t *testing.T) {
	tests := []struct {
		name     string
		set      func(*config.ServerConfig)
		want     string
		wantFile bool
	}{
		{
			name: "key path and custom port", set: func(s *config.ServerConfig) { s.KeyPath, s.Port = "~/.ssh/id", 2222 },
			want: "ansible_port=2222 ansible_user=deploy ansible_python_interpreter=auto_silent " +
				"ansible_ssh_private_key_file=~/.ssh/id\n",
			wantFile: false,
		},
		{
			name: "inline key", set: func(s *config.ServerConfig) { s.SSHKey = "-----KEY-----" },
			want: "ansible_ssh_private_key_file=", wantFile: true,
		},
		{
			name: "password", set: func(s *config.ServerConfig) { s.Password = "hunter2" },
			want:     "ansible_port=22 ansible_user=deploy ansible_python_interpreter=auto_silent ansible_ssh_pass=hunter2\n",
			wantFile: false,
		},
		{
			name: "agent", set: func(*config.ServerConfig) {},
			want: "ansible_python_interpreter=auto_silent\n", wantFile: false,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			dir := t.TempDir()
			server := prepareTestServer()
			testCase.set(server)

			path, err := writeInventory(dir, "prod", server)
			if err != nil {
				t.Fatal(err)
			}

			got := prepareReadFile(t, path)
			if !strings.HasPrefix(got, "[target]\nprod ansible_host=203.0.113.7 ") || !strings.Contains(got, testCase.want) {
				t.Errorf("inventory = %q, want it to contain %q", got, testCase.want)
			}

			keyPath := filepath.Join(dir, "id_ansible")

			_, statErr := os.Stat(keyPath)
			if (statErr == nil) != testCase.wantFile {
				t.Errorf("inline key file exists = %v, want %v", statErr == nil, testCase.wantFile)
			}

			if testCase.wantFile && prepareReadFile(t, keyPath) != "-----KEY-----" {
				t.Error("inline key written wrongly")
			}
		})
	}
}

func TestWriteInventoryFailures(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")

	_, err := writeInventory(missing, "prod", prepareTestServer())
	if err == nil {
		t.Error("writing into a missing dir must fail")
	}

	server := prepareTestServer()
	server.SSHKey = "k"

	_, err = writeInventory(missing, "prod", server)
	if err == nil || !strings.Contains(err.Error(), "inline SSH key") {
		t.Errorf("inline key err = %v", err)
	}
}

func TestRunAnsible(t *testing.T) {
	bin := prepareFakeBinDir(t)
	record := filepath.Join(t.TempDir(), "args")
	prepareFakeTool(t, bin, "ansible-playbook",
		`echo "$@ pipelining=$ANSIBLE_PIPELINING hostkey=${ANSIBLE_HOST_KEY_CHECKING:-unset}" > "`+record+`"`)
	// Ansible's ssh plugin puts StrictHostKeyChecking=no ahead of
	// --ssh-extra-args when host key checking is off, and ssh keeps the
	// first value, so accept-new would never apply.
	t.Setenv("ANSIBLE_HOST_KEY_CHECKING", "") // ${...:-unset} treats empty as unset.

	opts := newPrepareOptions()
	opts.verbose = true

	var out bytes.Buffer

	err := runAnsible(context.Background(), newCmdTestLogger(), "inv.ini", "play.yml", &out, opts)
	if err != nil {
		t.Fatal(err)
	}

	got := prepareReadFile(t, record)
	if !strings.HasPrefix(got, "-i inv.ini play.yml --ssh-extra-args=-o StrictHostKeyChecking=accept-new") ||
		!strings.Contains(got, " -v pipelining=True hostkey=unset") {
		t.Errorf("ansible-playbook args = %q", got)
	}
}

func TestRunAnsibleFailures(t *testing.T) {
	bin := prepareFakeBinDir(t)
	prepareFakeTool(t, bin, "ansible-playbook", "exit 3")

	var out bytes.Buffer

	err := runAnsible(context.Background(), newCmdTestLogger(), "i", "p", &out, newPrepareOptions())
	if err == nil || !strings.Contains(err.Error(), "ansible-playbook exited with error") {
		t.Errorf("err = %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err = runAnsible(ctx, newCmdTestLogger(), "i", "p", &out, newPrepareOptions())
	if !errors.Is(err, context.Canceled) {
		t.Errorf("canceled err = %v, want context.Canceled", err)
	}
}

func TestEnsureAnsible(t *testing.T) {
	tests := []struct {
		name      string
		tools     map[string]string
		stdin     string
		wantErr   error
		wantOut   string
		wantFails bool
	}{
		{
			name: "already installed", tools: map[string]string{"ansible-playbook": "exit 0"}, stdin: "",
			wantErr: nil, wantOut: "", wantFails: false,
		},
		{
			name: "no installer", tools: map[string]string{}, stdin: "", wantErr: errPrepareNoInstaller,
			wantOut: "Please install Ansible manually", wantFails: true,
		},
		{
			name: "declined", tools: map[string]string{"pipx": "exit 0"}, stdin: "n\n", wantErr: errPrepareInstallDeclined,
			wantOut: "Suggested install command: pipx install ansible", wantFails: true,
		},
		{
			name: "installer fails", tools: map[string]string{"pipx": "echo boom; exit 1"}, stdin: "y\n", wantErr: nil,
			wantOut: "boom", wantFails: true,
		},
		{
			name: "installed but not on PATH", tools: map[string]string{"pipx": "exit 0"}, stdin: "\n",
			wantErr: errPrepareAnsibleNotInPath, wantOut: "still not in PATH", wantFails: true,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			bin := prepareFakeBinDir(t)
			for name, body := range testCase.tools {
				prepareFakeTool(t, bin, name, body)
			}

			withStdinText(t, testCase.stdin)

			var out bytes.Buffer

			err := ensureAnsible(context.Background(), &out)
			if testCase.wantFails != (err != nil) {
				t.Fatalf("err = %v, want failure %v", err, testCase.wantFails)
			}

			if testCase.wantErr != nil && !errors.Is(err, testCase.wantErr) {
				t.Errorf("err = %v, want %v", err, testCase.wantErr)
			}

			if !strings.Contains(out.String(), testCase.wantOut) {
				t.Errorf("output missing %q:\n%s", testCase.wantOut, out.String())
			}
		})
	}
}

func TestEnsureAnsibleInstallsWithPipx(t *testing.T) {
	bin := prepareFakeBinDir(t)
	// The fake pipx "installs" ansible-playbook next to itself.
	prepareFakeTool(t, bin, "pipx",
		`printf '#!/bin/sh\nexit 0\n' > "`+bin+`/ansible-playbook" && /bin/chmod 700 "`+bin+`/ansible-playbook"`)
	withStdinText(t, "yes\n")

	var out bytes.Buffer

	err := ensureAnsible(context.Background(), &out)
	if err != nil {
		t.Fatalf("ensureAnsible() = %v\n%s", err, out.String())
	}

	if !strings.Contains(out.String(), "Ansible installed successfully.") {
		t.Errorf("output = %q", out.String())
	}

	if !strings.Contains(os.Getenv("PATH"), filepath.Join(os.Getenv("HOME"), ".local", "bin")) {
		t.Error("~/.local/bin should be added to PATH after an install")
	}
}

func TestAnsibleInstallMethodsStartWithPipx(t *testing.T) {
	methods := ansibleInstallMethods()
	if len(methods) < 2 || methods[0].label != "pipx install ansible" || methods[0].prereq != "pipx" {
		t.Fatalf("methods = %+v", methods)
	}

	for _, method := range methods {
		if method.label != method.bin+" "+strings.Join(method.args, " ") {
			t.Errorf("label %q must be the command it runs", method.label)
		}
	}

	pip := preparePipInstall(preparePip3, prepareBreakSystemPackages)
	if pip.label != "pip3 install --user --break-system-packages ansible" {
		t.Errorf("pip label = %q", pip.label)
	}

	sudo := prepareSudoInstall("apt-get")
	if sudo.label != "sudo apt-get install -y ansible" || sudo.prereq != "apt-get" {
		t.Errorf("sudo method = %+v", sudo)
	}
}

func TestPrepareConfirmInstall(t *testing.T) {
	for input, want := range map[string]bool{"\n": true, "Y\n": true, "yes\n": true, "n\n": false, "nope\n": false} {
		withStdinText(t, input)

		var out bytes.Buffer

		if got := prepareConfirmInstall(&out); got != want {
			t.Errorf("prepareConfirmInstall(%q) = %v, want %v", input, got, want)
		}
	}
}

func TestCreateAppDirectory(t *testing.T) {
	bin := prepareFakeBinDir(t)
	server := prepareTestServer()

	var out bytes.Buffer

	err := CreateAppDirectory(context.Background(), "prod", server, &out)
	if err == nil || !strings.Contains(err.Error(), "ansible not found") {
		t.Errorf("without ansible err = %v", err)
	}

	record := filepath.Join(t.TempDir(), "args")
	prepareFakeTool(t, bin, prepareAnsible, `echo "$@" > "`+record+`"`)

	captureCmdStreams(t, func() { err = CreateAppDirectory(context.Background(), "prod", server, &out) })

	if err != nil {
		t.Fatal(err)
	}

	got := prepareReadFile(t, record)
	if !strings.Contains(got, "target -m ansible.builtin.file -a path=/opt/nextjs-app state=directory") ||
		!strings.Contains(got, "--become") {
		t.Errorf("ansible args = %q", got)
	}

	prepareFakeTool(t, bin, prepareAnsible, "exit 2")

	err = CreateAppDirectory(context.Background(), "prod", server, &out)
	if err == nil || !strings.Contains(err.Error(), "failed to create application directory") {
		t.Errorf("failing ansible err = %v", err)
	}
}

func TestRunPrepareAgentPassesFlags(t *testing.T) {
	session := newFakeSSHSession()
	session.output = "step done\n"
	session.replies[releaseCheckMarker] = signedReleaseCheck()

	var out bytes.Buffer

	opts := agentOptions{SkipRuntimes: true, SkipHardening: true, SkipFirewall: true, BehindCloudflare: true, TrustedProxies: nil, Domain: ""}

	var dialed []string

	err := runPrepareAgent(context.Background(), "prod", prepareTestServer(), &out, opts,
		func(target string) (sshDeploySession, error) {
			dialed = append(dialed, target)

			return session, nil
		}, acceptChecksums)
	if err != nil {
		t.Fatal(err)
	}

	// Only the server being prepared is dialed, not every configured one.
	if strings.Join(dialed, ",") != "prod" {
		t.Errorf("dialed %q, want only prod", dialed)
	}

	if len(session.commands) != 2 || !strings.Contains(session.commands[0], releaseCheckMarker) ||
		!strings.Contains(session.commands[1],
			"nextdeployd prepare --skip-runtimes --skip-hardening --skip-firewall --behind-cloudflare=true\n") {
		t.Errorf("bootstrap script = %q", session.commands)
	}

	if !strings.Contains(out.String(), "agent mode") || !strings.Contains(out.String(), "step done") {
		t.Errorf("output = %q", out.String())
	}

	if session.closed != 1 {
		t.Errorf("closed = %d, want 1", session.closed)
	}
}

// TestRunPrepareAgentSendsBehindCloudflareFalse: false is sent explicitly,
// because nextdeployd reads a missing flag as "keep the host's mode" and
// only =false switches a locked host back to open.
func TestRunPrepareAgentSendsBehindCloudflareFalse(t *testing.T) {
	session := newFakeSSHSession()
	session.replies[releaseCheckMarker] = signedReleaseCheck()

	var out bytes.Buffer

	opts := agentOptions{SkipRuntimes: false, SkipHardening: false, SkipFirewall: false, BehindCloudflare: false, TrustedProxies: nil, Domain: ""}

	err := runPrepareAgent(context.Background(), "prod", prepareTestServer(), &out, opts,
		func(string) (sshDeploySession, error) { return session, nil }, acceptChecksums)
	if err != nil {
		t.Fatal(err)
	}

	if len(session.commands) != 2 ||
		!strings.Contains(session.commands[1], "nextdeployd prepare --behind-cloudflare=false\n") {
		t.Errorf("bootstrap script = %q", session.commands)
	}
}

// TestRunPrepareAgentSendsTrustedProxies: ingress.type external locks the
// host to the load balancer; every other prepare sends exactly what it did.
func TestRunPrepareAgentSendsTrustedProxies(t *testing.T) {
	session := newFakeSSHSession()
	session.replies[releaseCheckMarker] = signedReleaseCheck()

	var out bytes.Buffer

	opts := agentOptions{
		SkipRuntimes: false, SkipHardening: false, SkipFirewall: false, BehindCloudflare: false,
		TrustedProxies: []string{"10.0.0.0/16", "2001:db8::/48"}, Domain: "",
	}

	err := runPrepareAgent(context.Background(), "prod", prepareTestServer(), &out, opts,
		func(string) (sshDeploySession, error) { return session, nil }, acceptChecksums)
	if err != nil {
		t.Fatal(err)
	}

	want := "nextdeployd prepare --behind-cloudflare=false --trusted-proxies=10.0.0.0/16,2001:db8::/48\n"
	if len(session.commands) != 2 || !strings.Contains(session.commands[1], want) {
		t.Errorf("bootstrap script = %q, want %q", session.commands, want)
	}
}

func TestRunPrepareAgentFailures(t *testing.T) {
	var out bytes.Buffer

	server := prepareTestServer()
	noFlags := agentOptions{SkipRuntimes: false, SkipHardening: false, SkipFirewall: false, BehindCloudflare: false, TrustedProxies: nil, Domain: ""}

	err := runPrepareAgent(context.Background(), "prod", server, &out, noFlags,
		func(string) (sshDeploySession, error) { return nil, errRemoteTestSSH }, acceptChecksums)
	if !errors.Is(err, errRemoteTestSSH) || !strings.Contains(err.Error(), "connect to prod") {
		t.Errorf("connect err = %v", err)
	}

	session := newFakeSSHSession()
	session.replies[releaseCheckMarker] = signedReleaseCheck()
	session.failOn["install -m 0755"] = errRemoteTestExec

	err = runPrepareAgent(context.Background(), "prod", server, &out, noFlags,
		func(string) (sshDeploySession, error) { return session, nil }, acceptChecksums)
	if !errors.Is(err, errRemoteTestExec) || !strings.Contains(err.Error(), "prepare on prod") {
		t.Errorf("exec err = %v", err)
	}
}

// runPrepareForTest runs `prepare` with opts and returns what it wrote to the
// command output and the logger, plus the error.
func runPrepareForTest(
	t *testing.T, opts *prepareOptions, deps remoteCommandDeps,
) (out, logs string, err error) {
	t.Helper()

	var buf bytes.Buffer

	cmd := &cobra.Command{}
	cmd.SetOut(&buf)

	_, logs = captureCmdStreams(t, func() { err = runPrepare(cmd, opts, deps) })

	return buf.String(), logs, err
}

func prepareTestOptions(useAnsible bool) *prepareOptions {
	opts := newPrepareOptions()
	opts.timeout = time.Minute
	opts.useAnsible = useAnsible

	return opts
}

func TestRunPrepareAgentPath(t *testing.T) {
	chdirWithNextDeployYAML(t, remoteTestVPSYAML)

	session := newFakeSSHSession()

	out, _, err := runPrepareForTest(t, prepareTestOptions(false), sshDeps(t, session))
	wantExitCode(t, err, 0)

	if !strings.Contains(out, "Server prod prepared successfully!") || len(session.commands) != 2 {
		t.Errorf("out = %q, commands = %d", out, len(session.commands))
	}

	session.execErr = errRemoteTestExec

	_, logs, err := runPrepareForTest(t, prepareTestOptions(false), sshDeps(t, session))
	wantExitCode(t, err, 1)

	if !strings.Contains(logs, "Preparation failed") {
		t.Errorf("logs = %q", logs)
	}
}

// TestRunPrepareRemindsToProxyBehindCloudflare: a prepare that locks the
// server to Cloudflare names the hostnames to orange-cloud; an open one
// does not.
func TestRunPrepareRemindsToProxyBehindCloudflare(t *testing.T) {
	for yaml, want := range map[string]bool{
		remoteTestVPSYAML: false,
		strings.Replace(remoteTestVPSYAML, "  port: 3000\n",
			"  port: 3000\n  domain: shop.example.com\n  behind_cloudflare: true\n", 1): true,
	} {
		chdirWithNextDeployYAML(t, yaml)

		session := newFakeSSHSession()

		out, _, err := runPrepareForTest(t, prepareTestOptions(false), sshDeps(t, session))
		wantExitCode(t, err, 0)

		got := strings.Contains(out, "(shop.example.com, www.shop.example.com)")
		if got != want || strings.Contains(out, "orange cloud") != want {
			t.Errorf("behind_cloudflare=%v: out = %q", want, out)
		}

		if want && !strings.Contains(session.commands[1], "--behind-cloudflare=true") {
			t.Errorf("bootstrap = %q", session.commands[1])
		}
	}
}

func TestRunPrepareRefusesRootLogin(t *testing.T) {
	chdirWithNextDeployYAML(t, "version: \"1\"\napp:\n  name: demo\nservers:\n  - name: prod\n    host: 203.0.113.9\n    username: root\n")

	out, logs, err := runPrepareForTest(t, prepareTestOptions(false), failingRemoteDeps(t))
	wantExitCode(t, err, 1)

	if !strings.Contains(logs, "refusing to provision over the 'root' SSH login") || !strings.Contains(out, "203.0.113.9") {
		t.Errorf("logs = %q\nout = %q", logs, out)
	}
}

func TestRunPrepareConfigError(t *testing.T) {
	chdirWithNextDeployYAML(t, remoteTestCloudflareYAML)

	_, logs, err := runPrepareForTest(t, prepareTestOptions(false), failingRemoteDeps(t))
	wantExitCode(t, err, 1)

	if !strings.Contains(logs, "target is serverless") {
		t.Errorf("logs = %q", logs)
	}
}

func TestRunPrepareAnsiblePath(t *testing.T) {
	tests := []struct {
		name     string
		playbook string
		execErr  error
		wantCode int
		wantOut  string
		wantSSH  bool
	}{
		{name: "playbook succeeds", playbook: "exit 0", execErr: nil, wantCode: 0, wantOut: "prepared successfully", wantSSH: true},
		{name: "playbook fails", playbook: "exit 4", execErr: nil, wantCode: 1, wantOut: "Using the legacy Ansible path", wantSSH: false},
		{
			name: "hardening fails", playbook: "exit 0", execErr: errRemoteTestExec, wantCode: 1,
			wantOut: "Using the legacy Ansible path", wantSSH: true,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			chdirWithNextDeployYAML(t, remoteTestVPSYAML)

			bin := prepareFakeBinDir(t)
			record := filepath.Join(t.TempDir(), "playbook")
			// $3 is the playbook path: copy it so the test can check what ran.
			prepareFakeTool(t, bin, "ansible-playbook", `while read -r line; do echo "$line"; done < "$3" > "`+record+`"
`+testCase.playbook)

			session := newFakeSSHSession()
			session.execErr = testCase.execErr

			out, _, err := runPrepareForTest(t, prepareTestOptions(true), sshDeps(t, session))
			wantExitCode(t, err, testCase.wantCode)

			if !strings.Contains(out, testCase.wantOut) {
				t.Errorf("out missing %q:\n%s", testCase.wantOut, out)
			}

			if !strings.Contains(prepareReadFile(t, record), "hosts:") {
				t.Error("the embedded playbook must be what ansible-playbook runs")
			}

			// The playbook installs packages; the hardening (firewall, SSH,
			// fail2ban, automatic updates, ingress lockdown) comes from the
			// daemon's own prepare, so both paths leave the same host.
			ranHardening := len(session.commands) == 1 &&
				strings.Contains(session.commands[0], "/usr/local/bin/nextdeployd prepare --skip-runtimes") &&
				strings.Contains(session.commands[0], "--behind-cloudflare=false")
			if ranHardening != testCase.wantSSH {
				t.Errorf("daemon prepare ran = %v, want %v: %q", ranHardening, testCase.wantSSH, session.commands)
			}
		})
	}
}

func TestRunPrepareAnsibleMissing(t *testing.T) {
	chdirWithNextDeployYAML(t, remoteTestVPSYAML)
	prepareFakeBinDir(t)

	_, logs, err := runPrepareForTest(t, prepareTestOptions(true), failingRemoteDeps(t))
	wantExitCode(t, err, 1)

	if !strings.Contains(logs, "Ansible setup failed") {
		t.Errorf("logs = %q", logs)
	}
}

func TestPrepareServerWithAnsibleTempDirFailure(t *testing.T) {
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))

	var (
		out bytes.Buffer
		err error
	)

	_, logs := captureCmdStreams(t, func() {
		err = prepareServerWithAnsible(context.Background(), newCmdTestLogger(), &out, "prod",
			prepareTestServer(), prepareTestOptions(true), failingRemoteDeps(t).openSSH)
	})

	wantExitCode(t, err, 1)

	if !strings.Contains(logs, "Failed to create temp dir") {
		t.Errorf("logs = %q", logs)
	}
}

func TestPrepareCancelOnSignalStops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stop := prepareCancelOnSignal(newCmdTestLogger(), cancel)
	stop()

	if ctx.Err() != nil {
		t.Error("stopping the signal watcher must not cancel the run")
	}
}

func TestResolveTargetServersErrors(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		server  string
		wantErr error
	}{
		{name: "no servers", yaml: "version: \"1\"\napp:\n  name: demo\n", server: "", wantErr: config.ErrNoServers},
		{name: "unknown server", yaml: remoteTestVPSYAML, server: "staging", wantErr: config.ErrServerNotFound},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			chdirWithNextDeployYAML(t, testCase.yaml)

			opts := newPrepareOptions()
			opts.serverName = testCase.server

			var err error

			captureCmdStreams(t, func() { _, err = resolveTargetServers(opts) })

			if !errors.Is(err, testCase.wantErr) {
				t.Errorf("err = %v, want %v", err, testCase.wantErr)
			}
		})
	}

	chdirWithNextDeployYAML(t, "")

	var err error

	captureCmdStreams(t, func() { _, err = resolveTargetServers(newPrepareOptions()) })

	if err == nil || !strings.Contains(err.Error(), "failed to load config") {
		t.Errorf("missing config err = %v", err)
	}
}

const prepareTestTwoServersYAML = `version: "1"
app:
  name: demo
servers:
  - name: prod
    host: 203.0.113.7
    username: deploy
  - name: staging
    host: 203.0.113.8
    username: deploy
`

func TestResolveTargetServersMatchesHost(t *testing.T) {
	chdirWithNextDeployYAML(t, prepareTestTwoServersYAML)

	opts := newPrepareOptions()
	opts.serverName = " 203.0.113.8 "

	got, err := resolveTargetServers(opts)
	if err != nil || len(got) != 1 || got[0].Name != "staging" {
		t.Errorf("select by host = %v, %v", got, err)
	}
}

// Several servers and no flag used to prepare servers[0] quietly.
func TestResolveTargetServersRefusesToGuess(t *testing.T) {
	chdirWithNextDeployYAML(t, prepareTestTwoServersYAML)

	_, err := resolveTargetServers(newPrepareOptions())
	if !errors.Is(err, config.ErrServerChoiceRequired) {
		t.Fatalf("err = %v, want ErrServerChoiceRequired", err)
	}

	if !strings.Contains(err.Error(), "--server prod") || !strings.Contains(err.Error(), "--all") {
		t.Errorf("refusal %q should offer --server and --all", err)
	}
}

func TestNewPrepareCmdFlags(t *testing.T) {
	cmd := newPrepareCmd()
	for _, name := range []string{
		"verbose", "timeout", "stream", "allow-root", "ansible", "skip-runtimes", "skip-hardening", "skip-firewall",
		"server", "all",
	} {
		if cmd.Flags().Lookup(name) == nil {
			t.Errorf("flag --%s missing", name)
		}
	}
}

// preparePlaybookTask is the part of a playbook task the tests read.
type preparePlaybookTask struct {
	Name  string `yaml:"name"`
	Shell string `yaml:"ansible.builtin.shell"`
}

// TestPreparePlaybookVerifiesTheDaemonDownload: the --ansible path installs
// the daemon as root, so the archive must be checked against the release's
// checksums.txt, and neither path may float to an unpinned latest when the
// CLI passes its tag.
func TestPreparePlaybookVerifiesTheDaemonDownload(t *testing.T) {
	var playbook struct {
		Tasks []preparePlaybookTask `yaml:"tasks"`
	}

	var plays []yaml.Node

	err := yaml.Unmarshal([]byte(preparePlaybookYAML), &plays)
	if err != nil || len(plays) == 0 {
		t.Fatalf("parse playbook: %v", err)
	}

	err = plays[0].Decode(&playbook)
	if err != nil {
		t.Fatal(err)
	}

	shells := map[string]string{}
	for _, task := range playbook.Tasks {
		shells[task.Name] = task.Shell
	}

	download := shells["Phase 3 | Daemon | Download pre-built binary"]
	for _, want := range []string{"checksums.txt", "sha256sum --check", `ARCHIVE="nextdeployd_${TAG#v}_linux_${ARCH}.tar.gz"`} {
		if !strings.Contains(download, want) {
			t.Errorf("download task missing %q:\n%s", want, download)
		}
	}

	if !strings.Contains(shells["Phase 3 | Daemon | Resolve the release tag"], "nextdeploy_daemon_tag") {
		t.Error("the tag task ignores the CLI's nextdeploy_daemon_tag")
	}

	if strings.Contains(shells["Phase 3 | Daemon | Fallback: build from source via go install"], "nextdeployd@latest\n") {
		t.Error("the go install fallback must use the resolved tag")
	}
}

// TestRunAnsiblePassesTheCLIReleaseTag: a released CLI pins the daemon the
// playbook installs to its own version.
func TestRunAnsiblePassesTheCLIReleaseTag(t *testing.T) {
	bin := prepareFakeBinDir(t)
	record := filepath.Join(t.TempDir(), "args")
	prepareFakeTool(t, bin, "ansible-playbook", `echo "$@" > "`+record+`"`)

	saved := shared.Version
	shared.Version = "1.4.2"

	t.Cleanup(func() { shared.Version = saved })

	var out bytes.Buffer

	err := runAnsible(context.Background(), newCmdTestLogger(), "i", "p", &out, newPrepareOptions())
	if err != nil {
		t.Fatal(err)
	}

	if got := prepareReadFile(t, record); !strings.Contains(got, "--extra-vars nextdeploy_daemon_tag=v1.4.2") {
		t.Errorf("ansible-playbook args = %q", got)
	}
}
