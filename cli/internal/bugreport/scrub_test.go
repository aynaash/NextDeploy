package bugreport

import (
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v3/shared/sensitive"
)

// Planted values every scrub test checks for. Built from parts so the repo's
// secret scanners do not flag the test file.
const (
	plantedGitHubToken = "ghp_" + "A1b2A1b2A1b2A1b2A1b2A1b2A1b2A1b2A1b2"
	plantedJWT         = "eyJhbGciOiJIUzI1NiJ9" + ".eyJzdWIiOiIxMjM0NTY3ODkwIn0" + ".c2lnbmF0dXJlLXZhbHVl"
	plantedStripe      = "sk_" + "live_" + "51HqLyjWDarjtT1zdp7dc"
	plantedOpaque      = "Zx9" + "Qw3eQw3eQw3eQw3eQw3eQw3eQw3eQw3e"
)

func TestRedactorScrubsEveryShape(t *testing.T) {
	sensitive.Clear()
	t.Cleanup(sensitive.Clear)
	sensitive.Register("registered-secret-value")

	redactor := NewRedactor([]string{"shop.example.com", "", "SHOP.example.com", "api.shop.example.com"},
		"/home/dev/app", "/home/dev")

	input := strings.Join([]string{
		"deploy to 203.0.113.7 and https://api.shop.example.com/health failed",
		"token " + plantedGitHubToken + " jwt " + plantedJWT + " stripe " + plantedStripe,
		"opaque " + plantedOpaque,
		"value registered-secret-value leaked",
		"DB_PASSWORD=hunter22 API_KEY: abcdefghijklmnop",
		"postgres://admin:pa55word@db.internal/x",
		"-----BEGIN RSA " + "PRIVATE KEY-----\nMIIEow\n-----END RSA " + "PRIVATE KEY-----",
		"open /home/dev/app/.next/server.js and /home/dev/.ssh/id_ed25519",
		"listen 127.0.0.1:3000 and 0.0.0.0:80",
		"digest 9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08",
		"token: not found",
	}, "\n")

	got := redactor.Scrub(input)

	for _, leak := range []string{
		"203.0.113.7", "shop.example.com", plantedGitHubToken, plantedJWT, plantedStripe, plantedOpaque,
		"registered-secret-value", "hunter22", "abcdefghijklmnop", "pa55word", "MIIEow", "/home/dev",
	} {
		if strings.Contains(got, leak) {
			t.Errorf("Scrub kept %q:\n%s", leak, got)
		}
	}

	for _, kept := range []string{
		"<redacted-host>", "<project>/.next/server.js", "~/.ssh/id_ed25519", "127.0.0.1:3000", "0.0.0.0:80",
		"9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08", "token: not found",
		"DB_PASSWORD=<redacted>", "postgres://<redacted>@",
	} {
		if !strings.Contains(got, kept) {
			t.Errorf("Scrub lost %q:\n%s", kept, got)
		}
	}
}

func TestRedactorWithoutHostsOrPaths(t *testing.T) {
	redactor := NewRedactor(nil, "", "/")
	if redactor.hostPattern != nil || len(redactor.paths) != 0 {
		t.Fatalf("redactor = %+v, want no host pattern and no paths", redactor)
	}

	if got := redactor.Scrub("plain text at 10.1.2.3"); got != "plain text at <redacted-host>" {
		t.Fatalf("Scrub = %q", got)
	}
}
