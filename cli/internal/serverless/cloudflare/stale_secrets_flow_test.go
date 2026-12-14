package cloudflare

import (
	"errors"
	"net/http"
	"strings"
	"testing"
)

// A deploy that skipped ship's preflight still compares the secret set, and
// does it before the bundle build: here the list fails with deletion asked
// for, so DeployCompute stops before it touches the standalone build.
func TestDeployCompute_ChecksSecretsBeforeTheBuild(t *testing.T) {
	_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
		staleTestSecretsKey: providerStatic(providerCFError(http.StatusInternalServerError, 10000, "boom")),
	})
	provider, logs := newProviderTestProvider(t, srv)

	err := provider.DeployCompute(t.Context(), nil, staleTestConfig(true, false), nil)
	if !errors.Is(err, errCFStaleSecretsUnlisted) {
		t.Fatalf("err = %v, want errCFStaleSecretsUnlisted", err)
	}

	if strings.Contains(logs.String(), "Adapting Next.js standalone build") {
		t.Errorf("the build started before the secret check:\n%s", logs)
	}
}

// After the upload, finishComputeDeploy deletes the stale secrets queued by
// the check, before the rest of the reconciliation.
func TestFinishComputeDeploy_DeletesQueuedStaleSecrets(t *testing.T) {
	fake, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
		staleTestDeleteKey("OLD"):                  providerStatic(providerCFOK(nil)),
		"POST " + providerScriptPath("/subdomain"): providerStatic(providerCFOK(map[string]any{"enabled": true})),
	})
	provider, _ := newProviderTestProvider(t, srv)
	provider.staleSecretsToDelete = []string{"OLD"}

	err := provider.finishComputeDeploy(t.Context(), providerTestWorker, staleTestConfig(true, false), nil)
	if err != nil || !fake.called(staleTestDeleteKey("OLD")) {
		t.Fatalf("err=%v calls=%v", err, fake.calls)
	}
}

// With nothing queued, no secret is deleted.
func TestDeleteStaleSecrets_NothingQueued(t *testing.T) {
	fake, srv := newProviderFakeCF(t, nil)
	provider, _ := newProviderTestProvider(t, srv)

	provider.deleteStaleSecrets(t.Context(), "app")

	if len(fake.calls) != 0 {
		t.Errorf("calls = %v, want none", fake.calls)
	}
}

// A zone lookup that fails for a reason other than permissions only warns.
func TestCheckPermissions_ZoneServerErrorOnlyWarns(t *testing.T) {
	routes := permTestRoutes()
	routes[permTestZones] = providerStatic(providerCFError(http.StatusInternalServerError, permTestDenyCode, "boom"))

	logs, err := permTestCheck(t, routes, permTestConfig())
	if err != nil || !strings.Contains(logs, "Could not check the token's access to the zone of example.com") {
		t.Fatalf("err = %v, logs:\n%s", err, logs)
	}
}

// Cache Purge counts only when an allow policy grants it, and a token whose
// id isn't known can't be checked at all.
func TestTokenHasPermissionGroup(t *testing.T) {
	_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
		permTestDetails: providerStatic(providerCFOK(map[string]any{
			"policies": []any{map[string]any{
				"effect": "deny", "permission_groups": []any{map[string]any{"name": cachePurgePermissionGroup}},
			}},
		})),
	})
	provider, _ := newProviderTestProvider(t, srv)

	if has, known := provider.tokenHasPermissionGroup(t.Context(), cachePurgePermissionGroup); has || known {
		t.Errorf("no token id: has=%v known=%v, want both false", has, known)
	}

	provider.apiTokenID = "tok-1"

	if has, known := provider.tokenHasPermissionGroup(t.Context(), cachePurgePermissionGroup); has || !known {
		t.Errorf("deny policy: has=%v known=%v, want false true", has, known)
	}
}
