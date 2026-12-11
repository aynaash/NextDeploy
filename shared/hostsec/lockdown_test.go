package hostsec

import (
	"slices"
	"strings"
	"testing"
)

const firewalldStateRunning = "running\n"

func writeAppMetadata(t *testing.T, sys System, app, body string) {
	t.Helper()

	writeRooted(t, sys, "/opt/nextdeploy/apps/"+app+"/current/.nextdeploy/metadata.json", body)
}

func TestCheckCloudflareLockdownUFW(t *testing.T) {
	t.Parallel()

	sys := scriptedSystem(t, map[string]string{"ufw status": ufwStatusCloudflare})
	writeAppMetadata(t, sys, "shop", `{"config":{"app_name":"shop","domain":"shop.example.com","behind_cloudflare":true}}`)
	writeAppMetadata(t, sys, "blog", `{"config":{"app_name":"blog","domain":"blog.example.com"}}`)
	writeAppMetadata(t, sys, "api", `{"config":{"app_name":"","domain":""}}`)
	writeAppMetadata(t, sys, "broken", `{not json`)
	writeRooted(t, sys, "/opt/nextdeploy/apps/old/current/metadata.json", `{"config":{"app_name":"old","domain":"old.example.com"}}`)

	got := checkCloudflareLockdown(sys, firewallUFW)
	if len(got) != 1 || got[0].Severity != Medium || got[0].Check != chkFirewall {
		t.Fatalf("findings = %+v, want one medium firewall finding", got)
	}

	want := []string{"api", "blog (blog.example.com)", "old (old.example.com)"}
	if !slices.Equal(got[0].Detail, want) {
		t.Errorf("detail = %q, want %q", got[0].Detail, want)
	}
}

func TestCheckCloudflareLockdownPassesAndStaysQuiet(t *testing.T) {
	t.Parallel()

	allProxied := scriptedSystem(t, map[string]string{"ufw status": ufwStatusCloudflare})
	writeAppMetadata(t, allProxied, "shop", `{"config":{"app_name":"shop","behind_cloudflare":true}}`)

	got := checkCloudflareLockdown(allProxied, firewallUFW)
	if len(got) != 1 || got[0].Severity != OK {
		t.Errorf("every app behind Cloudflare: findings = %+v, want one OK", got)
	}

	open := scriptedSystem(t, map[string]string{"ufw status": ufwStatusOpen})
	writeAppMetadata(t, open, "blog", `{"config":{"app_name":"blog"}}`)

	if quiet := checkCloudflareLockdown(open, firewallUFW); quiet != nil {
		t.Errorf("open host: findings = %+v, want none", quiet)
	}

	if quiet := checkCloudflareLockdown(open, "nftables"); quiet != nil {
		t.Errorf("unknown firewall: findings = %+v, want none", quiet)
	}
}

func TestCheckCloudflareLockdownFirewalld(t *testing.T) {
	t.Parallel()

	sys := scriptedSystem(t, map[string]string{
		"firewall-cmd --state":      firewalldStateRunning,
		"firewall-cmd --get-ipsets": "nextdeploy-cf4 nextdeploy-cf6\n",
	})
	writeAppMetadata(t, sys, "blog", `{"config":{"app_name":"blog","domain":"blog.example.com"}}`)

	warnings := CloudflareLockdownWarnings(sys)
	if len(warnings) != 1 || !strings.Contains(warnings[0], "blog (blog.example.com) is not behind_cloudflare") ||
		!strings.Contains(warnings[0], "orange cloud") {
		t.Fatalf("warnings = %q", warnings)
	}

	plain := scriptedSystem(t, map[string]string{
		"firewall-cmd --state":      firewalldStateRunning,
		"firewall-cmd --get-ipsets": "\n",
	})
	writeAppMetadata(t, plain, "blog", `{"config":{"app_name":"blog"}}`)

	if got := CloudflareLockdownWarnings(plain); got != nil {
		t.Errorf("firewalld without the Cloudflare ipset: warnings = %q, want none", got)
	}
}

