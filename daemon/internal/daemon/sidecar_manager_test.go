package daemon

import (
	"errors"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

// sidecarManagerTestNodePort is any valid port; these tests never proxy.
const sidecarManagerTestNodePort = 3999

func sidecarManagerTestMeta() *nextcore.NextCorePayload {
	meta := new(nextcore.NextCorePayload)
	meta.DistDir = ".next"
	meta.GoSidecar = new(config.GoSidecarConfig)
	meta.GoSidecar.Enabled = true

	return meta
}

// newSidecarManagerForTest returns a quiet manager over a temp apps root and
// shuts every sidecar down when the test ends.
func newSidecarManagerForTest(t *testing.T) *SidecarManager {
	t.Helper()

	manager := newSidecarManagerAt(t.TempDir())
	manager.SetLogger(log.New(io.Discard, "", 0))
	t.Cleanup(manager.Shutdown)

	return manager
}

// sidecarManagerTestRelease creates an empty release with a .next dir.
func sidecarManagerTestRelease(t *testing.T, appsRoot, appName, releaseID string) string {
	t.Helper()

	release := filepath.Join(appsRoot, appName, "releases", releaseID)

	err := os.MkdirAll(filepath.Join(release, ".next"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	return release
}

func TestSidecarManagerUpsertRejectsBadInput(t *testing.T) {
	manager := newSidecarManagerForTest(t)
	release := sidecarManagerTestRelease(t, manager.appsRoot, "app", "r1")

	_, err := manager.Upsert("../app", release, "", sidecarManagerTestNodePort, sidecarManagerTestMeta())
	if err == nil {
		t.Error("traversal app name accepted")
	}

	_, err = manager.Upsert("app", release, "", sidecarManagerTestNodePort, nil)
	if !errors.Is(err, errSidecarMetaRequired) {
		t.Errorf("nil meta err = %v", err)
	}

	_, err = manager.Upsert("app", filepath.Join(release, "absent"), "", sidecarManagerTestNodePort,
		sidecarManagerTestMeta())
	if err == nil {
		t.Error("release without a dist dir accepted")
	}
}

func TestSidecarManagerStopStopsEveryRelease(t *testing.T) {
	manager := newSidecarManagerForTest(t)

	for _, releaseID := range []string{"r1", "r2"} {
		release := sidecarManagerTestRelease(t, manager.appsRoot, "app", releaseID)

		_, err := manager.Upsert("app", release, "", sidecarManagerTestNodePort, sidecarManagerTestMeta())
		if err != nil {
			t.Fatal(err)
		}
	}

	other := sidecarManagerTestRelease(t, manager.appsRoot, "other", "r1")

	_, err := manager.Upsert("other", other, "", sidecarManagerTestNodePort, sidecarManagerTestMeta())
	if err != nil {
		t.Fatal(err)
	}

	err = manager.Stop("app")
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}

	manager.mu.Lock()
	remaining := len(manager.instances)
	manager.mu.Unlock()

	if remaining != 1 {
		t.Errorf("instances after Stop = %d, want only the other app's", remaining)
	}

	err = manager.Stop("never-started")
	if err != nil {
		t.Errorf("Stop of an unknown app: %v", err)
	}

	err = manager.StopRelease("app", filepath.Join(manager.appsRoot, "app", "releases", "r1"))
	if err != nil {
		t.Errorf("StopRelease of a stopped release: %v", err)
	}
}

func TestSidecarManagerUpsertFailsWhenAppsRootIsAFile(t *testing.T) {
	root := t.TempDir()
	release := sidecarManagerTestRelease(t, root, "app", "r1")

	blocker := filepath.Join(t.TempDir(), "file")

	err := os.WriteFile(blocker, []byte("x"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	manager := newSidecarManagerAt(blocker)
	manager.SetLogger(log.New(io.Discard, "", 0))
	t.Cleanup(manager.Shutdown)

	_, err = manager.Upsert("app", release, "", sidecarManagerTestNodePort, sidecarManagerTestMeta())
	if err == nil {
		t.Fatal("expected an error when the apps root is not a directory")
	}
}

func TestSidecarManagerSetLoggerNilFallsBackToDefault(t *testing.T) {
	manager := newSidecarManagerAt(t.TempDir())
	manager.SetLogger(nil)

	if manager.logger != log.Default() {
		t.Error("nil logger must fall back to log.Default()")
	}
}

func TestManagedSidecarServeHTTP(t *testing.T) {
	instance := newManagedSidecar("app", "/r1", 1234, nil)

	health := httptest.NewRecorder()
	instance.ServeHTTP(health, httptest.NewRequestWithContext(t.Context(), http.MethodGet, sidecarHealthURI, http.NoBody))

	if health.Code != http.StatusOK {
		t.Errorf("health = %d, want 200", health.Code)
	}

	initializing := httptest.NewRecorder()
	instance.ServeHTTP(initializing, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody))

	if initializing.Code != http.StatusServiceUnavailable {
		t.Errorf("no handler = %d, want 503", initializing.Code)
	}

	if instance.server.Handler != instance || instance.server.ReadHeaderTimeout != sidecarReadHeaderTimeout {
		t.Error("server is not wired to the instance with the sidecar timeouts")
	}
}

func TestReadSidecarPort(t *testing.T) {
	dir := t.TempDir()

	_, err := readSidecarPort(filepath.Join(dir, "absent"))
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing file err = %v, want fs.ErrNotExist", err)
	}

	tests := map[string]struct {
		content string
		want    int
		wantErr bool
	}{
		"valid":        {content: "4321\n", want: 4321, wantErr: false},
		"not a number": {content: "abc", want: 0, wantErr: true},
		"zero":         {content: "0", want: 0, wantErr: true},
		"too large":    {content: "65536", want: 0, wantErr: true},
	}

	for name, testCase := range tests {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "port")

			writeErr := os.WriteFile(path, []byte(testCase.content), 0o600)
			if writeErr != nil {
				t.Fatal(writeErr)
			}

			got, readErr := readSidecarPort(path)
			if testCase.wantErr != errors.Is(readErr, errSidecarPortInvalid) || got != testCase.want {
				t.Errorf("got %d, %v", got, readErr)
			}
		})
	}
}

