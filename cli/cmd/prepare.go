package cmd

import (
	"bufio"
	"context"
	_ "embed"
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

	"github.com/aynaash/nextdeploy/shared"
	"github.com/aynaash/nextdeploy/shared/config"

	"github.com/aynaash/nextdeploy/shared/palette"
	"github.com/fatih/color"
	"github.com/spf13/cobra"
)

var preparePlaybookYAML string

var (
	PrepLogs   = shared.PackageLogger("prepare", "🔧 PREPARE")
	verbose    bool
	timeout    time.Duration
	streamMode bool
)

var prepareCmd = &cobra.Command{
	Use:   "prepare",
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
	Run: runPrepare,
}

var (
	prepareAllowRoot     bool
	prepareUseAnsible    bool
	prepareSkipRuntimes  bool
	prepareSkipHardening bool
	prepareSkipFirewall  bool
	prepareAllServers    bool
	prepareServerName    string
)

func rootCredentialBlocked(username string, allowRoot bool) (bool, string) {
	username = strings.TrimSpace(username)
	if username == "root" && !allowRoot {
		return true, "refusing to provision over the 'root' SSH login. Set up a sudo-capable " +
			"user with the steps below, or pass --allow-root to override."
	}
	// TODO(aynaash): replace the printed guide (rootLoginSetupGuide) with a
	// guided bootstrap that creates the deploy user itself, with consent.
	// See "Guided setup for root-only servers" in TODOS.md.
	return false, ""
}

func init() {
	prepareCmd.Flags().BoolVar(&verbose, "verbose", false, "enable verbose Ansible output (-v)")
	prepareCmd.Flags().DurationVar(&timeout, "timeout", 10*time.Minute, "overall timeout for the preparation")
	prepareCmd.Flags().BoolVar(&streamMode, "stream", false, "stream raw Ansible output (no colour filter)")
	prepareCmd.Flags().BoolVar(&prepareAllowRoot, "allow-root", false, "allow provisioning over a root SSH login (not recommended)")
	prepareCmd.Flags().BoolVar(&prepareUseAnsible, "ansible", false, "use the legacy Ansible playbook (requires ansible-playbook locally and python3 on the target)")
	prepareCmd.Flags().BoolVar(&prepareSkipRuntimes, "skip-runtimes", false, "do not install Node/Corepack (the host manages runtimes separately)")
	prepareCmd.Flags().BoolVar(&prepareSkipHardening, "skip-hardening", false, "skip all hardening: logrotate, fail2ban, SSH hardening, firewall, automatic security updates")
	prepareCmd.Flags().BoolVar(&prepareSkipFirewall, "skip-firewall", false, "harden the host but leave the firewall alone (e.g. it serves other ports, or the provider firewalls it)")
	prepareCmd.Flags().StringVar(&prepareServerName, "server", "", "prepare a specific server by name; defaults to the first configured server")
	prepareCmd.Flags().BoolVar(&prepareAllServers, "all", false, "prepare every configured server")
	rootCmd.AddCommand(prepareCmd)
}

