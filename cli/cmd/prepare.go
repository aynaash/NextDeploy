package cmd

import (
	"bufio"
	"context"
	_ "embed" // //go:embed below loads the Ansible playbook into preparePlaybookYAML.
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/aynaash/nextdeploy/v3/shared"
	"github.com/aynaash/nextdeploy/v3/shared/config"

	"github.com/fatih/color"
	"github.com/spf13/cobra"

	"github.com/aynaash/nextdeploy/v3/shared/palette"
)

// preparePlaybookYAML is the Ansible playbook `prepare` runs on the server.
// It is embedded at build time so the binary needs no files next to it.
//
//go:embed ansible/playbooks/prepare.yml
var preparePlaybookYAML string

const (
	// prepareCmdName is the command's name, shared by Use, the logger and the explain text.
	prepareCmdName = "prepare"

	// prepareDefaultTimeout bounds the whole run: provisioning over slow SSH can take minutes.
	prepareDefaultTimeout = 10 * time.Minute

	// prepareFileMode is for the temp inventory, playbook and inline SSH key: owner-only.
	prepareFileMode = 0o600

	// prepareDefaultSSHPort is used when a server in nextdeploy.yml sets no port.
	prepareDefaultSSHPort = 22

	// prepareInventoryGroup is the Ansible inventory group every target is written under.
	prepareInventoryGroup = "target"

	// prepareRootRefusal is logged when prepare refuses a root SSH login.
	prepareRootRefusal = "refusing to provision over the 'root' SSH login. Set up a sudo-capable " +
		"user with the steps below, or pass --allow-root to override."
)

// Names used to build the Ansible install commands.
const (
	prepareAnsible             = "ansible"
	prepareInstallVerb         = "install"
	prepareAnswerYes           = "yes"
	prepareSudo                = "sudo"
	preparePip                 = "pip"
	preparePip3                = "pip3"
	prepareUserFlag            = "--user"
	prepareBreakSystemPackages = "--break-system-packages"
)

var (
	errPrepareNoInstaller      = errors.New("no suitable Ansible installer found")
	errPrepareInstallDeclined  = errors.New("user declined Ansible installation")
	errPrepareAnsibleNotInPath = errors.New("ansible-playbook not in PATH after install")
	errPrepareServerlessTarget = errors.New("target is serverless (no VPS servers to prepare). " +
		"For serverless infrastructure, use 'nextdeploy plan' and 'nextdeploy apply'")
)

// prepareOptions holds the prepare command's flag values.
type prepareOptions struct {
	verbose    bool
	timeout    time.Duration
	streamMode bool
	allowRoot  bool
	useAnsible bool
	allServers bool
	serverName string
	agent      agentOptions
}

// newPrepareOptions returns the options with every flag at its zero value.
func newPrepareOptions() *prepareOptions {
	return &prepareOptions{
		verbose:    false,
		timeout:    0,
		streamMode: false,
		allowRoot:  false,
		useAnsible: false,
		allServers: false,
		serverName: "",
		agent: agentOptions{
			SkipRuntimes:     false,
			SkipHardening:    false,
			SkipFirewall:     false,
			BehindCloudflare: false,
			TrustedProxies:   nil,
			Domain:           "",
		},
	}
}

func prepareLogger() *shared.Logger {
	return shared.PackageLogger(prepareCmdName, "🔧 PREPARE")
}

// prepareLogIgnored records an error that prepare deliberately carries on
// past (best-effort cleanup and terminal output). It is logged at debug level
// so it stays visible without failing the run.
func prepareLogIgnored(what string, err error) {
	if err != nil {
		prepareLogger().Debug("%s: %v", what, err)
	}
}

// prepareNoteWrite takes a Fprint-style result. Output to the terminal is best
// effort: a broken stdout must not stop provisioning half way.
func prepareNoteWrite(_ int, err error) {
	prepareLogIgnored("write output", err)
}

