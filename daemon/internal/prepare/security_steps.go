package prepare

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Host security: SSH hardening, a default-deny firewall, and automatic
// security updates. Every step here can cut the operator off from their own
// server if done carelessly, so each one is written lockout-first:
//
//   - SSH password login is only turned off when the account running prepare
//     already has an authorized key (that's how `nextdeploy` itself logs in).
//   - The firewall is only enabled once the SSH port(s) sshd actually listens
//     on are known and allowed — never a guessed 22.
//   - sshd config is validated with `sshd -t` before reload, and removed again
//     if it doesn't validate. A reload keeps existing sessions alive.

const (
	SSHHardeningPath  = "/etc/ssh/sshd_config.d/10-nextdeploy-hardening.conf"
	AutoUpgradesPath  = "/etc/apt/apt.conf.d/20auto-upgrades"
	DnfAutomaticConf  = "/etc/dnf/automatic.conf"
	SecurityStateDir  = "/var/lib/nextdeploy/security"
	SecurityBaseline  = SecurityStateDir + "/baseline.json"
	sshdIncludeRegexp = `^[[:space:]]*Include[[:space:]]+/etc/ssh/sshd_config\.d/\*\.conf`
)

const (
	// rootUser is the superuser account name.
	rootUser = "root"
	// sshdDropInDir is where the hardening drop-in goes.
	sshdDropInDir = "/etc/ssh/sshd_config.d"
	// httpPort / httpsPort are the web ports the firewall must keep open.
	httpPort  = 80
	httpsPort = 443
	// maxPort is the largest valid TCP port.
	maxPort = 65535
	// passwdHomeField is the home-directory column in a getent passwd line.
	passwdHomeField = 5
)

var (
	errSSHDNotFound     = errors.New("sshd not found — can't tell which port SSH uses")
	errNoSSHPort        = errors.New("sshd -T reported no port")
	errSSHDNotInstalled = errors.New("sshd not installed — nothing to harden")
	errNoSSHDInclude    = errors.New("/etc/ssh/sshd_config doesn't include sshd_config.d/*.conf — " +
		"not editing the main file; add `Include /etc/ssh/sshd_config.d/*.conf` at its top and re-run")
	errSSHDRejected         = errors.New("sshd rejected the hardened config")
	errPasswordLoginStaysOn = errors.New("applied, but password login stays ON")
	errAutoUpdates          = errors.New("automatic updates not supported")
	errNoFirewall           = errors.New("no supported firewall")
)

// sshFacts is what the SSH step needs to know to avoid a lockout.
type sshFacts struct {
	connectingUser string // SUDO_USER, or root when prepare runs as root directly.
	connectingKeys bool   // that user has a non-empty authorized_keys.
	rootKeys       bool   // root has a non-empty authorized_keys.
	includeDropIns bool   // sshd_config includes sshd_config.d/*.conf.
	sshdAvailable  bool
}

// desiredSSHHardening returns the drop-in content, or "" when nothing can be
// changed safely. The file is named 10-… so it wins over cloud images' own
// 50-cloud-init.conf (sshd keeps the FIRST value it reads for a keyword).
func desiredSSHHardening(facts sshFacts) string {
	if !facts.sshdAvailable || !facts.includeDropIns {
		return ""
	}

	var conf strings.Builder
	conf.WriteString("# Managed by nextdeployd prepare. Remove this file to undo.\n")

	if facts.connectingKeys {
		conf.WriteString("PasswordAuthentication no\n")
		conf.WriteString("KbdInteractiveAuthentication no\n")
	} else {
		conf.WriteString("# PasswordAuthentication left as-is: " + facts.connectingUser +
			" has no authorized SSH key yet, so turning passwords off would lock you out.\n")
	}
	// Keys-only root is safe unless root itself is how the operator gets in
	// with a password.
	if facts.connectingUser != rootUser || facts.rootKeys {
		conf.WriteString("PermitRootLogin prohibit-password\n")
	}

	conf.WriteString("PermitEmptyPasswords no\n")
	conf.WriteString("MaxAuthTries 4\n")
	conf.WriteString("LoginGraceTime 30\n")
	conf.WriteString("X11Forwarding no\n")

	return conf.String()
}

