package cmd

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCredsResolveStoreKeyRejectsUnnormalizableName(t *testing.T) {
	t.Parallel()

	_, err := credsResolveStoreKey(targetVPS, "!!!")
	if !errors.Is(err, errCredsInvalidServerName) {
		t.Errorf("err = %v, want errCredsInvalidServerName", err)
	}
}

func TestRunCredsSetSaveFailure(t *testing.T) {
	// HOME is a regular file, so the credstore directory can't be created.
	home := filepath.Join(t.TempDir(), "home")

	err := os.WriteFile(home, []byte("x"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("HOME", home)

	ask := func(credField, string) (string, error) { return "value", nil }

	_, stderr := captureCmdStreams(t, func() { err = runCredsSet(providerCloudflare, "", nil, ask) })
	wantExitCode(t, err, 1)

	if !strings.Contains(stderr, "save failed") {
		t.Errorf("stderr = %q", stderr)
	}
}

func TestRunCredsClearDeleteFailure(t *testing.T) {
	home := credsTestHome(t)

	// The entry path is a non-empty directory, so it can't be removed.
	entry := filepath.Join(home, ".nextdeploy", "credstore", providerAWS+".enc")

	err := os.MkdirAll(filepath.Join(entry, "child"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	_, stderr := captureCmdStreams(t, func() { err = runCredsClear(providerAWS, "", nil) })
	wantExitCode(t, err, 1)

	if !strings.Contains(stderr, "delete failed") {
		t.Errorf("stderr = %q", stderr)
	}
}

func TestRunCredsListFailure(t *testing.T) {
	home := credsTestHome(t)

	// The credstore path is a file, so it can't be listed.
	err := os.MkdirAll(filepath.Join(home, ".nextdeploy"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(filepath.Join(home, ".nextdeploy", "credstore"), []byte("x"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	_, stderr := captureCmdStreams(t, func() { err = runCredsList() })
	wantExitCode(t, err, 1)

	if !strings.Contains(stderr, "list failed") {
		t.Errorf("stderr = %q", stderr)
	}
}

func TestPromptCredentialWithoutTerminal(t *testing.T) {
	// stdin is the null device: not a terminal and already at EOF, so the
	// survey prompt fails at once; the error names the field.
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}

	origStdin := os.Stdin
	os.Stdin = devNull

	t.Cleanup(func() {
		os.Stdin = origStdin

		closeErr := devNull.Close()
		if closeErr != nil {
			t.Errorf("close %s: %v", os.DevNull, closeErr)
		}
	})

	for _, field := range []credField{
		{Key: "api_token", Label: "Token", Hidden: true, Required: true},
		{Key: "account_id", Label: "Account", Hidden: false, Required: false},
	} {
		_, promptErr := promptCredential(field, field.Label)
		if promptErr == nil || !strings.Contains(promptErr.Error(), field.Key) {
			t.Errorf("promptCredential(%s) err = %v", field.Key, promptErr)
		}
	}
}