// newPrepareCmd returns a fresh `prepare` command with its own flag values.
func newPrepareCmd() *cobra.Command {
	opts := newPrepareOptions()

	cmd := &cobra.Command{
		Use:   prepareCmdName,
		Short: "Prepare target server with required tools",
		Long: `Provisions the target server end to end: the JS runtimes (Node and
	Corepack) and Doppler, Caddy with the Coraza WAF module, the nextdeployd control
plane (systemd unit, HMAC secret, socket permissions), plus log rotation and
fail2ban jails.

By default this runs in AGENT mode: the nextdeployd static binary is installed on
the server and provisions it from there. The target needs only a shell and curl
(or wget) — no Python interpreter — and this machine needs no Ansible. Every step
checks before it changes, so re-running converges rather than redoing work.

Pass --ansible to use the legacy playbook instead. That path requires
ansible-playbook here AND python3 on the target, because Ansible executes its
modules in Python on the managed host.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runPrepare(cmd, opts, defaultRemoteCommandDeps())
		},
	}

	flags := cmd.Flags()
	flags.BoolVar(&opts.verbose, "verbose", false, "enable verbose Ansible output (-v)")
	flags.DurationVar(&opts.timeout, "timeout", prepareDefaultTimeout, "overall timeout for the preparation")
	flags.BoolVar(&opts.streamMode, "stream", false, "stream raw Ansible output (no color filter)")
	flags.BoolVar(&opts.allowRoot, "allow-root", false,
		"allow provisioning over a root SSH login (not recommended)")
	flags.BoolVar(&opts.useAnsible, "ansible", false,
		"use the legacy Ansible playbook (requires ansible-playbook locally and python3 on the target); "+
			"the daemon's own prepare then hardens the host as on the default path")
	flags.BoolVar(&opts.agent.SkipRuntimes, "skip-runtimes", false,
		"do not install Node/Corepack (the host manages runtimes separately)")
	flags.BoolVar(&opts.agent.SkipHardening, "skip-hardening", false,
		"skip all hardening: logrotate, fail2ban, SSH hardening, firewall, automatic security updates")
	flags.BoolVar(&opts.agent.SkipFirewall, "skip-firewall", false,
		"harden the host but leave the firewall alone (e.g. it serves other ports, or the provider firewalls it)")
	flags.StringVar(&opts.serverName, "server", "",
		"prepare one server by name or host (required when more than one is configured, unless --all)")
	flags.BoolVar(&opts.allServers, "all", false, "prepare every configured server")

	registerExplain(cmd, prepareExplanation())

	return cmd
}

// rootCredentialBlocked reports whether username is a root login that
// opts does not allow, and the reason to show the user. A guided bootstrap
// that creates the deploy user itself, with consent, is tracked in TODOS.md
// under "Guided setup for root-only servers".
func rootCredentialBlocked(username string, opts *prepareOptions) (blocked bool, reason string) {
	username = strings.TrimSpace(username)
	if username == "root" && !opts.allowRoot {
		return true, prepareRootRefusal
	}

	return false, ""
}

func runPrepare(cmd *cobra.Command, opts *prepareOptions, deps remoteCommandDeps) error {
	log := prepareLogger()

	ctx, cancel := context.WithTimeout(context.Background(), opts.timeout)
	defer cancel()

	stopSignals := prepareCancelOnSignal(log, cancel)
	defer stopSignals()

	out := cmd.OutOrStdout()

	targets, err := resolveTargetServers(opts)
	if err != nil {
		log.Error("Failed to resolve target server: %v", err)

		return exitWith(1)
	}

	if opts.useAnsible {
		legacyAnsibleNotice(out)

		if opts.agent.BehindCloudflare {
			log.Warn("app.behind_cloudflare is set, but the legacy Ansible path leaves 80/443 open to " +
				"everyone and fail2ban banning in the firewall, where it never matches behind Cloudflare. " +
				"Run `nextdeploy prepare` without --ansible to lock the origin to Cloudflare.")
		}

		// The installer is not bound by the provisioning timeout or Ctrl-C
		// cancellation: it never was, and killing a package manager half way
		// can leave the machine worse off.
		err = ensureAnsible(context.WithoutCancel(ctx), out)
		if err != nil {
			log.Error("Ansible setup failed: %v", err)

			return exitWith(1)
		}
	}

	for i := range targets {
		err = prepareServer(ctx, log, out, &targets[i], opts, deps)
		if err != nil {
			return err
		}
	}

	return nil
}

// prepareCancelOnSignal cancels the run on SIGINT/SIGTERM until the returned
// stop function is called. Stopping unregisters the handler and ends the
// watcher goroutine, so a finished run leaves nothing behind.
func prepareCancelOnSignal(log *shared.Logger, cancel context.CancelFunc) (stop func()) {
	sigChan := make(chan os.Signal, 1)
	done := make(chan struct{})

	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		select {
		case <-sigChan:
			cancel()
			log.Warn("Received interrupt signal, canceling preparation...")
		case <-done:
		}
	}()

	return func() {
		signal.Stop(sigChan)
		close(done)
	}
}

// prepareServer provisions one server. Failures are logged here and returned
// as exitWith(1).
func prepareServer(
	ctx context.Context,
	log *shared.Logger,
	out io.Writer,
	serverCfg *config.ServerConfig,
	opts *prepareOptions,
	deps remoteCommandDeps,
) error {
	serverName := serverCfg.Name
	if serverName == "" {
		serverName = serverCfg.Host
	}

	if blocked, reason := rootCredentialBlocked(serverCfg.Username, opts); blocked {
		log.Error("%s", reason)

		prepareNoteWrite(fmt.Fprint(out, rootLoginSetupGuide(serverCfg)))

		return exitWith(1)
	}

	// Agent path by default: nextdeployd is a static binary, so the target needs
	// no Python and this machine needs no Ansible. The playbook remains
	// available behind --ansible until the Go path has proven parity in the
	// field, but it is no longer what a new user pays for.
	if !opts.useAnsible {
		err := runPrepareAgent(ctx, serverName, serverCfg, out, opts.agent, deps.openSSH, deps.verifyChecksums)
		if err != nil {
			log.Error("Preparation failed: %v", err)

			return exitWith(1)
		}

		prepareReportSuccess(log, out, serverName)

		if opts.agent.BehindCloudflare {
			prepareNoteWrite(palette.Warn.New().Fprint(out, cloudflareProxyReminder(serverCfg.Host, opts.agent.Domain)))
		}

		return nil
	}

	return prepareServerWithAnsible(ctx, log, out, serverName, serverCfg, opts, deps.openSSH)
}

// cloudflareProxyReminder is printed after prepare locks a server to
// Cloudflare: a hostname whose DNS record is not proxied stops answering.
func cloudflareProxyReminder(serverHost, domain string) string {
	var names string

	domain = strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(domain, "https://"), "http://"), "/")
	if domain != "" {
		twin := "www." + domain
		if apex, isWWW := strings.CutPrefix(domain, "www."); isWWW {
			twin = apex
		}

		names = " (" + domain + ", " + twin + ")"
	}

	return fmt.Sprintf("\n⚠  %s now accepts web traffic only from Cloudflare (app.behind_cloudflare).\n"+
		"   In Cloudflare DNS, set every record that points at it to Proxied (orange cloud)%s,\n"+
		"   or that hostname stops answering. The server listed any other sites it hosts above.\n",
		serverHost, names)
}

func prepareReportSuccess(log *shared.Logger, out io.Writer, serverName string) {
	prepareNoteWrite(palette.Sage.New(color.Bold).Fprintf(out, "\n✨  Server %s prepared successfully!\n", serverName))
	log.Success("Server %s prepared successfully!", serverName)
}

func prepareServerWithAnsible(
	ctx context.Context,
	log *shared.Logger,
	out io.Writer,
	serverName string,
	serverCfg *config.ServerConfig,
	opts *prepareOptions,
	openSSH func(target string) (sshDeploySession, error),
) error {
	prepareNoteWrite(palette.Amber.New().Fprintf(out, "\n Preparing server: %s (%s)\n\n", serverName, serverCfg.Host))
	log.Info("Starting Ansible-based preparation of server %s", serverName)

	tmpDir, err := os.MkdirTemp("", "nextdeploy-prepare-*")
	if err != nil {
		log.Error("Failed to create temp dir: %v", err)

		return exitWith(1)
	}

	err = prepareRunPlaybook(ctx, log, out, tmpDir, serverName, serverCfg, opts)

	prepareLogIgnored("remove temp dir", os.RemoveAll(tmpDir))

	if err != nil {
		return err
	}

	// The playbook installs packages and the daemon; the hardening (firewall,
	// SSH, fail2ban, automatic updates, ingress lockdown) is the daemon's own
	// prepare, the one source of truth the default path uses too.
	err = prepareHardenAfterPlaybook(ctx, out, serverName, opts.agent, openSSH)
	if err != nil {
		log.Error("Preparation failed: %v", err)

		return exitWith(1)
	}

	prepareReportSuccess(log, out, serverName)

	return nil
}

// prepareHardenAfterPlaybook runs `nextdeployd prepare --skip-runtimes` on the
// server the playbook just prepared.
func prepareHardenAfterPlaybook(
	ctx context.Context, out io.Writer, serverName string, opts agentOptions,
	openSSH func(target string) (sshDeploySession, error),
) error {
	prepareNoteWrite(palette.Amber.New().Fprintf(out,
		"\n Hardening %s with nextdeployd prepare (same steps as the default path)\n\n", serverName))

	srv, err := openSSH(serverName)
	if err != nil {
		return fmt.Errorf("connect to %s: %w", serverName, err)
	}
	defer func() { prepareLogIgnored("close SSH connection", srv.CloseSSHConnection()) }()

	clientKey, err := srv.Target()
	if err != nil {
		return fmt.Errorf("connect to %s: %w", serverName, err)
	}

	_, err = srv.ExecuteCommand(ctx, clientKey, hardenAfterPlaybookScript(opts), out)
	if err != nil {
		return fmt.Errorf("nextdeployd prepare on %s: %w", serverName, err)
	}

	return nil
}

// prepareRunPlaybook writes the inventory and playbook into tmpDir and runs
// it. Failures are logged here and returned as exitWith(1); the caller removes
// tmpDir either way.
func prepareRunPlaybook(
	ctx context.Context,
	log *shared.Logger,
	out io.Writer,
	tmpDir, serverName string,
	serverCfg *config.ServerConfig,
	opts *prepareOptions,
) error {
	inventoryPath, err := writeInventory(tmpDir, serverName, serverCfg)
	if err != nil {
		log.Error("Failed to write Ansible inventory: %v", err)

		return exitWith(1)
	}

	playbookPath := filepath.Join(tmpDir, "prepare.yml")

	err = os.WriteFile(playbookPath, []byte(preparePlaybookYAML), prepareFileMode)
	if err != nil {
		log.Error("Failed to write playbook: %v", err)

		return exitWith(1)
	}

	err = runAnsible(ctx, log, inventoryPath, playbookPath, out, opts)
	if err != nil {
		log.Error("Preparation failed: %v", err)

		return exitWith(1)
	}

	return nil
}

type ansibleInstallMethod struct {
	label  string
	prereq string
	bin    string
	args   []string
}

// prepareInstallMethod builds a method whose label is the command line it runs.
func prepareInstallMethod(prereq, bin string, args ...string) ansibleInstallMethod {
	return ansibleInstallMethod{
		label:  bin + " " + strings.Join(args, " "),
		prereq: prereq,
		bin:    bin,
		args:   args,
	}
}

// prepareSudoInstall installs Ansible with a system package manager via sudo.
func prepareSudoInstall(manager string) ansibleInstallMethod {
	return prepareInstallMethod(manager, prepareSudo, manager, prepareInstallVerb, "-y", prepareAnsible)
}

// preparePipInstall installs Ansible into the user's site-packages.
func preparePipInstall(pip string, extra ...string) ansibleInstallMethod {
	args := append([]string{prepareInstallVerb, prepareUserFlag}, extra...)

	return prepareInstallMethod(pip, pip, append(args, prepareAnsible)...)
}

func ansibleInstallMethods() []ansibleInstallMethod {
	methods := []ansibleInstallMethod{
		prepareInstallMethod("pipx", "pipx", prepareInstallVerb, prepareAnsible),
	}

	switch runtime.GOOS {
	case "linux":
		methods = append(methods,
			prepareSudoInstall("apt-get"),
			prepareSudoInstall("dnf"),
			prepareSudoInstall("yum"),
			preparePipInstall(preparePip3, prepareBreakSystemPackages),
			preparePipInstall(preparePip, prepareBreakSystemPackages),
		)
	case "darwin":
		methods = append(methods,
			prepareInstallMethod("brew", "brew", prepareInstallVerb, prepareAnsible),
			preparePipInstall(preparePip3),
		)
	default:
		methods = append(methods,
			preparePipInstall(preparePip3),
			preparePipInstall(preparePip),
		)
	}

	return methods
}

// prepareChooseInstaller returns the first install method whose tool is on
// PATH, or nil.
func prepareChooseInstaller() *ansibleInstallMethod {
	methods := ansibleInstallMethods()
	for i := range methods {
		_, err := exec.LookPath(methods[i].prereq)
		if err == nil {
			return &methods[i]
		}
	}

	return nil
}

// prepareConfirmInstall asks on stdin whether to install. An empty answer
// means yes.
func prepareConfirmInstall(out io.Writer) bool {
	prepareNoteWrite(fmt.Fprint(out, "   Install it now? [Y/n] "))

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Scan()

	answer := strings.TrimSpace(strings.ToLower(scanner.Text()))

	return answer == "" || answer == "y" || answer == prepareAnswerYes
}

func ensureAnsible(ctx context.Context, out io.Writer) error {
	_, err := exec.LookPath("ansible-playbook")
	if err == nil {
		return nil
	}

	bold := color.New(color.Bold)
	yellow := palette.Warn.New()
	red := palette.Error.New()
	green := palette.Sage.New()

	prepareNoteWrite(bold.Fprintln(out, "⚠  ansible-playbook not found — it is required to prepare the server."))

	chosen := prepareChooseInstaller()
	if chosen == nil {
		prepareNoteWrite(red.Fprintln(out, "Could not find pipx, apt-get, dnf, yum, pip3, or brew to install Ansible."))
		prepareNoteWrite(yellow.Fprintln(out, "Please install Ansible manually and re-run:"))
		prepareNoteWrite(yellow.Fprintln(out, "https://docs.ansible.com/ansible/latest/installation_guide/"))

		return errPrepareNoInstaller
	}

	prepareNoteWrite(yellow.Fprintf(out, "   Suggested install command: %s\n\n", chosen.label))

	if !prepareConfirmInstall(out) {
		prepareNoteWrite(red.Fprintln(out, "   Aborted. Install Ansible manually and re-run nextdeploy prepare."))

		return errPrepareInstallDeclined
	}

	prepareNoteWrite(fmt.Fprintln(out))
	prepareNoteWrite(bold.Fprintf(out, "▶  Running: %s %s\n\n", chosen.bin, strings.Join(chosen.args, " ")))

	// #nosec G204
	installCmd := exec.CommandContext(ctx, chosen.bin, chosen.args...)
	installCmd.Stdout = out
	installCmd.Stderr = out

	err = installCmd.Run()
	if err != nil {
		prepareNoteWrite(red.Fprintf(out, "\n Installation failed: %v\n", err))
		prepareNoteWrite(yellow.Fprintln(out, "   Try running the command above manually, then re-run nextdeploy prepare."))

		return fmt.Errorf("ansible installation failed: %w", err)
	}

	prepareAddLocalBinToPath()

	_, err = exec.LookPath("ansible-playbook")
	if err != nil {
		prepareNoteWrite(red.Fprintln(out, "Ansible was installed but ansible-playbook is still not in PATH."))
		prepareNoteWrite(yellow.Fprintln(out, "   Open a new terminal (or run: source ~/.bashrc) and try again."))

		return errPrepareAnsibleNotInPath
	}

	prepareNoteWrite(green.Fprintln(out, "Ansible installed successfully."))

	return nil
}

// prepareAddLocalBinToPath appends ~/.local/bin to PATH, where pip and pipx
// put ansible-playbook, so the lookup after an install can find it.
func prepareAddLocalBinToPath() {
	home, err := os.UserHomeDir()
	if err == nil {
		localBin := filepath.Join(home, ".local", "bin")
		prepareLogIgnored("extend PATH", os.Setenv("PATH", os.Getenv("PATH")+string(os.PathListSeparator)+localBin))
	}
}

// resolveTargetServers loads nextdeploy.yml and returns the servers to
// prepare. It also copies app.behind_cloudflare into opts.agent, because the
// host's firewall and fail2ban depend on it.
func resolveTargetServers(opts *prepareOptions) ([]config.ServerConfig, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, fmt.Errorf("failed to load config: %w", err)
	}

	opts.agent.BehindCloudflare = cfg.App.BehindCloudflare
	opts.agent.TrustedProxies = cfg.Ingress.Proxies()
	opts.agent.Domain = cfg.App.Domain.Name

	if strings.ToLower(cfg.ResolveTargetType("")) == targetServerless {
		return nil, errPrepareServerlessTarget
	}

	// The same rules as every other VPS command, plus --all. Several servers
	// and neither flag is refused rather than quietly preparing servers[0].
	selected, err := config.SelectServers(cfg.Servers,
		config.ServerSelection{Name: opts.serverName, All: opts.allServers})

	switch {
	case err == nil:
		return selected, nil
	case errors.Is(err, config.ErrInvalidServerConfig):
		return nil, fmt.Errorf("invalid server config: %w", err)
	case errors.Is(err, config.ErrServerChoiceRequired):
		return nil, fmt.Errorf("%w, or prepare every server with --all", err)
	default:
		return nil, fmt.Errorf("select servers: %w", err)
	}
}

func writeInventory(tmpDir, serverName string, cfg *config.ServerConfig) (string, error) {
	port := cfg.Port
	if port == 0 {
		port = prepareDefaultSSHPort
	}

	var builder strings.Builder
	builder.WriteString("[" + prepareInventoryGroup + "]\n")

	// ansible_python_interpreter=auto_silent makes Ansible DISCOVER the target's
	// Python at runtime instead of assuming a hard-coded /usr/bin/python3.
	// Without it a host whose python3 lives elsewhere (or is a different minor
	// than the control node's) fails the run with an interpreter error or a
	// deprecation warning that looks like one — a version mismatch between two
	// machines that has nothing to do with the deploy.
	line := fmt.Sprintf("%s ansible_host=%s ansible_port=%d ansible_user=%s ansible_python_interpreter=auto_silent",
		serverName, cfg.Host, port, cfg.Username)

	switch {
	case cfg.KeyPath != "":
		line += " ansible_ssh_private_key_file=" + cfg.KeyPath

	case cfg.SSHKey != "":
		keyFile := filepath.Join(tmpDir, "id_ansible")

		err := os.WriteFile(keyFile, []byte(cfg.SSHKey), prepareFileMode)
		if err != nil {
			return "", fmt.Errorf("failed to write inline SSH key: %w", err)
		}

		line += " ansible_ssh_private_key_file=" + keyFile

	case cfg.Password != "":
		line += " ansible_ssh_pass=" + cfg.Password

	default:
		// No credential in the config: Ansible falls back to the SSH agent and
		// the default keys.
	}

	builder.WriteString(line)
	builder.WriteString("\n")

	inventoryPath := filepath.Join(tmpDir, "inventory.ini")

	err := os.WriteFile(inventoryPath, []byte(builder.String()), prepareFileMode)
	if err != nil {
		return inventoryPath, fmt.Errorf("write inventory: %w", err)
	}

	return inventoryPath, nil
}

func runAnsible(
	ctx context.Context, log *shared.Logger, inventoryPath, playbookPath string, out io.Writer, opts *prepareOptions,
) error {
	// Host keys are checked: accept-new trusts a server's key on first
	// contact and refuses a changed one. ANSIBLE_HOST_KEY_CHECKING=False must
	// not be set, because Ansible then passes StrictHostKeyChecking=no ahead of
	// these args and ssh keeps the first value.
	sshArgs := "-o StrictHostKeyChecking=accept-new -o ControlMaster=auto -o ControlPersist=30m -o Compression=yes"

	args := []string{
		"-i", inventoryPath,
		playbookPath,
		"--ssh-extra-args=" + sshArgs,
	}

	// A released CLI installs its own daemon version, as the agent path does.
	if releaseVersionPattern.MatchString(shared.Version) {
		args = append(args, "--extra-vars", "nextdeploy_daemon_tag=v"+strings.TrimPrefix(shared.Version, "v"))
	}

	if opts.verbose {
		args = append(args, "-v")
	}

	env := append(os.Environ(),
		"ANSIBLE_FORCE_COLOR=1",
		"ANSIBLE_PIPELINING=True",
	)

	// #nosec G204
	playbookCmd := exec.CommandContext(ctx, "ansible-playbook", args...)
	playbookCmd.Stdout = out
	playbookCmd.Stderr = out
	playbookCmd.Env = env

	log.Debug("Running: ansible-playbook %s", strings.Join(args, " "))

	err := playbookCmd.Run()
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("preparation timed out or was canceled: %w", ctx.Err())
		}

		return fmt.Errorf("ansible-playbook exited with error: %w", err)
	}

	return nil
}

func CreateAppDirectory(ctx context.Context, serverName string, cfg *config.ServerConfig, out io.Writer) error {
	const appDir = "/opt/nextjs-app"

	_, err := exec.LookPath(prepareAnsible)
	if err != nil {
		return fmt.Errorf("ansible not found in PATH: %w", err)
	}

	tmpDir, err := os.MkdirTemp("", "nextdeploy-mkdir-*")
	if err != nil {
		return fmt.Errorf("failed to create temp dir: %w", err)
	}

	defer func() { prepareLogIgnored("remove temp dir", os.RemoveAll(tmpDir)) }()

	inventoryPath, err := writeInventory(tmpDir, serverName, cfg)
	if err != nil {
		return fmt.Errorf("failed to write inventory: %w", err)
	}

	args := []string{
		"-i", inventoryPath,
		prepareInventoryGroup,
		"-m", "ansible.builtin.file",
		"-a", fmt.Sprintf("path=%s state=directory owner={{ ansible_user_id }} mode=0750", appDir),
		"--become",
		"--ssh-extra-args=-o StrictHostKeyChecking=accept-new",
	}

	env := append(os.Environ(), "ANSIBLE_FORCE_COLOR=1")
	// #nosec G204
	adhocCmd := exec.CommandContext(ctx, prepareAnsible, args...)
	adhocCmd.Stdout = out
	adhocCmd.Stderr = out
	adhocCmd.Env = env

	err = adhocCmd.Run()
	if err != nil {
		return fmt.Errorf("failed to create application directory %s: %w", appDir, err)
	}

	prepareLogger().Success("Application directory ready at %s", appDir)

	return nil
}