func gatherSSHFacts(host Host) sshFacts {
	facts := sshFacts{
		connectingUser: rootUser,
		connectingKeys: false,
		rootKeys:       false,
		includeDropIns: false,
		sshdAvailable:  false,
	}
	if _, ok := host.LookPath("sshd"); !ok {
		return facts
	}

	facts.sshdAvailable = true

	_, err := host.RunShell("grep -Eqi '" + sshdIncludeRegexp + "' /etc/ssh/sshd_config")
	facts.includeDropIns = err == nil
	facts.connectingUser = sudoUser(host)

	facts.rootKeys = hasAuthorizedKeys(host, rootUser)
	if facts.connectingUser == rootUser {
		facts.connectingKeys = facts.rootKeys
	} else {
		facts.connectingKeys = hasAuthorizedKeys(host, facts.connectingUser)
	}

	return facts
}

// sudoUser is the account that ran `sudo nextdeployd prepare`, or root when
// prepare runs as root directly (or SUDO_USER can't be read).
func sudoUser(host Host) string {
	out, err := host.RunShell(`printf %s "${SUDO_USER:-}"`)
	if err != nil {
		return rootUser
	}

	name := strings.TrimSpace(out)
	if name == "" {
		return rootUser
	}

	return name
}

// hasAuthorizedKeys reports whether user has at least one key line.
func hasAuthorizedKeys(host Host, user string) bool {
	out, err := host.Run("getent", "passwd", user)
	if err != nil {
		return false
	}

	fields := strings.Split(strings.TrimSpace(out), ":")
	if len(fields) <= passwdHomeField || fields[passwdHomeField] == "" {
		return false
	}

	data, err := host.ReadFile(fields[passwdHomeField] + "/.ssh/authorized_keys")
	if err != nil {
		return false
	}

	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			return true
		}
	}

	return false
}

// parseSSHPorts reads `sshd -T` output.
func parseSSHPorts(sshdT string) []int {
	var ports []int

	for line := range strings.SplitSeq(sshdT, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 || !strings.EqualFold(fields[0], "port") {
			continue
		}

		port, err := strconv.Atoi(fields[1])
		if err == nil && port > 0 && port <= maxPort && !slices.Contains(ports, port) {
			ports = append(ports, port)
		}
	}

	return ports
}

func sshPorts(host Host) ([]int, error) {
	if _, ok := host.LookPath("sshd"); !ok {
		return nil, errSSHDNotFound
	}

	out, err := host.Run("sshd", "-T")
	if err != nil {
		return nil, fmt.Errorf("sshd -T failed: %w", err)
	}

	ports := parseSSHPorts(out)
	if len(ports) == 0 {
		return nil, errNoSSHPort
	}

	return ports, nil
}

// ufwSatisfied reports whether `ufw status` shows an active firewall that
// already admits SSH and web traffic.
func ufwSatisfied(status string, ports []int) bool {
	if !strings.Contains(status, "Status: active") {
		return false
	}

	for _, port := range append(slices.Clone(ports), httpPort, httpsPort) {
		if !strings.Contains(status, fmt.Sprintf("%d/tcp", port)) {
			return false
		}
	}

	return true
}

func firewalldSatisfied(ports, services string, sshPorts []int) bool {
	serviceList := strings.Fields(services)
	for _, svc := range []string{"http", "https"} {
		if !slices.Contains(serviceList, svc) {
			return false
		}
	}

	for _, port := range sshPorts {
		if port == 22 && slices.Contains(serviceList, "ssh") {
			continue
		}

		if !slices.Contains(strings.Fields(ports), fmt.Sprintf("%d/tcp", port)) {
			return false
		}
	}

	return true
}

