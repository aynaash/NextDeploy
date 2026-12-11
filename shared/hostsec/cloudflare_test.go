package hostsec

import (
	"slices"
	"strings"
	"testing"
)

const (
	caddyfileCloudflare = "{\n\torder coraza_waf first\n\tservers {\n\t\ttrusted_proxies static 173.245.48.0/20\n" +
		"\t\tclient_ip_headers CF-Connecting-IP\n\t}\n}\n"
	caddyfileDirect = "{\n\torder coraza_waf first\n\t# client_ip_headers CF-Connecting-IP  (off)\n}\n"

	ufwStatusOpen = `Status: active

To                         Action      From
--                         ------      ----
22/tcp                     ALLOW       Anywhere                   # ssh (nextdeploy)
80/tcp                     ALLOW       Anywhere                   # http (nextdeploy)
443/udp                    ALLOW       Anywhere                   # http3 (nextdeploy)
22/tcp (v6)                ALLOW       Anywhere (v6)              # ssh (nextdeploy)
80/tcp (v6)                ALLOW       Anywhere (v6)              # http (nextdeploy)
`
	ufwStatusCloudflare = `Status: active

To                         Action      From
--                         ------      ----
22/tcp                     ALLOW       Anywhere                   # ssh (nextdeploy)
80,443/tcp                 ALLOW       173.245.48.0/20            # web via cloudflare (nextdeploy)
443/udp                    ALLOW       173.245.48.0/20            # http3 via cloudflare (nextdeploy)
80,443/tcp                 ALLOW       2400:cb00::/32             # web via cloudflare (nextdeploy)
`
)

func TestBehindCloudflareReadsTheCaddyfile(t *testing.T) {
	t.Parallel()

	sys := scriptedSystem(t, nil)
	if behindCloudflare(sys) {
		t.Error("no Caddyfile is not behind Cloudflare")
	}

	writeRooted(t, sys, mainCaddyfile, caddyfileDirect)

	if behindCloudflare(sys) {
		t.Error("the commented-out trust line is not behind Cloudflare")
	}

	writeRooted(t, sys, mainCaddyfile, caddyfileCloudflare)

	if !behindCloudflare(sys) {
		t.Error("the trust line means behind Cloudflare")
	}
}

func TestCheckCloudflareOriginUFW(t *testing.T) {
	t.Parallel()

	sys := scriptedSystem(t, map[string]string{"ufw status": ufwStatusOpen})
	writeRooted(t, sys, mainCaddyfile, caddyfileCloudflare)

	got := checkCloudflareOrigin(sys, "ufw")
	if len(got) != 1 || got[0].Severity != High || got[0].Check != chkFirewall {
		t.Fatalf("findings = %+v, want one high firewall finding", got)
	}

	want := []string{
		"80/tcp                     ALLOW       Anywhere",
		"443/udp                    ALLOW       Anywhere",
		"80/tcp (v6)                ALLOW       Anywhere (v6)",
	}
	if !slices.Equal(got[0].Detail, want) {
		t.Errorf("detail = %q, want %q", got[0].Detail, want)
	}

	locked := scriptedSystem(t, map[string]string{"ufw status": ufwStatusCloudflare})
	writeRooted(t, locked, mainCaddyfile, caddyfileCloudflare)

	got = checkCloudflareOrigin(locked, "ufw")
	if len(got) != 1 || got[0].Severity != OK {
		t.Errorf("Cloudflare-only rules = %+v, want a passed check", got)
	}

	direct := scriptedSystem(t, map[string]string{"ufw status": ufwStatusOpen})
	writeRooted(t, direct, mainCaddyfile, caddyfileDirect)

	if got = checkCloudflareOrigin(direct, "ufw"); got != nil {
		t.Errorf("not behind Cloudflare = %+v, want no finding", got)
	}

	if got = checkCloudflareOrigin(sys, "nftables"); got != nil {
		t.Errorf("nftables = %+v, want no finding (not parsed)", got)
	}
}

func TestCheckCloudflareOriginFirewalld(t *testing.T) {
	t.Parallel()

	sys := scriptedSystem(t, map[string]string{
		"firewall-cmd --list-services": "dhcpv6-client ssh https",
		"firewall-cmd --list-ports":    "2222/tcp 443/udp 8000-8100/tcp",
	})
	writeRooted(t, sys, mainCaddyfile, caddyfileCloudflare)

	got := checkCloudflareOrigin(sys, "firewalld")
	if len(got) != 1 || got[0].Severity != High {
		t.Fatalf("findings = %+v, want one high finding", got)
	}

	if want := []string{"service https", "port 443/udp"}; !slices.Equal(got[0].Detail, want) {
		t.Errorf("detail = %q, want %q", got[0].Detail, want)
	}

	locked := scriptedSystem(t, map[string]string{
		"firewall-cmd --list-services": "ssh",
		"firewall-cmd --list-ports":    "",
	})
	writeRooted(t, locked, mainCaddyfile, caddyfileCloudflare)

	if got = checkCloudflareOrigin(locked, "firewalld"); len(got) != 1 || got[0].Severity != OK {
		t.Errorf("locked firewalld = %+v, want a passed check", got)
	}
}

func TestCoversWebPort(t *testing.T) {
	t.Parallel()

	for to, want := range map[string]bool{
		"80/tcp": true, "80,443/tcp": true, "443": true, "1:1000/udp": true,
		"22/tcp": false, "8080/tcp": false, "Nginx": false, "444:500/tcp": false,
	} {
		if got := coversWebPort(to); got != want {
			t.Errorf("coversWebPort(%q) = %v, want %v", to, got, want)
		}
	}
}

func TestRunReportsAnOpenCloudflareOrigin(t *testing.T) {
	t.Parallel()

	sys := scriptedSystem(t, map[string]string{"ufw status": ufwStatusOpen})
	writeRooted(t, sys, mainCaddyfile, caddyfileCloudflare)

	rep := Run(sys, emptyOptions())

	found := slices.ContainsFunc(rep.Findings, func(f Finding) bool {
		return f.Severity == High && strings.HasPrefix(f.Title, "Behind Cloudflare, but 80/443 are open")
	})
	if !found {
		t.Errorf("Run did not report the open origin: %+v", rep.Findings)
	}
}
