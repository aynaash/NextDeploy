package daemon

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// errFailingReader is what failingReader returns from Read.
var errFailingReader = errors.New("read failed")

// failingReader is an io.Reader whose Read always fails.
type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errFailingReader }

// closeForTest closes closer at the end of a test, reporting a failure.
func closeForTest(t *testing.T, closer io.Closer) {
	t.Helper()

	err := closer.Close()
	if err != nil {
		t.Error(err)
	}
}

// blockingFile writes a regular file at path so that path cannot be used as
// a directory.
func blockingFile(t *testing.T, path string) {
	t.Helper()

	writeCommandHandlerFile(t, path, "not a directory")
}

// nonEmptyDir creates a directory at path holding one file, so neither
// remove nor rename-over can replace it.
func nonEmptyDir(t *testing.T, path string) {
	t.Helper()

	writeCommandHandlerFile(t, filepath.Join(path, "keep"), "x")
}

func TestWriteRootOnlyFileFailures(t *testing.T) {
	base := t.TempDir()
	blocker := filepath.Join(base, "file")
	blockingFile(t, blocker)

	err := writeRootOnlyFile(filepath.Join(blocker, "sub", "x.env"), []byte("A=1"))
	if err == nil || !strings.Contains(err.Error(), "create") {
		t.Errorf("parent is a file: err = %v", err)
	}

	target := filepath.Join(base, "taken")
	nonEmptyDir(t, target)

	err = writeRootOnlyFile(target, []byte("A=1"))
	if err == nil {
		t.Error("rename over a non-empty directory should fail")
	}

	entries, err := os.ReadDir(base)
	if err != nil {
		t.Fatal(err)
	}

	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".env-") {
			t.Errorf("temp file %s left behind", entry.Name())
		}
	}
}

func TestWriteRootOnlyFileUnwritableDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}

	dir := filepath.Join(t.TempDir(), "ro")

	err := os.Mkdir(dir, 0o500)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		// #nosec G302 -- restore so t.TempDir can clean up.
		chmodErr := os.Chmod(dir, 0o700)
		if chmodErr != nil {
			t.Error(chmodErr)
		}
	})

	err = writeRootOnlyFile(filepath.Join(dir, "x.env"), []byte("A=1"))
	if err == nil {
		t.Error("CreateTemp in a read-only dir should fail")
	}
}

func TestRenderEnvFileEmptyStoreCannotRemoveStalePath(t *testing.T) {
	handler := newSecretsTestHandler(t)
	releaseDir := filepath.Join(t.TempDir(), "r1")
	nonEmptyDir(t, handler.renderedEnvPath("myapp", "r1"))

	err := handler.renderEnvFile("myapp", releaseDir, nil)
	if err == nil || !strings.Contains(err.Error(), "remove stale") {
		t.Errorf("err = %v, want a remove stale failure", err)
	}
}

func TestRemoveLegacyEnvFileLogsFailure(t *testing.T) {
	captured := captureCommandHandlerLog(t)
	releaseDir := t.TempDir()
	nonEmptyDir(t, filepath.Join(releaseDir, renderedEnvFileName))

	removeLegacyEnvFile(releaseDir)

	if !strings.Contains(captured.String(), "remove legacy") {
		t.Errorf("log = %s", captured.String())
	}
}

func TestSyncAppSecretsRenderFailure(t *testing.T) {
	handler := newSecretsTestHandler(t)
	release := filepath.Join(handler.dirs().apps, "myapp", "releases", "r1")
	writeCommandHandlerFile(t, filepath.Join(release, "server.js"), "x")

	err := os.Symlink(release, filepath.Join(handler.dirs().apps, "myapp", "current"))
	if err != nil {
		t.Fatal(err)
	}

	err = handler.saveSecrets("myapp", map[string]string{"A": "1"})
	if err != nil {
		t.Fatal(err)
	}

	// The rendered env path is taken by a directory: rendering fails before
	// any unit is looked up.
	nonEmptyDir(t, handler.renderedEnvPath("myapp", "r1"))

	err = handler.syncAppSecrets("myapp", nil)
	if err == nil {
		t.Fatal("syncAppSecrets should fail when the env file cannot be written")
	}
}

func TestEnsureReleasePermissionsLogsChownFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can chown to anyone")
	}

	captured := captureCommandHandlerLog(t)
	release := t.TempDir()
	writeCommandHandlerFile(t, filepath.Join(release, "server.js"), "x")

	// uid 0 cannot be given away by a non-root process; modes are still
	// normalised.
	ensureReleasePermissions(release, &serviceOwner{uid: 0, gid: 0})

	if !strings.Contains(captured.String(), "chown") {
		t.Errorf("log = %s", captured.String())
	}

	if got := modeOf(t, filepath.Join(release, "server.js")); got != 0o640 {
		t.Errorf("server.js mode = %o, want 640", got)
	}
}