const autoUpgrades = `// Managed by nextdeployd prepare: refresh package lists and install
// SECURITY updates daily (the origins in 50unattended-upgrades are
// security-only by default). No automatic reboots.
APT::Periodic::Update-Package-Lists "1";
APT::Periodic::Unattended-Upgrade "1";
`

// dnfAutomaticSed switches dnf-automatic to applying security updates. Split
// across literals only for the line limit; the sed program is unchanged.
const dnfAutomaticSed = `sed -i -E ` +
	`'s/^#?[[:space:]]*upgrade_type[[:space:]]*=.*/upgrade_type = security/; ` +
	`s/^#?[[:space:]]*apply_updates[[:space:]]*=.*/apply_updates = yes/' ` + DnfAutomaticConf

// securitySteps hardens SSH and turns on automatic security updates. The
// firewall is a separate step (firewallStep) so it can be skipped on its own.
func securitySteps(manager PackageManager) []Step {
	return []Step{sshHardeningStep(), autoUpdatesStep(manager)}
}

func sshHardeningStep() Step {
	return Step{
		Name: "Harden SSH (keys only, no root password login)",
		Done: sshHardened,
		Apply: func(host Host) error {
			return applySSHHardening(host, gatherSSHFacts(host))
		},
		Optional: true,
	}
}

// sshHardened reports whether the drop-in is already exactly what the host's
// facts call for.
func sshHardened(host Host) bool {
	want := desiredSSHHardening(gatherSSHFacts(host))
	if want == "" {
		return false // let Apply explain why it can't.
	}

	return fileHasContent(host, SSHHardeningPath, want)
}

// applySSHHardening writes the drop-in, validates it with `sshd -t` (removing
// it again if sshd rejects it), and reloads sshd.
func applySSHHardening(host Host, facts sshFacts) error {
	if !facts.sshdAvailable {
		return errSSHDNotInstalled
	}

	if !facts.includeDropIns {
		return errNoSSHDInclude
	}

	err := mkdirAll(host, sshdDropInDir, publicDirPerm)
	if err != nil {
		return err
	}

	err = writeFile(host, SSHHardeningPath, desiredSSHHardening(facts), configFilePerm)
	if err != nil {
		return err
	}

	err = validateSSHDConfig(host)
	if err != nil {
		return err
	}
	// try-reload-or-restart is a no-op for an inactive unit (socket
	// activation on Ubuntu 24.04 reads config per connection anyway).
	// Existing sessions survive either way.
	err = runScript(host, "reload sshd",
		"for u in ssh sshd; do systemctl try-reload-or-restart $u.service 2>/dev/null; done; true")
	if err != nil {
		return err
	}

	if !facts.connectingKeys {
		return fmt.Errorf("%w: %s has no authorized SSH key. Add one (ssh-copy-id) and re-run prepare",
			errPasswordLoginStaysOn, facts.connectingUser)
	}

	return nil
}

// validateSSHDConfig runs `sshd -t`. If sshd rejects the config the drop-in is
// removed, because an invalid file left behind makes the next sshd restart
// fail — the lockout this file exists to prevent. If the removal fails too,
// the error says so rather than claiming the change was reverted.
func validateSSHDConfig(host Host) error {
	out, err := host.Run("sshd", "-t")
	if err == nil {
		return nil
	}

	_, rmErr := host.Run("rm", "-f", SSHHardeningPath)
	if rmErr != nil {
		return fmt.Errorf("%w and removing it FAILED — delete %s by hand before restarting sshd: %w %s (%w)",
			errSSHDRejected, SSHHardeningPath, err, strings.TrimSpace(out), rmErr)
	}

	return fmt.Errorf("%w, reverted: %w %s", errSSHDRejected, err, strings.TrimSpace(out))
}

func autoUpdatesStep(manager PackageManager) Step {
	return Step{
		Name:  "Install automatic security updates",
		Done:  func(host Host) bool { return autoUpdatesEnabled(host, manager) },
		Apply: func(host Host) error { return enableAutoUpdates(host, manager) },
		// Optional: a host without automatic updates still serves traffic.
		Optional: true,
	}
}

