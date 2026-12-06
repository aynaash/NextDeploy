package cmd

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/credstore"
)

var errCredsTestPrompt = errors.New("interrupt")

// credsTestHome points HOME at a temp dir so the credstore is private to the test.
func credsTestHome(t *testing.T) string {
	t.Helper()

	home := t.TempDir()
	t.Setenv("HOME", home)

	return home
}

// credsTestAnswers returns a prompt that answers each field from answers and
// records the labels it was shown.
func credsTestAnswers(answers map[string]string, labels *[]string) credsPromptFunc {
	return func(field credField, label string) (string, error) {
		*labels = append(*labels, label)

		return answers[field.Key], nil
	}
}

func TestRunCredsSetStoresAndKeepsFields(t *testing.T) {
	credsTestHome(t)

	var labels []string

	first := credsTestAnswers(map[string]string{"api_token": "tok-1", "account_id": "acc-1"}, &labels)

	var err error

	captureCmdStreams(t, func() { err = runCredsSet("", "", []string{providerCloudflare}, first) })
	wantExitCode(t, err, 0)

	stored, err := credstore.Load(providerCloudflare)
	if err != nil || stored["api_token"] != "tok-1" || stored["account_id"] != "acc-1" {
		t.Fatalf("stored = %v, %v", stored, err)
	}

	// Second run: blank answers keep the stored values, and the prompt says so.
	labels = nil
	second := credsTestAnswers(map[string]string{"r2_access_key_id": "r2"}, &labels)

	captureCmdStreams(t, func() { err = runCredsSet(providerCloudflare, "", nil, second) })
	wantExitCode(t, err, 0)

	stored, err = credstore.Load(providerCloudflare)
	if err != nil || stored["api_token"] != "tok-1" || stored["r2_access_key_id"] != "r2" {
		t.Fatalf("stored after second set = %v, %v", stored, err)
	}

	if !strings.HasSuffix(labels[0], "(leave blank to keep existing)") {
		t.Errorf("label for a stored field = %q", labels[0])
	}

	stdout, _ := captureCmdStreams(t, func() { err = runCredsList() })
	wantExitCode(t, err, 0)

	if !strings.Contains(stdout, "cloudflare: account_id, api_token, r2_access_key_id") {
		t.Errorf("list output = %q", stdout)
	}

	captureCmdStreams(t, func() { err = runCredsClear("", "", []string{providerCloudflare}) })
	wantExitCode(t, err, 0)

	_, err = credstore.Load(providerCloudflare)
	if !errors.Is(err, credstore.ErrNotFound) {
		t.Errorf("after clear Load err = %v, want ErrNotFound", err)
	}
}

func TestRunCredsSetFailures(t *testing.T) {
	failingPrompt := func(credField, string) (string, error) { return "", errCredsTestPrompt }
	blankPrompt := func(credField, string) (string, error) { return "", nil }

	tests := []struct {
		name     string
		provider string
		server   string
		ask      credsPromptFunc
		wantCode int
		wantLog  string
	}{
		{
			name: "no provider", provider: "", server: "", ask: blankPrompt, wantCode: credsExitUsage,
			wantLog: "provider is required",
		},
		{
			name: "server on non-vps", provider: providerAWS, server: "prod", ask: blankPrompt,
			wantCode: credsExitUsage, wantLog: "--server is only supported",
		},
		{
			name: "required field blank", provider: providerAWS, server: "", ask: blankPrompt,
			wantCode: credsExitUsage, wantLog: "AWS access key ID is required",
		},
		{
			name: "prompt error", provider: targetVPS, server: "prod", ask: failingPrompt, wantCode: 1,
			wantLog: "input error: interrupt",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			credsTestHome(t)

			var err error

			_, stderr := captureCmdStreams(t, func() {
				err = runCredsSet(testCase.provider, testCase.server, nil, testCase.ask)
			})

			wantExitCode(t, err, testCase.wantCode)

			if !strings.Contains(stderr, testCase.wantLog) {
				t.Errorf("log missing %q:\n%s", testCase.wantLog, stderr)
			}
		})
	}
}

// credsTestCorruptEntry writes an undecryptable entry for provider.
func credsTestCorruptEntry(t *testing.T, home, provider string) {
	t.Helper()

	// Saving something first creates the master key and directory.
	err := credstore.Save("seed", map[string]string{"k": "v"})
	if err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(home, ".nextdeploy", "credstore", provider+".enc")

	err = os.WriteFile(path, []byte("garbage"), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

func TestCredsLoadExistingWarnsOnUnreadableEntry(t *testing.T) {
	home := credsTestHome(t)
	credsTestCorruptEntry(t, home, providerAWS)

	var fields map[string]string

	_, stderr := captureCmdStreams(t, func() {
		fields = credsLoadExisting(newCmdTestLogger(), providerAWS)
	})

	if len(fields) != 0 {
		t.Errorf("an unreadable entry must start empty, got %v", fields)
	}

	if !strings.Contains(stderr, `could not read stored credentials for "aws"`) {
		t.Errorf("stderr = %q", stderr)
	}

	// A missing entry is normal: no warning.
	_, stderr = captureCmdStreams(t, func() {
		fields = credsLoadExisting(newCmdTestLogger(), "cloudflare")
	})

	if len(fields) != 0 || stderr != "" {
		t.Errorf("missing entry: fields %v, stderr %q", fields, stderr)
	}
}

func TestRunCredsListEmptyAndBroken(t *testing.T) {
	home := credsTestHome(t)

	var err error

	stdout, _ := captureCmdStreams(t, func() { err = runCredsList() })
	wantExitCode(t, err, 0)

	if !strings.Contains(stdout, "(no credentials stored)") {
		t.Errorf("empty list output = %q", stdout)
	}

	credsTestCorruptEntry(t, home, providerAWS)

	stdout, _ = captureCmdStreams(t, func() { err = runCredsList() })
	wantExitCode(t, err, 0)

	if !strings.Contains(stdout, "aws — error:") || !strings.Contains(stdout, "seed: k") {
		t.Errorf("list output = %q", stdout)
	}
}

func TestRunCredsClearRejectsBadTarget(t *testing.T) {
	credsTestHome(t)

	var err error

	captureCmdStreams(t, func() { err = runCredsClear("nope", "", nil) })
	wantExitCode(t, err, credsExitUsage)
}

func TestNewCredsCmdTree(t *testing.T) {
	cmd := newCredsCmd()

	for _, name := range []string{"set", "clear", credsListUse} {
		sub, _, err := cmd.Find([]string{name})
		if err != nil || sub == cmd {
			t.Errorf("subcommand %q missing: %v", name, err)
		}
	}
}