func TestSecureAppDirChownFailureIsLogged(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can chown to root")
	}

	captured := captureCommandHandlerLog(t)
	appDir := t.TempDir()

	err := os.Mkdir(filepath.Join(appDir, "releases"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = secureAppDirs(appDir, &serviceOwner{uid: os.Getuid(), gid: 0})
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(captured.String(), "chown") {
		t.Errorf("log = %s", captured.String())
	}
}

func TestReleaseOwnerOverride(t *testing.T) {
	handler := new(CommandHandler)
	handler.serviceOwner = ownAccount()

	if got := handler.releaseOwner(); got != handler.serviceOwner {
		t.Errorf("releaseOwner = %v, want the override", got)
	}
}

func TestWriteFileInRootFailures(t *testing.T) {
	dir := t.TempDir()

	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { closeForTest(t, root) })

	// A stale temp file from a crashed run is replaced.
	stale := fmt.Sprintf(".nd-tmp-%d-a.js", os.Getpid())
	writeCommandHandlerFile(t, filepath.Join(dir, stale), "stale")

	err = writeFileInRoot(root, "a.js", strings.NewReader("fresh"), staticFileMode)
	if err != nil {
		t.Fatal(err)
	}

	if got := readString(t, filepath.Join(dir, "a.js")); got != "fresh" {
		t.Errorf("a.js = %q", got)
	}

	err = writeFileInRoot(root, "b.js", failingReader{}, 0o600)
	if !errors.Is(err, errFailingReader) {
		t.Errorf("failing reader err = %v", err)
	}

	nonEmptyDir(t, filepath.Join(dir, "c.js"))

	err = writeFileInRoot(root, "c.js", strings.NewReader("x"), 0o600)
	if err == nil || !strings.Contains(err.Error(), "rename into") {
		t.Errorf("rename over a directory err = %v", err)
	}

	err = writeFileInRoot(root, "missing/d.js", strings.NewReader("x"), staticFileMode)
	if err == nil || !strings.Contains(err.Error(), "create") {
		t.Errorf("missing parent err = %v", err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".nd-tmp-") {
			t.Errorf("temp file %s left behind", entry.Name())
		}
	}
}

func TestCopyStaticEntryFailures(t *testing.T) {
	sourceDir := t.TempDir()
	publishedDir := t.TempDir()
	writeCommandHandlerFile(t, filepath.Join(sourceDir, "chunks", "a.js"), "js")
	blockingFile(t, filepath.Join(publishedDir, "chunks"))

	source, err := os.OpenRoot(sourceDir)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { closeForTest(t, source) })

	published, err := os.OpenRoot(publishedDir)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { closeForTest(t, published) })

	entries, err := os.ReadDir(sourceDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("entries = %v, %v", entries, err)
	}

	err = copyStaticEntry(source, published, "chunks", entries[0])
	if err == nil || !strings.Contains(err.Error(), "create chunks") {
		t.Errorf("directory over a file err = %v", err)
	}

	err = copyStaticFile(source, published, "chunks/gone.js")
	if err == nil || !strings.Contains(err.Error(), "open chunks/gone.js") {
		t.Errorf("missing source file err = %v", err)
	}
}

func TestSyncSharedStaticUnusableTarget(t *testing.T) {
	root := t.TempDir()
	release := filepath.Join(root, "release")
	writeCommandHandlerFile(t, filepath.Join(release, ".next", "static", "a.js"), "js")

	shared := filepath.Join(root, "shared_static")
	blockingFile(t, shared)

	err := syncSharedStatic(release, ".next/static", shared)
	if err == nil {
		t.Error("shared static path taken by a file should fail")
	}

	err = syncSharedStatic(filepath.Join(root, "absent"), ".next/static", filepath.Join(root, "s2"))
	if err == nil || !strings.Contains(err.Error(), "open release") {
		t.Errorf("missing release err = %v", err)
	}
}

func TestReplayGuardPersistenceFailuresAreLogged(t *testing.T) {
	captured := captureCommandHandlerLog(t)
	base := t.TempDir()

	// The nonce file is a directory: it cannot be read on load.
	dirPath := filepath.Join(base, "nonces-dir")
	nonEmptyDir(t, dirPath)

	_ = NewPersistentReplayGuard(time.Minute, dirPath)

	if !strings.Contains(captured.String(), "read replay nonces") {
		t.Errorf("log after load = %s", captured.String())
	}

	// Its parent is a file: it cannot be written either.
	blocker := filepath.Join(base, "file")
	blockingFile(t, blocker)

	guard := NewPersistentReplayGuard(time.Minute, filepath.Join(blocker, "nonces.json"))

	err := guard.Check(time.Now().Unix(), "nonce-1")
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(captured.String(), "persist replay nonces") {
		t.Errorf("log after check = %s", captured.String())
	}
}

