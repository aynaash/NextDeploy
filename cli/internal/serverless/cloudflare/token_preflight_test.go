package cloudflare

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v3/shared/config"
)

const (
	permTestAccount  = "/accounts/" + providerTestAccountID
	permTestScripts  = "GET " + permTestAccount + "/workers/scripts"
	permTestR2       = "GET " + permTestAccount + "/r2/buckets"
	permTestD1       = "GET " + permTestAccount + "/d1/database"
	permTestKV       = "GET " + permTestAccount + "/storage/kv/namespaces"
	permTestZones    = "GET /zones"
	permTestDetails  = "GET /user/tokens/tok-1"
	permTestDomain   = "example.com"
	permTestDenyCode = 10000
)

// permTestOK answers a list probe with an empty list.
func permTestOK() providerFakeRoute { return providerStatic(providerCFOK([]any{})) }

// permTestDenied answers like a token without the permission.
func permTestDenied() providerFakeRoute {
	return providerStatic(providerCFError(http.StatusForbidden, permTestDenyCode, "Authentication error"))
}

// permTestZone answers the zone list with example.com.
func permTestZone() providerFakeRoute {
	return providerStatic(providerCFOK([]any{map[string]any{"id": "zone-1", "name": permTestDomain}}))
}

// permTestPolicies answers the token's own details with these permission groups.
func permTestPolicies(groups ...string) providerFakeRoute {
	list := make([]any, 0, len(groups))
	for _, group := range groups {
		list = append(list, map[string]any{"name": group})
	}

	return providerStatic(providerCFOK(map[string]any{
		"policies": []any{map[string]any{"effect": "allow", "permission_groups": list}},
	}))
}

// permTestConfig is a production config using D1 and KV, with a domain.
func permTestConfig() *config.NextDeployConfig {
	cfg := newProviderTestConfig("")
	cfg.App.Domain.Name = permTestDomain
	cfBlock := newProviderTestCloudflareConfig(cfg)
	cfBlock.Bindings = new(config.CFBindings)
	cfBlock.Bindings.D1 = []config.CFD1Binding{{Name: "DB", ID: "d1-id", Ref: ""}}
	cfBlock.Bindings.KV = []config.CFKVBinding{{Name: "KV", NamespaceID: "kv-id", IDAlias: "", Ref: ""}}

	return cfg
}

// permTestRoutes is a token that can do everything permTestConfig needs.
func permTestRoutes() map[string]providerFakeRoute {
	return map[string]providerFakeRoute{
		permTestScripts: permTestOK(),
		permTestR2:      permTestOK(),
		permTestD1:      permTestOK(),
		permTestKV:      permTestOK(),
		permTestZones:   permTestZone(),
		permTestDetails: permTestPolicies("Workers Scripts Write", cachePurgePermissionGroup),
	}
}

func permTestCheck(
	t *testing.T, routes map[string]providerFakeRoute, cfg *config.NextDeployConfig,
) (logs string, err error) {
	t.Helper()

	_, srv := newProviderFakeCF(t, routes)
	provider, buf := newProviderTestProvider(t, srv)
	provider.apiTokenID = "tok-1"

	err = provider.CheckPermissions(t.Context(), cfg)

	return buf.String(), err
}

func TestCheckPermissions_AllGranted(t *testing.T) {
	_, err := permTestCheck(t, permTestRoutes(), permTestConfig())
	if err != nil {
		t.Fatalf("err = %v", err)
	}
}

// A token without D1 or Cache Purge fails before the build, naming each
// permission and the config that needs it (#173).
func TestCheckPermissions_NamesEachMissingPermission(t *testing.T) {
	routes := permTestRoutes()
	routes[permTestD1] = permTestDenied()
	routes[permTestDetails] = permTestPolicies("Workers Scripts Write")

	_, err := permTestCheck(t, routes, permTestConfig())
	if !errors.Is(err, errCFTokenMissingPermissions) {
		t.Fatalf("err = %v, want errCFTokenMissingPermissions", err)
	}

	msg := err.Error()
	for _, want := range []string{
		"Account → D1 → Edit (bindings.d1 / resources.d1)",
		"Zone → Cache Purge → Purge for example.com",
		"cache_purge.strategy: none",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("message lacks %q:\n%s", want, msg)
		}
	}

	if strings.Contains(msg, "KV") || strings.Contains(msg, "R2") {
		t.Errorf("named a permission the token has:\n%s", msg)
	}
}

func TestCheckPermissions_ZoneNotVisible(t *testing.T) {
	routes := permTestRoutes()
	routes[permTestZones] = permTestOK()

	_, err := permTestCheck(t, routes, permTestConfig())
	if !errors.Is(err, errCFTokenMissingPermissions) || !strings.Contains(err.Error(), "Zone → Zone → Read") {
		t.Fatalf("err = %v", err)
	}
}

// A token that can't read its own policies can't be checked for Cache Purge;
// that is a note, not a failure.
func TestCheckPermissions_UnreadablePoliciesOnlyNote(t *testing.T) {
	routes := permTestRoutes()
	routes[permTestDetails] = permTestDenied()

	logs, err := permTestCheck(t, routes, permTestConfig())
	if err != nil || !strings.Contains(logs, "can't read its own permissions") {
		t.Fatalf("err = %v, logs:\n%s", err, logs)
	}
}

// A probe that fails for another reason doesn't block the deploy.
func TestCheckPermissions_ServerErrorOnlyWarns(t *testing.T) {
	routes := permTestRoutes()
	routes[permTestR2] = providerStatic(providerCFError(http.StatusInternalServerError, permTestDenyCode, "boom"))

	logs, err := permTestCheck(t, routes, permTestConfig())
	if err != nil || !strings.Contains(logs, "Could not check the token's Account → Workers R2 Storage → Edit") {
		t.Fatalf("err = %v, logs:\n%s", err, logs)
	}
}

// Only what the config uses is checked: no D1/KV probes without D1/KV, and a
// preview environment never touches the zone.
func TestCheckPermissions_OnlyWhatTheConfigUses(t *testing.T) {
	_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
		permTestScripts: permTestOK(),
		permTestR2:      permTestOK(),
	})
	provider, _ := newProviderTestProvider(t, srv)
	provider.environment = "pr-1"

	cfg := newProviderTestConfig("pr-1")
	cfg.App.Domain.Name = permTestDomain

	err := provider.CheckPermissions(t.Context(), cfg)
	if err != nil {
		t.Fatalf("err = %v", err)
	}

	cacheOff := permTestConfig()
	cfBlock := providerCloudflareBlock(cacheOff)
	cfBlock.CachePurge = new(config.CFCachePurge)
	cfBlock.CachePurge.Strategy = cachePurgeModeNone

	routes := permTestRoutes()
	routes[permTestDetails] = permTestPolicies("Workers Scripts Write")

	_, err = permTestCheck(t, routes, cacheOff)
	if err != nil {
		t.Fatalf("cache_purge.strategy none needs no Cache Purge: %v", err)
	}
}