// enableAutoUpdates installs and configures the package manager's automatic
// security updater.
func enableAutoUpdates(host Host, manager PackageManager) error {
	switch manager {
	case PkgApt:
		if _, ok := host.LookPath("unattended-upgrade"); !ok {
			err := runScript(host, "install unattended-upgrades",
				"DEBIAN_FRONTEND=noninteractive apt-get install -y unattended-upgrades")
			if err != nil {
				return err
			}
		}

		return writeFile(host, AutoUpgradesPath, autoUpgrades, configFilePerm)
	case PkgDnf:
		err := runScript(host, "install dnf-automatic",
			"rpm -q dnf-automatic >/dev/null 2>&1 || dnf install -y dnf-automatic")
		if err != nil {
			return err
		}

		err = runScript(host, "configure dnf-automatic", dnfAutomaticSed)
		if err != nil {
			return err
		}

		return runCmd(host, "enable dnf-automatic", "systemctl", "enable", "--now", "dnf-automatic.timer")
	case PkgYum, PkgUnknown:
		return fmt.Errorf("%w for package manager %q — enable them by hand", errAutoUpdates, manager)
	default:
		return fmt.Errorf("%w for unrecognized package manager %q — enable them by hand", errAutoUpdates, manager)
	}
}

// autoUpdatesEnabled reports whether automatic security updates are already
// configured. Only apt and dnf have an updater prepare manages; on anything
// else this is false and Apply explains why.
func autoUpdatesEnabled(host Host, manager PackageManager) bool {
	if manager == PkgApt {
		_, hasBin := host.LookPath("unattended-upgrade")

		return fileHasContent(host, AutoUpgradesPath, autoUpgrades) && hasBin
	}

	if manager == PkgDnf {
		return dnfAutomaticEnabled(host)
	}

	return false
}

// dnfAutomaticEnabled reports whether dnf-automatic applies security updates
// and its timer is enabled.
func dnfAutomaticEnabled(host Host) bool {
	conf, err := host.ReadFile(DnfAutomaticConf)
	if err != nil {
		return false
	}

	text := string(conf)
	if !strings.Contains(text, "upgrade_type = security") || !strings.Contains(text, "apply_updates = yes") {
		return false
	}

	_, err = host.Run("systemctl", "is-enabled", "--quiet", "dnf-automatic.timer")

	return err == nil
}

// firewallStep allows SSH (on the port(s) sshd really uses), 80/tcp, 443/tcp
// and 443/udp (HTTP/3), and denies everything else inbound. Rules are added
// BEFORE the firewall is switched on, so there is no window in which SSH is
// blocked. This also closes the app's Node port, which otherwise listens on
// every interface and lets anyone bypass Caddy and the WAF.
func firewallStep(manager PackageManager) Step {
	return Step{
		Name:     "Enable firewall (allow SSH, 80, 443; deny other inbound)",
		Done:     func(host Host) bool { return firewallEnabled(host, manager) },
		Apply:    func(host Host) error { return enableFirewall(host, manager) },
		Optional: true,
	}
}

// firewallEnabled reports whether the firewall is on and already admits SSH
// and web traffic.
func firewallEnabled(host Host, manager PackageManager) bool {
	ports, err := sshPorts(host)
	if err != nil {
		return false
	}

	if manager == PkgApt {
		out, statusErr := host.Run("ufw", "status")

		return statusErr == nil && ufwSatisfied(out, ports)
	}

	if manager == PkgDnf || manager == PkgYum {
		return firewalldEnabled(host, ports)
	}

	return false
}