func runPrepare(cmd *cobra.Command, args []string) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigChan
		cancel()
		PrepLogs.Warn("Received interrupt signal, cancelling preparation...")
	}()

	out := cmd.OutOrStdout()

	targets, err := resolveTargetServers()
	if err != nil {
		PrepLogs.Error("Failed to resolve target server: %v", err)
		os.Exit(1)
	}

	if prepareUseAnsible {
		legacyAnsibleNotice(out)
		if err := ensureAnsible(out); err != nil {
			PrepLogs.Error("Ansible setup failed: %v", err)
			os.Exit(1)
		}
	}

	for _, serverCfg := range targets {
		serverName := serverCfg.Name
		if serverName == "" {
			serverName = serverCfg.Host
		}

		if blocked, reason := rootCredentialBlocked(serverCfg.Username, prepareAllowRoot); blocked {
			PrepLogs.Error("%s", reason)
			_, _ = fmt.Fprint(out, rootLoginSetupGuide(&serverCfg))
			os.Exit(1)
		}

		// Agent path by default: nextdeployd is a static binary, so the target needs
		// no Python and this machine needs no Ansible. The playbook remains
		// available behind --ansible until the Go path has proven parity in the
		// field, but it is no longer what a new user pays for.
		if !prepareUseAnsible {
			if err := runPrepareAgent(ctx, serverName, serverCfg, out, agentOptions{
				SkipRuntimes:  prepareSkipRuntimes,
				SkipHardening: prepareSkipHardening,
				SkipFirewall:  prepareSkipFirewall,
			}); err != nil {
				PrepLogs.Error("Preparation failed: %v", err)
				os.Exit(1)
			}
			_, _ = palette.Sage.New(color.Bold).Fprintf(out, "\n✨  Server %s prepared successfully!\n", serverName)
			PrepLogs.Success("Server %s prepared successfully!", serverName)
			continue
		}

		_, _ = palette.Amber.New().Fprintf(out, "\n Preparing server: %s (%s)\n\n", serverName, serverCfg.Host)
		PrepLogs.Info("Starting Ansible-based preparation of server %s", serverName)

		tmpDir, err := os.MkdirTemp("", "nextdeploy-prepare-*")
		if err != nil {
			PrepLogs.Error("Failed to create temp dir: %v", err)
			os.Exit(1)
		}

		inventoryPath, err := writeInventory(tmpDir, serverName, serverCfg)
		if err != nil {
			PrepLogs.Error("Failed to write Ansible inventory: %v", err)
			os.RemoveAll(tmpDir)
			os.Exit(1)
		}

		playbookPath := filepath.Join(tmpDir, "prepare.yml")
		if err := os.WriteFile(playbookPath, []byte(preparePlaybookYAML), 0o600); err != nil {
			PrepLogs.Error("Failed to write playbook: %v", err)
			os.RemoveAll(tmpDir)
			os.Exit(1)
		}

		if err := runAnsible(ctx, inventoryPath, playbookPath, out, verbose); err != nil {
			PrepLogs.Error("Preparation failed: %v", err)
			os.RemoveAll(tmpDir)
			os.Exit(1)
		}
		os.RemoveAll(tmpDir)

		_, _ = palette.Sage.New(color.Bold).Fprintf(out, "\n✨  Server %s prepared successfully!\n", serverName)
		PrepLogs.Success("Server %s prepared successfully!", serverName)
	}
}

type ansibleInstallMethod struct {
	label  string
	prereq string
	bin    string
	args   []string
}

func ansibleInstallMethods() []ansibleInstallMethod {
	methods := []ansibleInstallMethod{
		{"pipx install ansible", "pipx", "pipx", []string{"install", "ansible"}},
	}

	switch runtime.GOOS {
	case "linux":
		methods = append(methods,
			ansibleInstallMethod{"sudo apt-get install -y ansible", "apt-get", "sudo", []string{"apt-get", "install", "-y", "ansible"}},
			ansibleInstallMethod{"sudo dnf install -y ansible", "dnf", "sudo", []string{"dnf", "install", "-y", "ansible"}},
			ansibleInstallMethod{"sudo yum install -y ansible", "yum", "sudo", []string{"yum", "install", "-y", "ansible"}},
			ansibleInstallMethod{"pip3 install --user --break-system-packages ansible", "pip3", "pip3", []string{"install", "--user", "--break-system-packages", "ansible"}},
			ansibleInstallMethod{"pip install --user --break-system-packages ansible", "pip", "pip", []string{"install", "--user", "--break-system-packages", "ansible"}},
		)
	case "darwin":
		methods = append(methods,
			ansibleInstallMethod{"brew install ansible", "brew", "brew", []string{"install", "ansible"}},
			ansibleInstallMethod{"pip3 install --user ansible", "pip3", "pip3", []string{"install", "--user", "ansible"}},
		)
	default:
		methods = append(methods,
			ansibleInstallMethod{"pip3 install --user ansible", "pip3", "pip3", []string{"install", "--user", "ansible"}},
			ansibleInstallMethod{"pip install --user ansible", "pip", "pip", []string{"install", "--user", "ansible"}},
		)
	}

	return methods
}

