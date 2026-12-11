package prepare

import (
	"strings"
	"testing"
)

// Ubuntu 24.04's fail2ban sets "[DEFAULT] backend = systemd". A jail that
// inherits it ignores logpath and never sees Caddy's log files, so both
// Caddy jails must pick a file backend themselves, in both web access modes.
// Found by the simulator (test/sim S5): the WAF blocked the attacker but
// fail2ban, reading only the journal, never banned it.
func TestCaddyJailsReadTheirLogFiles(t *testing.T) {
	t.Parallel()

	for _, access := range []WebAccess{WebAccessAnywhere, WebAccessCloudflare} {
		for name, jail := range map[string]string{"caddy": jailCaddy(webOf(access)), "caddy-waf": jailCaddyWAF(webOf(access))} {
			if !strings.Contains(jail, "\nbackend  = auto\n") {
				t.Errorf("%s jail (access %d) does not set a file backend:\n%s", name, access, jail)
			}
		}
	}
}
