package cmd

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// TestCacheInitThroughCobra runs `cache init` the way a user does, then
// again: the second run says nothing changed.
func TestCacheInitThroughCobra(t *testing.T) {
	chdirWithNextDeployYAML(t, fleetTestYAML)

	run := func() string {
		root := newRootCmd()
		root.SetArgs([]string{cacheCmdName, cacheInitCmdName})

		var err error

		stdout, _ := captureCmdStreams(t, func() { err = root.Execute() })
		if err != nil {
			t.Fatalf("cache init: %v\n%s", err, stdout)
		}

		return stdout
	}

	stdout := run()
	if !strings.Contains(stdout, "Set deployment.shared_cache: redis in nextdeploy.yml") {
		t.Errorf("first run:\n%s", stdout)
	}

	stdout = run()
	if !strings.Contains(stdout, "already redis in nextdeploy.yml; nothing changed") {
		t.Errorf("second run:\n%s", stdout)
	}
}

// TestCacheInitWriteFailures reports a closed stdout or stderr instead of
// exiting cleanly.
func TestCacheInitWriteFailures(t *testing.T) {
	chdirWithNextDeployYAML(t, fleetTestYAML)

	err := runCacheInit(logsTestFailWriter{}, logsTestFailWriter{}, cacheInitOptions{json: false})
	if !errors.Is(err, errLogsTestWrite) || !strings.Contains(err.Error(), "write cache init report") {
		t.Errorf("text: %v", err)
	}

	err = runCacheInit(logsTestFailWriter{}, logsTestFailWriter{}, cacheInitOptions{json: true})
	if !errors.Is(err, errLogsTestWrite) || !strings.Contains(err.Error(), "encode cache init JSON") {
		t.Errorf("json: %v", err)
	}

	chdirWithNextDeployYAML(t, remoteTestCloudflareYAML)

	err = runCacheInit(logsTestFailWriter{}, logsTestFailWriter{}, cacheInitOptions{json: false})
	if !errors.Is(err, errLogsTestWrite) || !strings.Contains(err.Error(), "write cache init error") {
		t.Errorf("stderr: %v", err)
	}
}

// TestWriteSharedCacheRedisFailures leaves nextdeploy.yml as it was, and no
// temp file beside it, whatever step fails.
func TestWriteSharedCacheRedisFailures(t *testing.T) {
	dir := t.TempDir()

	err := writeSharedCacheRedis(filepath.Join(dir, "missing.yml"))
	if !errors.Is(err, os.ErrNotExist) || !strings.HasPrefix(err.Error(), "stat ") {
		t.Errorf("missing: %v", err)
	}

	err = writeSharedCacheRedis(dir)
	if err == nil || !strings.HasPrefix(err.Error(), "read ") {
		t.Errorf("a directory: %v", err)
	}

	broken := filepath.Join(dir, "broken.yml")
	writeTestFile(t, broken, "deployment: [\n")

	err = writeSharedCacheRedis(broken)
	if err == nil || !strings.Contains(err.Error(), "parse nextdeploy.yml") {
		t.Errorf("not YAML: %v", err)
	}

	// Valid YAML that nextdeploy.yml's strict decoder refuses: the edit is
	// checked before it replaces the file, and the temp file is removed.
	unknown := filepath.Join(dir, "unknown.yml")
	original := fleetTestYAML + "bogus_key: 1\n"
	writeTestFile(t, unknown, original)

	err = writeSharedCacheRedis(unknown)
	if !errors.Is(err, errCacheEditCheck) {
		t.Errorf("edit check: %v", err)
	}

	data, readErr := os.ReadFile(filepath.Clean(unknown))
	if readErr != nil || string(data) != original {
		t.Errorf("file changed: %q %v", data, readErr)
	}

	_, statErr := os.Stat(filepath.Join(dir, ".unknown.yml.cache-init"))
	if !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("temp file left behind: %v", statErr)
	}
}

// TestWriteSharedCacheRedisReadOnlyDir can't write the temp file and says where.
func TestWriteSharedCacheRedisReadOnlyDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}

	dir := t.TempDir()
	path := filepath.Join(dir, config.ConfigFile)
	writeTestFile(t, path, fleetTestYAML)

	err := os.Chmod(dir, 0o500) //nolint:gosec // G302: a directory needs its search bit; 0600 would not do.
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		chmodErr := os.Chmod(dir, 0o700) //nolint:gosec // G302: restore the temp dir so t.TempDir can remove it.
		if chmodErr != nil {
			t.Error(chmodErr)
		}
	})

	err = writeSharedCacheRedis(path)
	if !errors.Is(err, os.ErrPermission) || !strings.Contains(err.Error(), ".nextdeploy.yml.cache-init") {
		t.Errorf("err = %v", err)
	}
}

func TestCheckEditedConfig(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	err := checkEditedConfig(filepath.Join(dir, "missing.yml"))
	if !errors.Is(err, errCacheEditCheck) {
		t.Errorf("missing: %v", err)
	}

	plain := filepath.Join(dir, "plain.yml")

	err = os.WriteFile(plain, []byte(fleetTestYAML), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	// Loads, but the cache is not on: the edit did not take.
	err = checkEditedConfig(plain)
	if !errors.Is(err, errCacheEditCheck) {
		t.Errorf("no shared_cache: %v", err)
	}
}

func TestRemoveIfPresent(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	file := filepath.Join(dir, "tmp")

	err := os.WriteFile(file, nil, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = removeIfPresent(file)
	if err != nil {
		t.Errorf("present: %v", err)
	}

	_, err = os.Stat(file)
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("file still there: %v", err)
	}

	// Already gone is fine.
	err = removeIfPresent(file)
	if err != nil {
		t.Errorf("absent: %v", err)
	}

	// Anything else is reported.
	full := filepath.Join(dir, "full")

	err = os.MkdirAll(filepath.Join(full, "child"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = removeIfPresent(full)
	if err == nil || !strings.HasPrefix(err.Error(), "remove ") {
		t.Errorf("non-empty dir: %v", err)
	}
}

// TestSetSharedCacheRedisLastLine adds the key under a `deployment:` that is
// the file's last line, with no newline after it.
func TestSetSharedCacheRedisLastLine(t *testing.T) {
	t.Parallel()

	got, err := setSharedCacheRedis([]byte("app:\n  name: shop\ndeployment:"))
	if err != nil || string(got) != "app:\n  name: shop\ndeployment:\n  shared_cache: redis\n" {
		t.Errorf("got %q, %v", got, err)
	}
}