func ensureAnsible(out io.Writer) error {
	if _, err := exec.LookPath("ansible-playbook"); err == nil {
		return nil
	}

	bold := color.New(color.Bold)
	yellow := palette.Warn.New()
	red := palette.Error.New()
	green := palette.Sage.New()

	_, _ = bold.Fprintln(out, "⚠  ansible-playbook not found — it is required to prepare the server.")

	var chosen *ansibleInstallMethod
	for _, m := range ansibleInstallMethods() {
		if _, err := exec.LookPath(m.prereq); err == nil {
			chosen = &m
			break
		}
	}

	if chosen == nil {
		_, _ = red.Fprintln(out, "Could not find pipx, apt-get, dnf, yum, pip3, or brew to install Ansible.")
		_, _ = yellow.Fprintln(out, "Please install Ansible manually and re-run:")
		_, _ = yellow.Fprintln(out, "https://docs.ansible.com/ansible/latest/installation_guide/")
		return fmt.Errorf("no suitable Ansible installer found")
	}

	_, _ = yellow.Fprintf(out, "   Suggested install command: %s\n\n", chosen.label)

	fmt.Fprint(out, "   Install it now? [Y/n] ")
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Scan()
	answer := strings.TrimSpace(strings.ToLower(scanner.Text()))
	if answer != "" && answer != "y" && answer != "yes" {
		_, _ = red.Fprintln(out, "   Aborted. Install Ansible manually and re-run nextdeploy prepare.")
		return fmt.Errorf("user declined Ansible installation")
	}

	fmt.Fprintln(out)
	_, _ = bold.Fprintf(out, "▶  Running: %s %s\n\n", chosen.bin, strings.Join(chosen.args, " "))

	// #nosec G204
	installCmd := exec.Command(chosen.bin, chosen.args...)
	installCmd.Stdout = out
	installCmd.Stderr = out
	if err := installCmd.Run(); err != nil {
		_, _ = red.Fprintf(out, "\n Installation failed: %v\n", err)
		_, _ = yellow.Fprintln(out, "   Try running the command above manually, then re-run nextdeploy prepare.")
		return fmt.Errorf("ansible installation failed: %w", err)
	}

	if home, err := os.UserHomeDir(); err == nil {
		localBin := filepath.Join(home, ".local", "bin")
		_ = os.Setenv("PATH", os.Getenv("PATH")+string(os.PathListSeparator)+localBin)
	}

	if _, err := exec.LookPath("ansible-playbook"); err != nil {
		_, _ = red.Fprintln(out, "Ansible was installed but ansible-playbook is still not in PATH.")
		_, _ = yellow.Fprintln(out, "   Open a new terminal (or run: source ~/.bashrc) and try again.")
		return fmt.Errorf("ansible-playbook not in PATH after install")
	}

	_, _ = green.Fprintln(out, "Ansible installed successfully.")
	return nil
}

func resolveTargetServers() ([]config.ServerConfig, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, fmt.Errorf("failed to load config: %w", err)
	}
	if strings.ToLower(cfg.ResolveTargetType("")) == "serverless" {
		return nil, fmt.Errorf("target is serverless (no VPS servers to prepare). For serverless infrastructure, use 'nextdeploy plan' and 'nextdeploy apply'")
	}
	if len(cfg.Servers) == 0 {
		return nil, fmt.Errorf("no servers configured in nextdeploy.yml")
	}
	if prepareAllServers && prepareServerName != "" {
		return nil, fmt.Errorf("cannot combine --all with --server; choose one target or all targets")
	}

	var selected []config.ServerConfig
	switch {
	case prepareAllServers:
		selected = cfg.Servers
	case prepareServerName != "":
		for _, serverCfg := range cfg.Servers {
			if strings.EqualFold(strings.TrimSpace(serverCfg.Name), strings.TrimSpace(prepareServerName)) ||
				strings.EqualFold(strings.TrimSpace(serverCfg.Host), strings.TrimSpace(prepareServerName)) {
				selected = []config.ServerConfig{serverCfg}
				break
			}
		}
		if len(selected) == 0 {
			return nil, fmt.Errorf("server %q not found in nextdeploy.yml", prepareServerName)
		}
	default:
		selected = []config.ServerConfig{cfg.Servers[0]}
	}

	if err := config.ValidateServers(selected); err != nil {
		return nil, err
	}
	return selected, nil
}