func TestWriteSidecarPort(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, sidecarPortFile)

	err := writeSidecarPort(path, 4321)
	if err != nil {
		t.Fatal(err)
	}

	port, err := readSidecarPort(path)
	if err != nil || port != 4321 {
		t.Fatalf("round trip = %d, %v", port, err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	if info.Mode().Perm() != sidecarPortFilePerm {
		t.Errorf("mode = %o, want %o", info.Mode().Perm(), sidecarPortFilePerm)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	if len(entries) != 1 {
		t.Errorf("temp files left behind: %v", entries)
	}

	err = writeSidecarPort(filepath.Join(dir, "absent", "port"), 1)
	if err == nil || !strings.Contains(err.Error(), "create sidecar port file") {
		t.Errorf("missing dir err = %v", err)
	}

	blocked := filepath.Join(dir, "blocked")

	err = os.MkdirAll(filepath.Join(blocked, "child"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = writeSidecarPort(blocked, 1)
	if err == nil || !strings.Contains(err.Error(), "persist sidecar port") {
		t.Errorf("rename failure err = %v", err)
	}
}

func TestWriteSidecarPortTempOnClosedFile(t *testing.T) {
	tmp, err := os.CreateTemp(t.TempDir(), "port")
	if err != nil {
		t.Fatal(err)
	}

	err = tmp.Close()
	if err != nil {
		t.Fatal(err)
	}

	err = writeSidecarPortTemp(tmp, 1)
	if err == nil || !strings.Contains(err.Error(), "set sidecar port file permissions") {
		t.Errorf("err = %v", err)
	}
}

func TestListenSidecarReusesPersistedPort(t *testing.T) {
	portPath := filepath.Join(t.TempDir(), sidecarPortFile)

	first, port, err := listenSidecar(portPath)
	if err != nil {
		t.Fatal(err)
	}

	err = closeSidecarListener(first)
	if err != nil {
		t.Fatal(err)
	}

	err = writeSidecarPort(portPath, port)
	if err != nil {
		t.Fatal(err)
	}

	second, reused, err := listenSidecar(portPath)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		closeErr := second.Close()
		if closeErr != nil {
			t.Error(closeErr)
		}
	})

	if reused != port {
		t.Errorf("port = %d, want persisted %d", reused, port)
	}

	err = closeSidecarListener(first)
	if err == nil {
		t.Error("closing an already-closed listener should report an error")
	}
}

func TestListenSidecarRejectsCorruptPortFile(t *testing.T) {
	portPath := filepath.Join(t.TempDir(), sidecarPortFile)

	err := os.WriteFile(portPath, []byte("garbage"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	_, _, err = listenSidecar(portPath)
	if !errors.Is(err, errSidecarPortInvalid) {
		t.Errorf("err = %v, want errSidecarPortInvalid", err)
	}
}

func TestSidecarManagerServeInstanceDropsFailedListener(t *testing.T) {
	manager := newSidecarManagerForTest(t)
	instance := newManagedSidecar("app", "/r1", 1, nil)
	other := newManagedSidecar("app", "/r1", 2, nil)

	var listenConfig net.ListenConfig

	listener, err := listenConfig.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	err = listener.Close()
	if err != nil {
		t.Fatal(err)
	}

	manager.instances["key"] = instance

	// Serve on a closed listener fails at once.
	manager.serveInstance("key", instance, listener, sidecarManagerTestNodePort)

	if _, found := manager.instances["key"]; found {
		t.Error("failed instance was not removed")
	}

	// A newer instance under the same key is left alone.
	manager.instances["key"] = other
	manager.removeFailedInstance("key", instance)

	if manager.instances["key"] != other {
		t.Error("removeFailedInstance removed an instance it did not own")
	}

	delete(manager.instances, "key")
}