func TestCloudflareLockdownWarningsSkipsThePass(t *testing.T) {
	t.Parallel()

	sys := scriptedSystem(t, map[string]string{"ufw status": ufwStatusCloudflare})
	writeAppMetadata(t, sys, "shop", `{"config":{"app_name":"shop","behind_cloudflare":true}}`)

	if got := CloudflareLockdownWarnings(sys); got != nil {
		t.Errorf("warnings = %q, want none when every app is behind Cloudflare", got)
	}
}

const ufwStatusProxies = `Status: active

To                         Action      From
--                         ------      ----
22/tcp                     ALLOW       Anywhere                   # ssh (nextdeploy)
80,443/tcp                 ALLOW       192.0.2.7                  # web via load balancer (nextdeploy)
443/udp                    ALLOW       192.0.2.7                  # http3 via load balancer (nextdeploy)
`

func TestCheckProxiesLockdownUFW(t *testing.T) {
	t.Parallel()

	sys := scriptedSystem(t, map[string]string{"ufw status": ufwStatusProxies})
	writeAppMetadata(t, sys, "shop", `{"config":{"app_name":"shop","trusted_proxies":["192.0.2.7"]}}`)
	writeAppMetadata(t, sys, "blog", `{"config":{"app_name":"blog","domain":"blog.example.com"}}`)
	writeAppMetadata(t, sys, "docs", `{"config":{"app_name":"docs","behind_cloudflare":true}}`)

	got := checkProxiesLockdown(sys, firewallUFW)
	if len(got) != 1 || got[0].Severity != Medium || got[0].Check != chkFirewall ||
		!strings.Contains(got[0].Fix, "ingress.type: external") {
		t.Fatalf("findings = %+v, want one medium firewall finding", got)
	}

	want := []string{"blog (blog.example.com)", "docs"}
	if !slices.Equal(got[0].Detail, want) {
		t.Errorf("detail = %q, want %q", got[0].Detail, want)
	}

	// The Cloudflare check stays quiet: this host is not locked to Cloudflare.
	if quiet := checkCloudflareLockdown(sys, firewallUFW); quiet != nil {
		t.Errorf("cloudflare findings = %+v, want none", quiet)
	}

	warnings := LockdownWarnings(sys)
	if len(warnings) != 2 || !strings.Contains(warnings[0], "blog (blog.example.com) is not ingress.type: external") {
		t.Errorf("warnings = %q", warnings)
	}
}

func TestCheckProxiesLockdownFirewalldAndPass(t *testing.T) {
	t.Parallel()

	sys := scriptedSystem(t, map[string]string{
		"firewall-cmd --state":      firewalldStateRunning,
		"firewall-cmd --get-ipsets": "nextdeploy-lb6\n",
	})
	writeAppMetadata(t, sys, "shop", `{"config":{"app_name":"shop","trusted_proxies":["2001:db8::/64"]}}`)

	got := checkProxiesLockdown(sys, firewallFirewalld)
	if len(got) != 1 || got[0].Severity != OK {
		t.Errorf("every app behind the proxies: findings = %+v, want one OK", got)
	}

	if warnings := LockdownWarnings(sys); warnings != nil {
		t.Errorf("warnings = %q, want none", warnings)
	}

	open := scriptedSystem(t, map[string]string{"ufw status": ufwStatusOpen})
	writeAppMetadata(t, open, "blog", `{"config":{"app_name":"blog"}}`)

	if quiet := checkProxiesLockdown(open, firewallUFW); quiet != nil {
		t.Errorf("open host: findings = %+v, want none", quiet)
	}

	if quiet := checkProxiesLockdown(open, "nftables"); quiet != nil {
		t.Errorf("unknown firewall: findings = %+v, want none", quiet)
	}
}

func TestLockdownWarningsCloudflare(t *testing.T) {
	t.Parallel()

	sys := scriptedSystem(t, map[string]string{"ufw status": ufwStatusCloudflare})
	writeAppMetadata(t, sys, "blog", `{"config":{"app_name":"blog"}}`)

	warnings := LockdownWarnings(sys)
	if len(warnings) != 1 || !strings.Contains(warnings[0], "blog is not behind_cloudflare") {
		t.Errorf("warnings = %q", warnings)
	}
}