func writeInventory(tmpDir, serverName string, cfg config.ServerConfig) (string, error) {
	port := cfg.Port
	if port == 0 {
		port = 22
	}

	var sb strings.Builder
	sb.WriteString("[target]\n")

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
		line += fmt.Sprintf(" ansible_ssh_private_key_file=%s", cfg.KeyPath)

	case cfg.SSHKey != "":
		keyFile := filepath.Join(tmpDir, "id_ansible")
		if err := os.WriteFile(keyFile, []byte(cfg.SSHKey), 0o600); err != nil {
			return "", fmt.Errorf("failed to write inline SSH key: %w", err)
		}
		line += fmt.Sprintf(" ansible_ssh_private_key_file=%s", keyFile)

	case cfg.Password != "":
		line += fmt.Sprintf(" ansible_ssh_pass=%s", cfg.Password)
	}

	sb.WriteString(line)
	sb.WriteString("\n")

	inventoryPath := filepath.Join(tmpDir, "inventory.ini")
	return inventoryPath, os.WriteFile(inventoryPath, []byte(sb.String()), 0o600)
}

func runAnsible(ctx context.Context, inventoryPath, playbookPath string, out io.Writer, verbose bool) error {
	sshArgs := "-o StrictHostKeyChecking=accept-new -o ControlMaster=auto -o ControlPersist=30m -o Compression=yes"

	args := []string{
		"-i", inventoryPath,
		playbookPath,
		fmt.Sprintf("--ssh-extra-args=%s", sshArgs),
	}

	if verbose {
		args = append(args, "-v")
	}

	env := append(os.Environ(),
		"ANSIBLE_FORCE_COLOR=1",
		"ANSIBLE_PIPELINING=True",
		"ANSIBLE_HOST_KEY_CHECKING=False",
	)

	// #nosec G204
	ap := exec.CommandContext(ctx, "ansible-playbook", args...)
	ap.Stdout = out
	ap.Stderr = out
	ap.Env = env

	PrepLogs.Debug("Running: ansible-playbook %s", strings.Join(args, " "))

	if err := ap.Run(); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("preparation timed out or was cancelled: %w", ctx.Err())
		}
		return fmt.Errorf("ansible-playbook exited with error: %w", err)
	}

	return nil
}

func CreateAppDirectory(ctx context.Context, serverName string, cfg config.ServerConfig, out io.Writer) error {
	const appDir = "/opt/nextjs-app"

	if _, err := exec.LookPath("ansible"); err != nil {
		return fmt.Errorf("ansible not found in PATH: %w", err)
	}

	tmpDir, err := os.MkdirTemp("", "nextdeploy-mkdir-*")
	if err != nil {
		return fmt.Errorf("failed to create temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	inventoryPath, err := writeInventory(tmpDir, serverName, cfg)
	if err != nil {
		return fmt.Errorf("failed to write inventory: %w", err)
	}

	args := []string{
		"-i", inventoryPath,
		"target",
		"-m", "ansible.builtin.file",
		"-a", fmt.Sprintf("path=%s state=directory owner={{ ansible_user_id }} mode=0750", appDir),
		"--become",
		"--ssh-extra-args=-o StrictHostKeyChecking=accept-new",
	}

	env := append(os.Environ(), "ANSIBLE_FORCE_COLOR=1")
	// #nosec G204
	ap := exec.CommandContext(ctx, "ansible", args...)
	ap.Stdout = out
	ap.Stderr = out
	ap.Env = env

	if err := ap.Run(); err != nil {
		return fmt.Errorf("failed to create application directory %s: %w", appDir, err)
	}

	PrepLogs.Success("Application directory ready at %s", appDir)
	return nil
}
