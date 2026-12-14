package cloudflare

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v3/shared/config"
)

const staleTestSecretsKey = "GET /accounts/" + providerTestAccountID + "/workers/scripts/" +
	providerTestWorker + "/secrets"

// staleTestDeleteKey is the DELETE route of one Worker secret.
func staleTestDeleteKey(name string) string {
	return "DELETE /accounts/" + providerTestAccountID + "/workers/scripts/" + providerTestWorker + "/secrets/" + name
}

// staleTestLive answers the secrets list with these names.
func staleTestLive(names ...string) providerFakeRoute {
	list := make([]any, 0, len(names))
	for _, name := range names {
		list = append(list, map[string]any{"name": name, "type": "secret_text"})
	}

	return providerStatic(providerCFOK(list))
}

// staleTestConfig returns a config for app "app" with the given cleanup keys.
func staleTestConfig(deleteStale, allowWipe bool) *config.NextDeployConfig {
	cfg := newProviderTestConfig("")
	cfBlock := newProviderTestCloudflareConfig(cfg)
	cfBlock.DeleteStaleSecrets = deleteStale
	cfBlock.AllowSecretWipe = allowWipe

	return cfg
}

// Every upload asks Cloudflare to keep the live secrets it doesn't list, so a
// secret left out of a deploy is never deleted by the upload itself (#160).
func TestBuildScriptMetadata_KeepsLiveSecrets(t *testing.T) {
	meta, err := buildScriptMetadata(nil, "bucket", noResolver, map[string]string{"A": "1"})
	if err != nil {
		t.Fatal(err)
	}

	raw, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}

	var wire struct {
		KeepBindings []string `json:"keep_bindings"`
	}

	err = json.Unmarshal(raw, &wire)
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(wire.KeepBindings, []string{"secret_text", "secret_key"}) {
		t.Fatalf("keep_bindings = %v, want [secret_text secret_key]", wire.KeepBindings)
	}
}

func TestStaleSecretNames(t *testing.T) {
	live := map[string]string{"C": "[secret]", "A": "[secret]", "B": "[secret]"}

	got := staleSecretNames(map[string]string{"B": "x", "NEW": "y"}, live)
	if !slices.Equal(got, []string{"A", "C"}) {
		t.Fatalf("got %v", got)
	}

	none := staleSecretNames(nil, nil)
	if none != nil {
		t.Fatalf("no live secrets: got %v", none)
	}
}

// A stale secret no longer stops the deploy: it is reported with its reason
// and fix, and nothing is queued for deletion.
func TestCheckStaleSecrets_ReportsWithoutRefusing(t *testing.T) {
	_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
		staleTestSecretsKey: staleTestLive("AUTH_SECRET", "CLOUDFLARE_API_TOKEN", "OLD_KEY"),
	})
	provider, logs := newProviderTestProvider(t, srv)

	err := provider.CheckSecretSet(t.Context(), staleTestConfig(false, false), map[string]string{"AUTH_SECRET": "x"})
	if err != nil {
		t.Fatalf("a stale secret must not fail the deploy: %v", err)
	}

	if provider.staleSecretsToDelete != nil || !provider.staleSecretsChecked {
		t.Fatalf("queued=%v checked=%v", provider.staleSecretsToDelete, provider.staleSecretsChecked)
	}

	out := logs.String()
	for _, want := range []string{
		"2 secret(s) on the live Worker are not in this deploy",
		"CLOUDFLARE_API_TOKEN  held back by the default deploy-credential exclude",
		"OLD_KEY               not in this deploy's secrets",
		"`nextdeploy secrets unset OLD_KEY`",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q:\n%s", want, out)
		}
	}
}

func TestCheckStaleSecrets_QueuesDeletionWhenAsked(t *testing.T) {
	for _, setting := range []struct {
		name                   string
		deleteStale, allowWipe bool
	}{
		{"delete_stale_secrets", true, false},
		{"allow_secret_wipe, the old name", false, true},
	} {
		t.Run(setting.name, func(t *testing.T) {
			_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
				staleTestSecretsKey: staleTestLive("A", "B", "KEEP"),
			})
			provider, _ := newProviderTestProvider(t, srv)

			err := provider.CheckSecretSet(t.Context(), staleTestConfig(setting.deleteStale, setting.allowWipe),
				map[string]string{"KEEP": "x"})
			if err != nil {
				t.Fatal(err)
			}

			if !slices.Equal(provider.staleSecretsToDelete, []string{"A", "B"}) {
				t.Fatalf("queued %v, want [A B]", provider.staleSecretsToDelete)
			}
		})
	}
}

