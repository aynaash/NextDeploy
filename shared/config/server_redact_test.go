package config

import (
	"fmt"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/sensitive"
)

const (
	redactTestPassword   = "hunter2-password-value"
	redactTestPassphrase = "key-passphrase-value"
	redactTestInlineKey  = "inline-key-body\nsecond-line-of-key"
)

func redactTestServer() ServerConfig {
	return ServerConfig{
		WebServer:     nil,
		Name:          "web1",
		Host:          "203.0.113.10",
		Port:          22,
		Username:      "deploy",
		Password:      redactTestPassword,
		KeyPath:       "~/.ssh/id_ed25519",
		SSHKey:        redactTestInlineKey,
		KeyPassphrase: redactTestPassphrase,
	}
}

// Regression for G5: WithSSH printed the server list with %v, which wrote
// every password, passphrase and inline key to stderr.
func TestServerConfigFormattingRedactsCredentials(t *testing.T) {
	t.Parallel()

	servers := []ServerConfig{redactTestServer()}

	for _, verb := range []string{"%v", "%+v", "%s", "%#v"} {
		got := fmt.Sprintf(verb, servers)

		for _, secret := range []string{redactTestPassword, redactTestPassphrase, "inline-key-body"} {
			if strings.Contains(got, secret) {
				t.Errorf("Sprintf(%q) = %q, leaks %q", verb, got, secret)
			}
		}

		if !strings.Contains(got, redactedSecret) {
			t.Errorf("Sprintf(%q) = %q, want %q in place of the credentials", verb, got, redactedSecret)
		}

		for _, kept := range []string{"web1", "203.0.113.10", "deploy", "~/.ssh/id_ed25519"} {
			if !strings.Contains(got, kept) {
				t.Errorf("Sprintf(%q) = %q, lost the non-secret field %q", verb, got, kept)
			}
		}
	}
}

func TestServerConfigFormattingLeavesUnsetCredentialsEmpty(t *testing.T) {
	t.Parallel()

	server := redactTestServer()
	server.Password, server.SSHKey, server.KeyPassphrase = "", "", ""

	if got := server.String(); strings.Contains(got, redactedSecret) {
		t.Errorf("String() = %q, masks credentials that are not set", got)
	}
}

// Mutates the global sensitive registry, so not parallel.
func TestRegisterServerSecrets(t *testing.T) {
	sensitive.Clear()
	t.Cleanup(sensitive.Clear)

	RegisterServerSecrets([]ServerConfig{redactTestServer()})

	for _, secret := range []string{redactTestPassword, redactTestPassphrase, redactTestInlineKey} {
		if got := sensitive.Scrub("value: " + secret); strings.Contains(got, secret) {
			t.Errorf("Scrub(%q) = %q, the credential is not registered", secret, got)
		}
	}
}