// syncSecretsFixture deploys release r1 of myapp with a unit written by an
// older daemon (EnvironmentFile= in the release dir) and one stored secret.
func syncSecretsFixture(t *testing.T, results map[string]processFixtureResult) (*CommandHandler, *fakeProcessCommandRunner) {
	t.Helper()

	handler := newSecretsTestHandler(t)
	runner := newFakeProcessCommandRunner(results)
	handler.processManager = newProcessFixtureManager(t, runner)

	release := filepath.Join(handler.dirs().apps, "myapp", "releases", "r1")
	writeCommandHandlerFile(t, filepath.Join(release, "server.js"), "x")

	err := os.Symlink(release, filepath.Join(handler.dirs().apps, "myapp", "current"))
	if err != nil {
		t.Fatal(err)
	}

	err = handler.saveSecrets("myapp", map[string]string{"A": "1"})
	if err != nil {
		t.Fatal(err)
	}

	unit := renderServiceUnit("myapp", release, "/usr/local/bin/node server.js", 3001, "", "")
	unit = strings.Replace(unit, "EnvironmentFile=-\n", "EnvironmentFile=-"+filepath.Join(release, ".env.nextdeploy")+"\n", 1)
	writeCommandHandlerFile(t, filepath.Join(handler.processManager.systemdDir, "nextdeploy-myapp-1764700001-r1.service"), unit)

	return handler, runner
}

func TestSyncAppSecretsMigratesUnitAndRestarts(t *testing.T) {
	captureCommandHandlerLog(t)

	handler, runner := syncSecretsFixture(t, nil)

	err := handler.syncAppSecrets("myapp", nil)
	if err != nil {
		t.Fatal(err)
	}

	calls := strings.Join(runner.recorded(), "\n")
	for _, want := range []string{"daemon-reload", "restart nextdeploy-myapp-1764700001-r1.service"} {
		if !strings.Contains(calls, want) {
			t.Errorf("calls lack %q:\n%s", want, calls)
		}
	}

	unit := readString(t, filepath.Join(handler.processManager.systemdDir, "nextdeploy-myapp-1764700001-r1.service"))
	if !strings.Contains(unit, "EnvironmentFile=-"+handler.renderedEnvPath("myapp", "r1")) {
		t.Errorf("unit not migrated:\n%s", unit)
	}
}

func TestSyncAppSecretsReloadFailure(t *testing.T) {
	captureCommandHandlerLog(t)

	handler, runner := syncSecretsFixture(t, map[string]processFixtureResult{
		"daemon-reload": {out: "boom", err: errFailingReader},
	})

	err := handler.syncAppSecrets("myapp", nil)
	if !errors.Is(err, errFailingReader) {
		t.Fatalf("err = %v, want the reload failure", err)
	}

	if strings.Contains(strings.Join(runner.recorded(), "\n"), "restart") {
		t.Error("the unit must not be restarted after a failed reload")
	}
}

func TestSyncAppSecretsUnreadableUnit(t *testing.T) {
	captureCommandHandlerLog(t)

	handler, _ := syncSecretsFixture(t, nil)
	unitPath := filepath.Join(handler.processManager.systemdDir, "nextdeploy-myapp-1764700001-r1.service")

	err := os.Remove(unitPath)
	if err != nil {
		t.Fatal(err)
	}

	nonEmptyDir(t, unitPath)

	err = handler.syncAppSecrets("myapp", nil)
	if err == nil || !strings.Contains(err.Error(), "read unit") {
		t.Fatalf("err = %v, want a read unit failure", err)
	}
}

func TestForceKillLogsFailures(t *testing.T) {
	captured := captureCommandHandlerLog(t)
	manager := newProcessFixtureManager(t, newFakeProcessCommandRunner(map[string]processFixtureResult{
		"kill": {out: "no such process", err: errFailingReader},
	}))

	manager.forceKill(t.Context(), "systemctl", "x.service")

	if !strings.Contains(captured.String(), "systemctl kill --signal=SIGKILL x.service failed") {
		t.Errorf("log = %s, want the failed systemd kill reported", captured.String())
	}
}

func TestRenderedEnvDirOverride(t *testing.T) {
	manager := new(ProcessManager)
	manager.envDir = "/custom/rendered"

	if got := manager.renderedEnvDir(); got != "/custom/rendered" {
		t.Errorf("renderedEnvDir = %q", got)
	}
}

func TestWriteSidecarPortTempFailures(t *testing.T) {
	dir := t.TempDir()

	closed, err := os.Create(filepath.Clean(filepath.Join(dir, "closed")))
	if err != nil {
		t.Fatal(err)
	}

	err = closed.Close()
	if err != nil {
		t.Fatal(err)
	}

	err = writeSidecarPortTemp(closed, 3001)
	if err == nil || !strings.Contains(err.Error(), "permissions") {
		t.Errorf("closed file err = %v", err)
	}

	writeCommandHandlerFile(t, filepath.Join(dir, "ro"), "")

	readOnly, err := os.Open(filepath.Clean(filepath.Join(dir, "ro")))
	if err != nil {
		t.Fatal(err)
	}

	// writeSidecarPortTemp closes the file on failure.
	err = writeSidecarPortTemp(readOnly, 3001)
	if err == nil || !strings.Contains(err.Error(), "write sidecar port file") {
		t.Errorf("read-only file err = %v", err)
	}
}