func TestCheckStaleSecrets_ListFailures(t *testing.T) {
	t.Run("a Worker that does not exist yet has nothing stale", func(t *testing.T) {
		_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
			staleTestSecretsKey: providerStatic(providerCFError(http.StatusNotFound, 10007, "script_not_found")),
		})
		provider, _ := newProviderTestProvider(t, srv)

		err := provider.CheckSecretSet(t.Context(), staleTestConfig(true, false), nil)
		if err != nil || provider.staleSecretsToDelete != nil {
			t.Fatalf("err=%v queued=%v", err, provider.staleSecretsToDelete)
		}
	})

	for _, status := range []int{http.StatusInternalServerError, http.StatusForbidden} {
		t.Run(fmt.Sprintf("%d only warns, because the upload deletes nothing", status), func(t *testing.T) {
			_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
				staleTestSecretsKey: providerStatic(providerCFError(status, 10000, "boom")),
			})
			provider, logs := newProviderTestProvider(t, srv)

			err := provider.CheckSecretSet(t.Context(), staleTestConfig(false, false), nil)
			if err != nil || !strings.Contains(logs.String(), "Could not list the live Worker secrets") {
				t.Fatalf("err=%v logs:\n%s", err, logs)
			}
		})

		t.Run(fmt.Sprintf("%d fails when deleting was asked for", status), func(t *testing.T) {
			_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
				staleTestSecretsKey: providerStatic(providerCFError(status, 10000, "boom")),
			})
			provider, _ := newProviderTestProvider(t, srv)

			err := provider.CheckSecretSet(t.Context(), staleTestConfig(true, false), nil)
			if !errors.Is(err, errCFStaleSecretsUnlisted) {
				t.Fatalf("err = %v, want errCFStaleSecretsUnlisted", err)
			}
		})
	}
}

// allow_secret_wipe used to let the upload through and delete nothing, so the
// next deploy refused again (#181). Now the queued secrets are deleted through
// the secrets API, and a secret already gone counts as deleted.
func TestDeleteStaleSecrets_DeletesQueued(t *testing.T) {
	fake, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
		staleTestDeleteKey("A"):    providerStatic(providerCFOK(nil)),
		staleTestDeleteKey("GONE"): providerStatic(providerCFError(http.StatusNotFound, 10056, "not found")),
		staleTestDeleteKey("FAIL"): providerStatic(providerCFError(http.StatusInternalServerError, 10000, "boom")),
	})
	provider, logs := newProviderTestProvider(t, srv)
	provider.staleSecretsToDelete = []string{"A", "FAIL", "GONE"}

	provider.deleteStaleSecrets(t.Context(), "app")

	for _, name := range []string{"A", "FAIL", "GONE"} {
		if !fake.called(staleTestDeleteKey(name)) {
			t.Errorf("%s was not deleted", name)
		}
	}

	out := logs.String()
	if !strings.Contains(out, "Deleted 2 stale secret(s)") ||
		!strings.Contains(out, "Retry with `nextdeploy secrets unset FAIL`") {
		t.Errorf("logs:\n%s", out)
	}

	if provider.staleSecretsToDelete != nil {
		t.Errorf("queue not cleared: %v", provider.staleSecretsToDelete)
	}
}

// Deleting a secret deploys a new version to all traffic, which would end a
// canary split, so a canary deploy leaves them and says how to finish.
func TestDeleteStaleSecrets_SkipsDuringCanary(t *testing.T) {
	fake, srv := newProviderFakeCF(t, nil)
	provider, logs := newProviderTestProvider(t, srv)
	provider.environment = "staging"
	provider.canaryPercent = 10
	provider.staleSecretsToDelete = []string{"A"}

	provider.deleteStaleSecrets(t.Context(), "app")

	if fake.called(staleTestDeleteKey("A")) {
		t.Fatal("deleted a secret during a canary")
	}

	if !strings.Contains(logs.String(), "`nextdeploy secrets unset -e staging A`") {
		t.Errorf("logs:\n%s", logs)
	}
}

// The fix that keeps a secret comes before the one that deletes it, and the
// delete-everything option is last (#171).
func TestStaleSecretsReport_SafeFixFirst(t *testing.T) {
	report := staleSecretsReport([]string{"CLOUDFLARE_API_TOKEN", "OLD_KEY"}, " -e pr-1")

	include := strings.Index(report, "secrets.doppler.include")
	unset := strings.Index(report, "`nextdeploy secrets unset -e pr-1 CLOUDFLARE_API_TOKEN`")
	prune := strings.Index(report, "delete_stale_secrets: true")

	if include < 0 || unset < include || prune < unset {
		t.Fatalf("want include, then unset, then delete_stale_secrets:\n%s", report)
	}

	if !strings.Contains(report, "`nextdeploy secrets prune -e pr-1 --apply`") {
		t.Errorf("no prune command:\n%s", report)
	}
}
