package daemon

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The tests in this file cover two apps on one host where one name is the
// other's plus a dash: "shop" and "shop-eu". Every shop-eu unit name starts
// with "nextdeploy-shop-", so a prefix match alone made each command for
// shop act on shop-eu as well.

const (
	collisionShopUnit   = "nextdeploy-shop-1764700000-abc1234.service"
	collisionShopEUUnit = "nextdeploy-shop-eu-1764800000-def5678.service"
)

// A deploy of shop removes shop's old units, and only those.
func TestRemoveStaleServicesLeavesAppWithLongerNameAlone(t *testing.T) {
	runner := newFakeProcessCommandRunner(nil)
	handler := newStatusFixtureHandler(t, runner,
		"nextdeploy-shop-1764600000-0000000.service", collisionShopUnit, collisionShopEUUnit)

	handler.removeStaleServices("shop", collisionShopUnit)

	units := handler.processManager.systemdDir
	if commandHandlerPathExists(filepath.Join(units, "nextdeploy-shop-1764600000-0000000.service")) {
		t.Error("shop's stale unit was not removed")
	}

	if !commandHandlerPathExists(filepath.Join(units, collisionShopEUUnit)) {
		t.Fatal("deploying shop removed shop-eu's unit")
	}

	for _, call := range runner.recorded() {
		if strings.Contains(call, collisionShopEUUnit) {
			t.Errorf("deploying shop ran %q on shop-eu's unit", call)
		}
	}
}

// With both apps running, shop-eu's unit sorts after shop's ('e' > '1'), so
// findActiveService("shop") used to return it, and a secrets sync for shop
// then pointed shop-eu at shop's env file and restarted it.
func TestSyncAppSecretsLeavesAppWithLongerNameAlone(t *testing.T) {
	handler := newSecretsTestHandler(t)
	runner := newFakeProcessCommandRunner(map[string]processFixtureResult{
		"is-active": {out: "active\n", err: nil},
	})
	handler.processManager = newProcessFixtureManager(t, runner)

	releaseDir := filepath.Join(handler.dirs().apps, "shop", "releases", "1764700000-abc1234")
	writeCommandHandlerFile(t, filepath.Join(releaseDir, "server.js"), "")

	err := os.Symlink(releaseDir, filepath.Join(handler.dirs().apps, "shop", "current"))
	if err != nil {
		t.Fatal(err)
	}

	units := handler.processManager.systemdDir
	shopEnv := handler.renderedEnvPath("shop", "1764700000-abc1234")
	euEnv := handler.renderedEnvPath("shop-eu", "1764800000-def5678")
	euUnit := renderServiceUnit("shop-eu", "/srv/shop-eu", "/usr/local/bin/node server.js", 3002, euEnv, "")
	writeCommandHandlerFile(t, filepath.Join(units, collisionShopUnit),
		renderServiceUnit("shop", releaseDir, "/usr/local/bin/node server.js", 3001, shopEnv, ""))
	writeCommandHandlerFile(t, filepath.Join(units, collisionShopEUUnit), euUnit)

	err = handler.saveSecrets("shop", map[string]string{"DATABASE_URL": "postgres://shop"})
	if err != nil {
		t.Fatal(err)
	}

	err = handler.syncAppSecrets("shop", nil)
	if err != nil {
		t.Fatalf("syncAppSecrets: %v", err)
	}

	if got := readCommandHandlerFile(t, filepath.Join(units, collisionShopEUUnit)); got != euUnit {
		t.Fatalf("a secrets sync for shop rewrote shop-eu's unit:\n%s", got)
	}

	calls := runner.recorded()
	if !slices.Contains(calls, "systemctl restart "+collisionShopUnit) {
		t.Errorf("shop's unit was not restarted; calls = %v", calls)
	}

	for _, call := range calls {
		if strings.HasPrefix(call, "systemctl restart") && strings.Contains(call, collisionShopEUUnit) {
			t.Errorf("a secrets sync for shop restarted shop-eu: %q", call)
		}
	}
}
