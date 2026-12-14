package daemon

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The release dir is writable by the app user. A .env.nextdeploy symlink
// planted there made the root daemon write the secrets through it (and chown
// the target to nextdeploy). The env file now lives in the root-only secret
// store, and a legacy file or link in the release is unlinked, not followed.
func TestRenderEnvFileIgnoresPlantedSymlink(t *testing.T) {
	handler := newSecretsTestHandler(t)

	err := handler.saveSecrets("myapp", map[string]string{"API_KEY": "sekrit"})
	if err != nil {
		t.Fatal(err)
	}

	releaseDir := filepath.Join(t.TempDir(), "100-abc")

	err = os.MkdirAll(releaseDir, 0o750)
	if err != nil {
		t.Fatal(err)
	}

	victim := filepath.Join(t.TempDir(), "etc-passwd")
	writeCommandHandlerFile(t, victim, "root:x:0:0::/root:/bin/bash\n")

	err = os.Symlink(victim, filepath.Join(releaseDir, renderedEnvFileName))
	if err != nil {
		t.Fatal(err)
	}

	err = handler.renderEnvFile("myapp", releaseDir, nil)
	if err != nil {
		t.Fatalf("renderEnvFile: %v", err)
	}

	if got := readSecretsTestFile(t, victim); got != "root:x:0:0::/root:/bin/bash\n" {
		t.Fatalf("victim was written through the planted link: %q", got)
	}

	_, err = os.Lstat(filepath.Join(releaseDir, renderedEnvFileName))
	if !os.IsNotExist(err) {
		t.Errorf("legacy env path in the release still exists (%v)", err)
	}

	envPath := handler.renderedEnvPath("myapp", "100-abc")
	if !strings.HasPrefix(envPath, handler.secretsStoreDir()+string(filepath.Separator)) {
		t.Fatalf("env path %s is outside the secret store", envPath)
	}

	if got := readSecretsTestFile(t, envPath); got != "API_KEY=\"sekrit\"\n" {
		t.Errorf("env file = %q", got)
	}

	for path, want := range map[string]fs.FileMode{
		envPath:               0o600,
		filepath.Dir(envPath): 0o700,
	} {
		info, statErr := os.Lstat(path)
		if statErr != nil {
			t.Fatal(statErr)
		}

		if info.Mode().Perm() != want {
			t.Errorf("%s mode = %v, want %v", path, info.Mode().Perm(), want)
		}
	}
}

// A symlink planted at the rendered path itself (only root can write the
// store, but defense in depth) is replaced by rename, never written through.
func TestRenderEnvFileReplacesLinkAtRenderedPath(t *testing.T) {
	handler := newSecretsTestHandler(t)

	err := handler.saveSecrets("myapp", map[string]string{"A": "1"})
	if err != nil {
		t.Fatal(err)
	}

	envPath := handler.renderedEnvPath("myapp", "r1")

	err = os.MkdirAll(filepath.Dir(envPath), 0o700)
	if err != nil {
		t.Fatal(err)
	}

	victim := filepath.Join(t.TempDir(), "victim")
	writeCommandHandlerFile(t, victim, "keep")

	err = os.Symlink(victim, envPath)
	if err != nil {
		t.Fatal(err)
	}

	err = handler.renderEnvFile("myapp", filepath.Join(t.TempDir(), "r1"), nil)
	if err != nil {
		t.Fatalf("renderEnvFile: %v", err)
	}

	if got := readSecretsTestFile(t, victim); got != "keep" {
		t.Fatalf("victim = %q", got)
	}

	info, err := os.Lstat(envPath)
	if err != nil || !info.Mode().IsRegular() {
		t.Fatalf("rendered path = %v, %v; want a regular file", info, err)
	}
}

// Unsetting the last secret removes the rendered file; it used to keep
// serving the old values.
func TestRenderEnvFileEmptyStoreRemovesStaleFile(t *testing.T) {
	handler := newSecretsTestHandler(t)

	err := handler.saveSecrets("myapp", map[string]string{"A": "1"})
	if err != nil {
		t.Fatal(err)
	}

	releaseDir := filepath.Join(t.TempDir(), "r1")

	err = handler.renderEnvFile("myapp", releaseDir, nil)
	if err != nil {
		t.Fatal(err)
	}

	err = handler.saveSecrets("myapp", map[string]string{})
	if err != nil {
		t.Fatal(err)
	}

	err = handler.renderEnvFile("myapp", releaseDir, nil)
	if err != nil {
		t.Fatal(err)
	}

	_, err = os.Lstat(handler.renderedEnvPath("myapp", "r1"))
	if !os.IsNotExist(err) {
		t.Errorf("stale env file still present (%v)", err)
	}
}

