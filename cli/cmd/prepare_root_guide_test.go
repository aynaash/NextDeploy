package cmd

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

func TestRootLoginSetupGuide_UsesThisServersDetails(t *testing.T) {
	guide := rootLoginSetupGuide(&config.ServerConfig{
		WebServer:     nil,
		Name:          "prod",
		Host:          "203.0.113.10",
		Port:          2222,
		Username:      "root",
		Password:      "",
		KeyPath:       "~/.ssh/hetzner key",
		SSHKey:        "",
		KeyPassphrase: "",
	})
	for _, want := range []string{
		`ssh -i ~/'.ssh/hetzner key' -p 2222 root@203.0.113.10 'bash -s' <<'SETUP'`, // ~ still expands, space quoted.
		`ssh -i ~/'.ssh/hetzner key' -p 2222 deploy@203.0.113.10 sudo -n true && echo ok`,
		"useradd -m -s /bin/bash deploy",
		"NOPASSWD:ALL",
		`visudo -cf "$f" && install -m 440 "$f" /etc/sudoers.d/deploy`,
		"- name: prod",
		"username: deploy    # was: root",
		"PermitRootLogin no",
		"nextdeploy prepare --allow-root",
	} {
		if !strings.Contains(guide, want) {
			t.Errorf("guide missing %q\n%s", want, guide)
		}
	}

	if strings.Contains(guide, "useradd -m -s /bin/bash nextdeploy") {
		t.Fatal(`guide must not create "nextdeploy": that's the daemon's unprivileged service user`)
	}
}

func TestRootLoginSetupGuide_DefaultPortAndNoKey(t *testing.T) {
	guide := rootLoginSetupGuide(prepareTestRootServer("vps.example.com"))
	if !strings.Contains(guide, "ssh root@vps.example.com 'bash -s' <<'SETUP'") {
		t.Errorf("port 22 and no key should give a plain ssh command:\n%s", guide)
	}

	if !strings.Contains(guide, "- name: vps.example.com") {
		t.Errorf("unnamed server should fall back to its host in the yml snippet:\n%s", guide)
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

	guide := rootLoginSetupGuide(prepareTestRootServer("203.0.113.10"))
	start := strings.Index(guide, "ssh root@203.0.113.10 'bash -s'")

	end := strings.Index(guide, "\nSETUP\n")
	if start < 0 || end < 0 {
		t.Fatalf("could not find the paste block:\n%s", guide)
	}

	block := guide[start : end+len("\nSETUP\n")]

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

	sent, err := os.ReadFile(filepath.Clean(received))
	if err != nil {
		t.Fatal(err)
	}

	if !strings.HasPrefix(string(sent), "set -e\n") || !strings.Contains(string(sent), "/etc/sudoers.d/deploy") {
		t.Fatalf("server would receive the wrong script:\n%s", sent)
	}

	if strings.Contains(string(sent), "SETUP") {
		t.Fatalf("heredoc terminator leaked into the server script:\n%s", sent)
	}

	out, err = exec.CommandContext(ctx, bash, "-n", received).CombinedOutput() // #nosec G204 -- syntax-checks the script the guide would send
	if err != nil {
		t.Fatalf("server script has a syntax error: %v\n%s", err, out)
	}
}

// prepareTestRootServer is a root-login server on the default port with no key.
func prepareTestRootServer(host string) *config.ServerConfig {
	return &config.ServerConfig{
		WebServer:     nil,
		Name:          "",
		Host:          host,
		Port:          0,
		Username:      "root",
		Password:      "",
		KeyPath:       "",
		SSHKey:        "",
		KeyPassphrase: "",
	}
}
