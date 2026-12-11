package cmd

import (
	"os"
	"strings"
	"testing"
)

func TestRootCredentialBlocked(t *testing.T) {
	strict := newPrepareOptions()
	allowRoot := newPrepareOptions()
	allowRoot.allowRoot = true

	blocked, reason := rootCredentialBlocked("root", strict)
	if !blocked {
		t.Fatal("root login without --allow-root must be blocked")
	}

	if !strings.Contains(reason, "sudo-capable") || !strings.Contains(reason, "--allow-root") {
		t.Errorf("reason should guide the user: %q", reason)
	}

	blocked, _ = rootCredentialBlocked("root", allowRoot)
	if blocked {
		t.Error("--allow-root must override the root block")
	}

	blocked, _ = rootCredentialBlocked("  root  ", strict)
	if !blocked {
		t.Error("username trimming should catch a root login with whitespace")
	}

	for _, user := range []string{"ubuntu", "deploy", "ec2-user", ""} {
		blocked, _ = rootCredentialBlocked(user, strict)
		if blocked {
			t.Errorf("non-root user %q should not be blocked", user)
		}
	}
}

func TestResolveTargetServersRespectsServerSelection(t *testing.T) {
	tmp := t.TempDir()

	err := os.WriteFile(tmp+"/nextdeploy.yml", []byte(`version: "1"
app:
  name: demo
  port: 3000
repository:
  url: https://example.com/repo.git
  branch: main
servers:
  - name: prod
    host: prod.example.com
    username: deploy
  - name: staging
    host: staging.example.com
    username: deploy
`), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	t.Chdir(tmp)

	opts := newPrepareOptions()
	opts.allServers = false
	opts.serverName = "staging"

	targets, err := resolveTargetServers(opts)
	if err != nil {
		t.Fatalf("selecting a named server should work: %v", err)
	}

	if len(targets) != 1 || targets[0].Name != "staging" {
		t.Fatalf("selected target = %#v, want one staging server", targets)
	}

	opts.serverName = ""
	opts.allServers = true

	targets, err = resolveTargetServers(opts)
	if err != nil {
		t.Fatalf("all servers should resolve without error: %v", err)
	}

	if len(targets) != 2 {
		t.Fatalf("all targets = %d, want 2", len(targets))
	}

	opts.serverName = "prod"
	opts.allServers = true

	_, err = resolveTargetServers(opts)
	if err == nil {
		t.Fatal("--all and --server should be rejected together")
	}
}

// TestResolveTargetServersCarriesBehindCloudflare checks app.behind_cloudflare
// reaches the agent flags: the host's firewall and fail2ban depend on it.
func TestResolveTargetServersCarriesBehindCloudflare(t *testing.T) {
	tmp := t.TempDir()

	err := os.WriteFile(tmp+"/nextdeploy.yml", []byte(`version: "1"
app:
  name: demo
  port: 3000
  domain: shop.example.com
  behind_cloudflare: true
repository:
  url: https://example.com/repo.git
  branch: main
servers:
  - name: prod
    host: prod.example.com
    username: deploy
`), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	t.Chdir(tmp)

	opts := newPrepareOptions()

	_, err = resolveTargetServers(opts)
	if err != nil {
		t.Fatal(err)
	}

	if !opts.agent.BehindCloudflare || opts.agent.Domain != "shop.example.com" {
		t.Fatalf("agent options = %+v, want app.behind_cloudflare and app.domain", opts.agent)
	}
}

func TestCloudflareProxyReminder(t *testing.T) {
	for domain, want := range map[string]string{
		"shop.example.com":         "(shop.example.com, www.shop.example.com)",
		"https://www.example.com/": "(www.example.com, example.com)",
		"":                         "Proxied (orange cloud),",
	} {
		got := cloudflareProxyReminder("203.0.113.9", domain)
		if !strings.Contains(got, want) || !strings.Contains(got, "203.0.113.9 now accepts web traffic only from Cloudflare") {
			t.Errorf("%q: reminder = %q, want %q", domain, got, want)
		}
	}
}
