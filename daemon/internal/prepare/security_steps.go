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
func desiredSSHHardening(f sshFacts) string {
	if !f.sshdAvailable || !f.includeDropIns {
		return ""
	}

	var b strings.Builder
	b.WriteString("# Managed by nextdeployd prepare. Remove this file to undo.\n")

	if f.connectingKeys {
		b.WriteString("PasswordAuthentication no\n")
		b.WriteString("KbdInteractiveAuthentication no\n")
	} else {
		b.WriteString("# PasswordAuthentication left as-is: " + f.connectingUser +
			" has no authorized SSH key yet, so turning passwords off would lock you out.\n")
	}
	// Keys-only root is safe unless root itself is how the operator gets in
	// with a password.
	if f.connectingUser != "root" || f.rootKeys {
		b.WriteString("PermitRootLogin prohibit-password\n")
	}

	b.WriteString("PermitEmptyPasswords no\n")
	b.WriteString("MaxAuthTries 4\n")
	b.WriteString("LoginGraceTime 30\n")
	b.WriteString("X11Forwarding no\n")

	return b.String()
}

func gatherSSHFacts(h Host) sshFacts {
	f := sshFacts{connectingUser: "root"}
	if _, ok := h.LookPath("sshd"); !ok {
		return f
	}

	f.sshdAvailable = true
	if _, err := h.RunShell("grep -Eqi '" + sshdIncludeRegexp + "' /etc/ssh/sshd_config"); err == nil {
		f.includeDropIns = true
	}

	if out, err := h.RunShell(`printf %s "${SUDO_USER:-}"`); err == nil {
		if u := strings.TrimSpace(out); u != "" && u != "root" {
			f.connectingUser = u
		}
	}

	f.rootKeys = hasAuthorizedKeys(h, "root")
	if f.connectingUser == "root" {
		f.connectingKeys = f.rootKeys
	} else {
		f.connectingKeys = hasAuthorizedKeys(h, f.connectingUser)
	}

	return f
}

// hasAuthorizedKeys reports whether user has at least one key line.
func hasAuthorizedKeys(h Host, user string) bool {
	out, err := h.Run("getent", "passwd", user)
	if err != nil {
		return false
	}

	fields := strings.Split(strings.TrimSpace(out), ":")
	if len(fields) < 6 || fields[5] == "" {
		return false
	}

	data, err := h.ReadFile(fields[5] + "/.ssh/authorized_keys")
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
		if len(fields) == 2 && strings.EqualFold(fields[0], "port") {
			if p, err := strconv.Atoi(fields[1]); err == nil && p > 0 && p < 65536 && !slices.Contains(ports, p) {
				ports = append(ports, p)
			}
		}
	}

	return ports
}

func sshPorts(h Host) ([]int, error) {
	if _, ok := h.LookPath("sshd"); !ok {
		return nil, errors.New("sshd not found — can't tell which port SSH uses")
	}

	out, err := h.Run("sshd", "-T")
	if err != nil {
		return nil, fmt.Errorf("sshd -T failed: %w", err)
	}

	ports := parseSSHPorts(out)
	if len(ports) == 0 {
		return nil, errors.New("sshd -T reported no port")
	}

	return ports, nil
}

// ufwSatisfied reports whether `ufw status` shows an active firewall that
// already admits SSH and web traffic.
func ufwSatisfied(status string, ports []int) bool {
	if !strings.Contains(status, "Status: active") {
		return false
	}

	for _, p := range append(slices.Clone(ports), 80, 443) {
		if !strings.Contains(status, fmt.Sprintf("%d/tcp", p)) {
			return false
		}
	}

	return true
}

