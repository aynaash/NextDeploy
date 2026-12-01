package cmd

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/shared/config"
)

func TestRootLoginSetupGuide_UsesThisServersDetails(t *testing.T) {
	g := rootLoginSetupGuide(&config.ServerConfig{Name: "prod", Host: "203.0.113.10", Port: 2222, Username: "root", KeyPath: "~/.ssh/hetzner key"})
	for _, want := range []string{
		`ssh -i ~/'.ssh/hetzner key' -p 2222 root@203.0.113.10 'bash -s' <<'SETUP'`, // ~ still expands, space quoted
		`ssh -i ~/'.ssh/hetzner key' -p 2222 deploy@203.0.113.10 sudo -n true && echo ok`,
		"useradd -m -s /bin/bash deploy",
		"NOPASSWD:ALL",
		`visudo -cf "$f" && install -m 440 "$f" /etc/sudoers.d/deploy`,
		"- name: prod",
		"username: deploy    # was: root",
		"PermitRootLogin no",
		"nextdeploy prepare --allow-root",
	} {
		if !strings.Contains(g, want) {
			t.Errorf("guide missing %q\n%s", want, g)
		}
	}
	if strings.Contains(g, "useradd -m -s /bin/bash nextdeploy") {
		t.Fatal(`guide must not create "nextdeploy": that's the daemon's unprivileged service user`)
	}
}

func TestRootLoginSetupGuide_DefaultPortAndNoKey(t *testing.T) {
	g := rootLoginSetupGuide(&config.ServerConfig{Host: "vps.example.com", Username: "root"})
	if !strings.Contains(g, "ssh root@vps.example.com 'bash -s' <<'SETUP'") {
		t.Errorf("port 22 and no key should give a plain ssh command:\n%s", g)
	}
	if !strings.Contains(g, "- name: vps.example.com") {
		t.Errorf("unnamed server should fall back to its host in the yml snippet:\n%s", g)
	}
}

// Pastes the printed step-1 block into bash with a stand-in ssh that records
// the script it would send. This proves the heredoc terminates (the shell
// carries on afterwards), the server receives exactly the setup commands, and
// that script parses.
func TestRootLoginSetupGuide_PastedBlockRunsInBash(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not installed")
	}
	g := rootLoginSetupGuide(&config.ServerConfig{Host: "203.0.113.10", Username: "root"})
	start := strings.Index(g, "ssh root@203.0.113.10 'bash -s'")
	end := strings.Index(g, "\nSETUP\n")
	if start < 0 || end < 0 {
		t.Fatalf("could not find the paste block:\n%s", g)
	}
	block := g[start : end+len("\nSETUP\n")]

	dir := t.TempDir()
	received := filepath.Join(dir, "received.sh")
	script := "ssh() { cat > " + shellQuote(received) + "; }\n" + block + "echo AFTER_HEREDOC\n"

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bash, "-c", script).CombinedOutput() // #nosec G204 -- bash from PATH running the guide under test
	if ctx.Err() != nil {
		t.Fatal("pasted block hung: the heredoc never terminated")
	}
	if err != nil || !strings.Contains(string(out), "AFTER_HEREDOC") {
		t.Fatalf("pasted block failed: %v\n%s", err, out)
	}

	sent, err := os.ReadFile(received)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(sent), "set -e\n") || !strings.Contains(string(sent), "/etc/sudoers.d/deploy") {
		t.Fatalf("server would receive the wrong script:\n%s", sent)
	}
	if strings.Contains(string(sent), "SETUP") {
		t.Fatalf("heredoc terminator leaked into the server script:\n%s", sent)
	}
	if out, err := exec.CommandContext(ctx, bash, "-n", received).CombinedOutput(); err != nil { // #nosec G204 -- syntax-checks the script the guide would send
		t.Fatalf("server script has a syntax error: %v\n%s", err, out)
	}
}
