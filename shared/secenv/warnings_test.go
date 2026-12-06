package secenv

import (
	"slices"
	"testing"
)

// The warning constants are split across source lines; the text users see
// must stay exactly what it was.
func TestPreflight_ExactWarningText(t *testing.T) {
	t.Parallel()

	got := Preflight(PreflightInput{
		Gitignore:        "",
		HasEnvFile:       true,
		PlainText:        map[string]string{"B_TOKEN": "x", "A_SECRET": "y", "EMPTY_SECRET": ""},
		UsingDoppler:     false,
		UsingSecretStore: false,
	})

	want := []string{
		`.env exists but is not gitignored — add ".env*" to .gitignore so secrets aren't committed`,
		"secret-looking key A_SECRET is set in plaintext — move it to an encrypted store " +
			"(Doppler, the credstore, or CF Secret Store)",
		"secret-looking key B_TOKEN is set in plaintext — move it to an encrypted store " +
			"(Doppler, the credstore, or CF Secret Store)",
		"tip: prefer Doppler or Cloudflare Secret Store over plaintext/.env for secrets " +
			"(safer rotation + audit; for CF use bindings.secrets_store)",
	}

	if !slices.Equal(got, want) {
		t.Errorf("Preflight() =\n%q\nwant\n%q", got, want)
	}
}

func TestPlaintextSecretWarnings_NoneIsNil(t *testing.T) {
	t.Parallel()

	if got := PlaintextSecretWarnings(map[string]string{"PORT": "3000"}); got != nil {
		t.Errorf("PlaintextSecretWarnings() = %#v, want nil", got)
	}
}