func firewalldSatisfied(ports, services string, sshPorts []int) bool {
	for _, s := range []string{"http", "https"} {
		if !slices.Contains(strings.Fields(services), s) {
			return false
		}
	}

	for _, p := range sshPorts {
		if p == 22 && slices.Contains(strings.Fields(services), "ssh") {
			continue
		}

		if !slices.Contains(strings.Fields(ports), fmt.Sprintf("%d/tcp", p)) {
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

func securitySteps(pm PackageManager, skipFirewall bool) []Step {
	steps := []Step{
		{
			Name: "Harden SSH (keys only, no root password login)",
			Done: func(h Host) bool {
				want := desiredSSHHardening(gatherSSHFacts(h))
				if want == "" {
					return false // let Apply explain why it can't.
				}

				got, err := h.ReadFile(SSHHardeningPath)

				return err == nil && string(got) == want
			},
			Apply: func(h Host) error {
				f := gatherSSHFacts(h)
				if !f.sshdAvailable {
					return errors.New("sshd not installed — nothing to harden")
				}

				if !f.includeDropIns {
					return errors.New("/etc/ssh/sshd_config doesn't include sshd_config.d/*.conf — not editing the main file; add `Include /etc/ssh/sshd_config.d/*.conf` at its top and re-run")
				}

				want := desiredSSHHardening(f)

				if err := h.MkdirAll("/etc/ssh/sshd_config.d", 0o755); err != nil {
					return err
				}

				if err := h.WriteFile(SSHHardeningPath, []byte(want), 0o644); err != nil {
					return err
				}

				if out, err := h.Run("sshd", "-t"); err != nil {
					_, _ = h.Run("rm", "-f", SSHHardeningPath)

					return fmt.Errorf("sshd rejected the hardened config, reverted: %w %s", err, strings.TrimSpace(out))
				}
				// try-reload-or-restart is a no-op for an inactive unit (socket
				// activation on Ubuntu 24.04 reads config per connection anyway).
				// Existing sessions survive either way.
				_, err := h.RunShell("for u in ssh sshd; do systemctl try-reload-or-restart $u.service 2>/dev/null; done; true")
				if err != nil {
					return err
				}

				if !f.connectingKeys {
					return fmt.Errorf("applied, but password login stays ON: %s has no authorized SSH key. Add one (ssh-copy-id) and re-run prepare", f.connectingUser)
				}

				return nil
			},
			Optional: true,
		},
		{
			Name: "Install automatic security updates",
			Done: func(h Host) bool { return autoUpdatesEnabled(h, pm) },
			Apply: func(h Host) error {
				switch pm {
				case PkgApt:
					if _, ok := h.LookPath("unattended-upgrade"); !ok {
						if _, err := h.RunShell("DEBIAN_FRONTEND=noninteractive apt-get install -y unattended-upgrades"); err != nil {
							return err
						}
					}

					return h.WriteFile(AutoUpgradesPath, []byte(autoUpgrades), 0o644)
				case PkgDnf:
					if _, err := h.RunShell("rpm -q dnf-automatic >/dev/null 2>&1 || dnf install -y dnf-automatic"); err != nil {
						return err
					}

					if _, err := h.RunShell(`sed -i -E 's/^#?[[:space:]]*upgrade_type[[:space:]]*=.*/upgrade_type = security/; s/^#?[[:space:]]*apply_updates[[:space:]]*=.*/apply_updates = yes/' ` + DnfAutomaticConf); err != nil {
						return err
					}

					_, err := h.Run("systemctl", "enable", "--now", "dnf-automatic.timer")

					return err
				}

				return fmt.Errorf("automatic updates not supported for package manager %q — enable them by hand", pm)
			},
			Optional: true,
		},
	}
	if !skipFirewall {
		steps = append(steps, firewallStep(pm))
	}

	return steps
}

func autoUpdatesEnabled(h Host, pm PackageManager) bool {
	switch pm {
	case PkgApt:
		got, err := h.ReadFile(AutoUpgradesPath)
		_, hasBin := h.LookPath("unattended-upgrade")

		return err == nil && string(got) == autoUpgrades && hasBin
	case PkgDnf:
		conf, err := h.ReadFile(DnfAutomaticConf)
		if err != nil {
			return false
		}

		c := string(conf)
		if !strings.Contains(c, "upgrade_type = security") || !strings.Contains(c, "apply_updates = yes") {
			return false
		}

		_, err = h.Run("systemctl", "is-enabled", "--quiet", "dnf-automatic.timer")

		return err == nil
	}

	return false
}

// firewallStep allows SSH (on the port(s) sshd really uses), 80/tcp, 443/tcp
// and 443/udp (HTTP/3), and denies everything else inbound. Rules are added
// BEFORE the firewall is switched on, so there is no window in which SSH is
// blocked. This also closes the app's Node port, which otherwise listens on
// every interface and lets anyone bypass Caddy and the WAF.
func firewallStep(pm PackageManager) Step {
	return Step{
		Name: "Enable firewall (allow SSH, 80, 443; deny other inbound)",
		Done: func(h Host) bool {
			ports, err := sshPorts(h)
			if err != nil {
				return false
			}

			switch pm {
			case PkgApt:
				out, err := h.Run("ufw", "status")

				return err == nil && ufwSatisfied(out, ports)
			case PkgDnf, PkgYum:
				if _, err := h.Run("firewall-cmd", "--state"); err != nil {
					return false
				}

				p, _ := h.Run("firewall-cmd", "--list-ports")
				s, _ := h.Run("firewall-cmd", "--list-services")

				return firewalldSatisfied(p, s, ports)
			}

			return false
		},
		Apply: func(h Host) error {
			ports, err := sshPorts(h)
			if err != nil {
				return fmt.Errorf("not enabling the firewall (it could lock you out): %w", err)
			}

			switch pm {
			case PkgApt:
				if _, ok := h.LookPath("ufw"); !ok {
					if _, err := h.RunShell("DEBIAN_FRONTEND=noninteractive apt-get install -y ufw"); err != nil {
						return err
					}
				}

				var script strings.Builder
				script.WriteString("set -e\n")

				for _, p := range ports {
					fmt.Fprintf(&script, "ufw allow %d/tcp comment 'ssh (nextdeploy)'\n", p)
				}

				script.WriteString("ufw allow 80/tcp comment 'http (nextdeploy)'\n")
				script.WriteString("ufw allow 443/tcp comment 'https (nextdeploy)'\n")
				script.WriteString("ufw allow 443/udp comment 'http3 (nextdeploy)'\n")
				script.WriteString("ufw default deny incoming\nufw default allow outgoing\nufw --force enable\n")
				_, err := h.RunShell(script.String())

				return err
			case PkgDnf, PkgYum:
				if _, err := h.RunShell(string(pm) + " install -y firewalld"); err != nil {
					if _, ok := h.LookPath("firewall-cmd"); !ok {
						return err
					}
				}
				// firewall-offline-cmd writes the permanent config while the
				// daemon is stopped, so it starts with SSH already allowed.
				var script strings.Builder
				script.WriteString("set -e\n")
				script.WriteString("if ! firewall-cmd --state >/dev/null 2>&1; then\n")

				for _, p := range ports {
					fmt.Fprintf(&script, "  firewall-offline-cmd --add-port=%d/tcp\n", p)
				}

				script.WriteString("  firewall-offline-cmd --add-service=http --add-service=https --add-port=443/udp\n")
				script.WriteString("  systemctl enable --now firewalld\nelse\n")

				for _, p := range ports {
					fmt.Fprintf(&script, "  firewall-cmd --permanent --add-port=%d/tcp\n", p)
				}

				script.WriteString("  firewall-cmd --permanent --add-service=http --add-service=https --add-port=443/udp\n")
				script.WriteString("  firewall-cmd --reload\nfi\n")
				_, err := h.RunShell(script.String())

				return err
			}

			return fmt.Errorf("no supported firewall for package manager %q", pm)
		},
		Optional: true,
	}
}

// baselineStep records the security baseline right after provisioning, the
// moment the host is most likely to be clean. `nextdeploy security check`
// reports changes against it.
func baselineStep() Step {
	return Step{
		Name: "Record security baseline",
		Done: func(h Host) bool { return h.Exists(SecurityBaseline) },
		Apply: func(h Host) error {
			_, err := h.Run(BinDir+"/nextdeployd", "security-check", "--init-baseline")

			return err
		},
		Optional: true,
	}
}
