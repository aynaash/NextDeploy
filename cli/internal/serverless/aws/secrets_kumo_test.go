//go:build kumo

// Secrets Manager sync against kumo. Run with: mage testKumo, or
//
//	KUMO_ENDPOINT=http://localhost:4566 go test -tags=kumo ./cli/internal/serverless/aws/ -run Kumo
//
// No AWS account or credentials are involved.

package aws

import (
	"bytes"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A key added remotely (secrets set) and missing locally is deleted by the
// next ship, since the local set replaces the remote one. That used to
// happen silently; the ship must name the keys it removes, never values.
func TestKumoUpdateSecretsWarnsAboutRemoteOnlyKeys(t *testing.T) {
	prov := kumoProvider(t)
	appName := "ks" + strconv.FormatInt(time.Now().UnixNano(), 36)

	err := prov.UpdateSecrets(t.Context(), appName, map[string]string{"LOCAL": "1"})
	if err != nil {
		t.Fatalf("first sync: %v", err)
	}

	err = prov.SetSecret(t.Context(), appName, "REMOTE_ONLY", "remote-value-xyz")
	if err != nil {
		t.Fatalf("set: %v", err)
	}

	var logs bytes.Buffer

	prov.log.SetOutput(&logs)

	err = prov.UpdateSecrets(t.Context(), appName, map[string]string{"LOCAL": "1"})
	if err != nil {
		t.Fatalf("second sync: %v", err)
	}

	out := logs.String()
	if !strings.Contains(out, "REMOTE_ONLY") || !strings.Contains(out, "exist only in Secrets Manager") {
		t.Fatalf("no warning naming the removed key:\n%s", out)
	}

	if strings.Contains(out, "remote-value-xyz") {
		t.Fatal("the warning leaked a secret value")
	}

	remote, err := prov.GetSecrets(t.Context(), appName)
	if err != nil {
		t.Fatal(err)
	}

	if _, ok := remote["REMOTE_ONLY"]; ok || remote["LOCAL"] != "1" {
		t.Fatalf("remote = %v, want only LOCAL", remote)
	}
}