// Units written before the move point EnvironmentFile= into the release dir.
// A secrets sync rewrites that line before restarting the unit.
func TestMigrateLegacyEnvFileLine(t *testing.T) {
	manager := newProcessFixtureManager(t, newFakeProcessCommandRunner(nil))
	unit := renderServiceUnit("shop", "/srv/r1", "/usr/local/bin/node server.js", 3001, "", "")
	unit = strings.Replace(unit, "EnvironmentFile=-\n", "EnvironmentFile=-/srv/r1/.env.nextdeploy\n", 1)
	unitPath := filepath.Join(manager.systemdDir, "nextdeploy-shop-1764700001-r1.service")
	writeCommandHandlerFile(t, unitPath, unit)

	changed, err := manager.MigrateEnvFileLine("nextdeploy-shop-1764700001-r1.service", "/secrets/rendered/shop/r1.env")
	if err != nil || !changed {
		t.Fatalf("MigrateEnvFileLine = %v, %v", changed, err)
	}

	got := readSecretsTestFile(t, unitPath)
	if !strings.Contains(got, "EnvironmentFile=-/secrets/rendered/shop/r1.env\n") || strings.Contains(got, ".env.nextdeploy") {
		t.Fatalf("unit not migrated:\n%s", got)
	}

	changed, err = manager.MigrateEnvFileLine("nextdeploy-shop-1764700001-r1.service", "/secrets/rendered/shop/r1.env")
	if err != nil || changed {
		t.Fatalf("second MigrateEnvFileLine = %v, %v; want no change", changed, err)
	}
}

// Upgrading from an older daemon leaves DOPPLER_TOKEN in <release>/.env.nextdeploy.
// Running secrets set/unset before the next ship must carry that token into the
// secret store instead of unlinking it and restarting doppler run without one.
func TestSyncAppSecretsPreservesLegacyDopplerToken(t *testing.T) {
	handler := newSecretsTestHandler(t)
	handler.processManager = newProcessFixtureManager(t, newFakeProcessCommandRunner(nil))

	releaseDir := filepath.Join(handler.dirs().apps, "shop", "releases", "r1")
	writeCommandHandlerFile(t, filepath.Join(releaseDir, renderedEnvFileName), "DOPPLER_TOKEN=\"dp.st.legacy\"\n")

	err := os.Symlink(releaseDir, filepath.Join(handler.dirs().apps, "shop", "current"))
	if err != nil {
		t.Fatal(err)
	}

	unit := renderServiceUnit("shop", releaseDir, "/usr/local/bin/doppler run -- /usr/local/bin/node server.js", 3001, "", "")
	unit = strings.Replace(unit, "EnvironmentFile=-\n", "EnvironmentFile=-"+filepath.Join(releaseDir, renderedEnvFileName)+"\n", 1)
	writeCommandHandlerFile(t, filepath.Join(handler.processManager.systemdDir, "nextdeploy-shop-1764700001-r1.service"), unit)

	err = handler.saveSecrets("shop", map[string]string{"API_KEY": "fresh"})
	if err != nil {
		t.Fatal(err)
	}

	err = handler.syncAppSecrets("shop", nil)
	if err != nil {
		t.Fatalf("syncAppSecrets: %v", err)
	}

	got := readSecretsTestFile(t, handler.renderedEnvPath("shop", "r1"))
	if !strings.Contains(got, `DOPPLER_TOKEN="dp.st.legacy"`) || !strings.Contains(got, `API_KEY="fresh"`) {
		t.Fatalf("rendered env lost legacy DOPPLER_TOKEN or secret:\n%s", got)
	}

	_, err = os.Lstat(filepath.Join(releaseDir, renderedEnvFileName))
	if !os.IsNotExist(err) {
		t.Errorf("legacy env file still exists after migration (%v)", err)
	}
}

// legacyDopplerToken must never follow a symlink planted by the app user
// inside the release directory.
func TestLegacyDopplerTokenIgnoresSymlink(t *testing.T) {
	releaseDir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret")
	writeCommandHandlerFile(t, outside, "DOPPLER_TOKEN=\"stolen\"\n")

	err := os.Symlink(outside, filepath.Join(releaseDir, renderedEnvFileName))
	if err != nil {
		t.Fatal(err)
	}

	if got := legacyDopplerToken(releaseDir); got != "" {
		t.Fatalf("legacyDopplerToken followed symlink and read %q", got)
	}

	if got := legacyDopplerToken(filepath.Join(releaseDir, "missing")); got != "" {
		t.Fatalf("missing releaseDir = %q, want empty", got)
	}
}

// systemd lets EnvironmentFile= override Environment=, so a secret named
// HOSTNAME=0.0.0.0 would make a standalone server listen on every interface
// and bypass Caddy, and PORT would move it off the port Caddy routes to.
func TestRenderEnvFileDropsUnitReservedKeys(t *testing.T) {
	handler := newSecretsTestHandler(t)

	err := handler.saveSecrets("myapp", map[string]string{
		"API_KEY":  "sekrit",
		"HOSTNAME": "0.0.0.0",
		"PORT":     "80",
	})
	if err != nil {
		t.Fatal(err)
	}

	releaseDir := filepath.Join(t.TempDir(), "100-abc")

	err = handler.renderEnvFile("myapp", releaseDir, map[string]string{"PORT": "81"})
	if err != nil {
		t.Fatalf("renderEnvFile: %v", err)
	}

	got := readSecretsTestFile(t, handler.renderedEnvPath("myapp", "100-abc"))
	if got != "API_KEY=\"sekrit\"\n" {
		t.Errorf("env file = %q, want only API_KEY", got)
	}
}
