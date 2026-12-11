package daemon

import (
	"strings"
	"testing"
)

func TestChecksumSecretsComparesWithoutRevealing(t *testing.T) {
	first, second := newSecretsTestHandler(t), newSecretsTestHandler(t)
	checksum := func(handler *CommandHandler) string {
		t.Helper()

		resp := handler.handleSecrets(map[string]any{"action": secretsActionChecksum, "appName": "myapp"})
		if !resp.Success || len(resp.Message) != 64 {
			t.Fatalf("checksum = %+v, want a hex SHA-256", resp)
		}

		return resp.Message
	}

	for _, handler := range []*CommandHandler{first, second} {
		err := handler.saveSecrets("myapp", map[string]string{"DATABASE_URL": testDatabaseURL, "A": "1"})
		if err != nil {
			t.Fatal(err)
		}
	}

	sum := checksum(first)
	if sum != checksum(second) {
		t.Error("servers with the same secrets report different checksums")
	}

	if strings.Contains(sum, "postgres") {
		t.Error("the checksum response carries a secret value")
	}

	err := second.saveSecrets("myapp", map[string]string{"DATABASE_URL": testDatabaseURL, "A": "2"})
	if err != nil {
		t.Fatal(err)
	}

	if sum == checksum(second) {
		t.Error("a changed value did not change the checksum")
	}
}

func TestChecksumSecretsForOneKey(t *testing.T) {
	first, second := newSecretsTestHandler(t), newSecretsTestHandler(t)
	keySum := func(handler *CommandHandler, key string) string {
		t.Helper()

		resp := handler.handleSecrets(map[string]any{"action": secretsActionChecksum, "appName": "myapp", "key": key})
		if !resp.Success {
			t.Fatalf("checksum --key=%s = %+v", key, resp)
		}

		return resp.Message
	}

	err := first.saveSecrets("myapp", map[string]string{"KEY": "same", "OTHER": "1"})
	if err != nil {
		t.Fatal(err)
	}

	err = second.saveSecrets("myapp", map[string]string{"KEY": "same", "OTHER": "2"})
	if err != nil {
		t.Fatal(err)
	}

	sum := keySum(first, "KEY")
	if !strings.HasPrefix(sum, keyChecksumPrefix) || len(sum) != len(keyChecksumPrefix)+64 ||
		strings.Contains(sum, "same") {
		t.Fatalf("checksum --key = %q, want key-sha256:<hex> without the value", sum)
	}

	if sum != keySum(second, "KEY") {
		t.Error("one key with the same value reports different checksums when other keys differ")
	}

	if keySum(first, "OTHER") == keySum(second, "OTHER") {
		t.Error("different values gave the same checksum")
	}

	if got := keySum(first, "MISSING"); got != keyChecksumAbsent {
		t.Errorf("checksum of a missing key = %q, want %q", got, keyChecksumAbsent)
	}

	// The client always sends key; empty means the whole-file checksum.
	if got := keySum(first, ""); len(got) != 64 {
		t.Errorf("checksum with an empty key = %q, want the whole-file hex checksum", got)
	}
}