// firewalldEnabled is firewallEnabled for firewalld. Any query that fails
// counts as "not satisfied", so Apply runs; its rules are idempotent.
func firewalldEnabled(host Host, sshPorts []int) bool {
	_, err := host.Run("firewall-cmd", "--state")
	if err != nil {
		return false
	}

	ports, err := host.Run("firewall-cmd", "--list-ports")
	if err != nil {
		return false
	}

	services, err := host.Run("firewall-cmd", "--list-services")
	if err != nil {
		return false
	}

	return firewalldSatisfied(ports, services, sshPorts)
}

// enableFirewall installs and enables the package manager's firewall with
// SSH and web traffic allowed.
func enableFirewall(host Host, manager PackageManager) error {
	ports, err := sshPorts(host)
	if err != nil {
		return fmt.Errorf("not enabling the firewall (it could lock you out): %w", err)
	}

	switch manager {
	case PkgApt:
		return enableUFW(host, ports)
	case PkgDnf, PkgYum:
		return enableFirewalld(host, manager, ports)
	case PkgUnknown:
		return fmt.Errorf("%w for package manager %q", errNoFirewall, manager)
	default:
		return fmt.Errorf("%w for unrecognized package manager %q", errNoFirewall, manager)
	}
}

func enableUFW(host Host, ports []int) error {
	if _, ok := host.LookPath("ufw"); !ok {
		err := runScript(host, "install ufw", "DEBIAN_FRONTEND=noninteractive apt-get install -y ufw")
		if err != nil {
			return err
		}
	}

	return runScript(host, "enable ufw", ufwScript(ports))
}

// ufwScript allows SSH and web traffic, then switches ufw on.
func ufwScript(ports []int) string {
	var script strings.Builder
	script.WriteString("set -e\n")

	for _, port := range ports {
		fmt.Fprintf(&script, "ufw allow %d/tcp comment 'ssh (nextdeploy)'\n", port)
	}

	script.WriteString("ufw allow 80/tcp comment 'http (nextdeploy)'\n")
	script.WriteString("ufw allow 443/tcp comment 'https (nextdeploy)'\n")
	script.WriteString("ufw allow 443/udp comment 'http3 (nextdeploy)'\n")
	script.WriteString("ufw default deny incoming\nufw default allow outgoing\nufw --force enable\n")

	return script.String()
}

func enableFirewalld(host Host, manager PackageManager, ports []int) error {
	_, installErr := host.RunShell(string(manager) + " install -y firewalld")
	if installErr != nil {
		if _, ok := host.LookPath("firewall-cmd"); !ok {
			return fmt.Errorf("install firewalld: %w", installErr)
		}
	}

	return runScript(host, "enable firewalld", firewalldScript(ports))
}

// firewalldScript allows SSH and web traffic. firewall-offline-cmd writes the
// permanent config while the daemon is stopped, so it starts with SSH already
// allowed.
func firewalldScript(ports []int) string {
	var script strings.Builder
	script.WriteString("set -e\n")
	script.WriteString("if ! firewall-cmd --state >/dev/null 2>&1; then\n")

	for _, port := range ports {
		fmt.Fprintf(&script, "  firewall-offline-cmd --add-port=%d/tcp\n", port)
	}

	script.WriteString("  firewall-offline-cmd --add-service=http --add-service=https --add-port=443/udp\n")
	script.WriteString("  systemctl enable --now firewalld\nelse\n")

	for _, port := range ports {
		fmt.Fprintf(&script, "  firewall-cmd --permanent --add-port=%d/tcp\n", port)
	}

	script.WriteString("  firewall-cmd --permanent --add-service=http --add-service=https --add-port=443/udp\n")
	script.WriteString("  firewall-cmd --reload\nfi\n")

	return script.String()
}

// baselineStep records the security baseline right after provisioning, the
// moment the host is most likely to be clean. `nextdeploy security check`
// reports changes against it.
func baselineStep() Step {
	return Step{
		Name: "Record security baseline",
		Done: func(host Host) bool { return host.Exists(SecurityBaseline) },
		Apply: func(host Host) error {
			return runCmd(host, "record security baseline", BinDir+"/nextdeployd", "security-check", "--init-baseline")
		},
		Optional: true,
	}
}
