package daemon

import (
	"errors"
	"fmt"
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

// openSidecarTestRoot opens dir as an os.Root closed when the test ends.
func openSidecarTestRoot(t *testing.T, dir string) *os.Root {
	t.Helper()

	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		closeErr := root.Close()
		if closeErr != nil {
			t.Error(closeErr)
		}
	})

	return root
}

// readSidecarPortAt is readSidecarPort on path's directory and base name.
func readSidecarPortAt(t *testing.T, path string) (int, error) {
	t.Helper()

	return readSidecarPort(openSidecarTestRoot(t, filepath.Dir(path)), filepath.Base(path))
}

// writeSidecarPortAt is writeSidecarPort on path's directory and base name.
func writeSidecarPortAt(t *testing.T, path string, port int) error {
	t.Helper()

	return writeSidecarPort(openSidecarTestRoot(t, filepath.Dir(path)), filepath.Base(path), port)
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

	_, err := readSidecarPortAt(t, filepath.Join(dir, "absent"))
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

			got, readErr := readSidecarPortAt(t, path)
			if testCase.wantErr != errors.Is(readErr, errSidecarPortInvalid) || got != testCase.want {
				t.Errorf("got %d, %v", got, readErr)
			}
		})
	}
}

func TestWriteSidecarPort(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, sidecarPortFile)

	err := writeSidecarPortAt(t, path, 4321)
	if err != nil {
		t.Fatal(err)
	}

	port, err := readSidecarPortAt(t, path)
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

	err = writeSidecarPort(openSidecarTestRoot(t, dir), filepath.Join("absent", "port"), 1)
	if err == nil || !strings.Contains(err.Error(), "create sidecar port file") {
		t.Errorf("missing dir err = %v", err)
	}

	blocked := filepath.Join(dir, "blocked")

	err = os.MkdirAll(filepath.Join(blocked, "child"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = writeSidecarPortAt(t, blocked, 1)
	if err == nil || !strings.Contains(err.Error(), "persist sidecar port") {
		t.Errorf("rename failure err = %v", err)
	}
}

// occupyLoopbackPort holds a loopback port for the rest of the test and
// returns it.
func occupyLoopbackPort(t *testing.T) int {
	t.Helper()

	var listenConfig net.ListenConfig

	listener, err := listenConfig.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		closeErr := listener.Close()
		if closeErr != nil {
			t.Error(closeErr)
		}
	})

	addr, ok := listener.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("listener address %v is not TCP", listener.Addr())
	}

	return addr.Port
}

func TestSidecarManagerMovesOffTakenPersistedPort(t *testing.T) {
	release := t.TempDir()

	err := os.MkdirAll(filepath.Join(release, ".next"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	taken := occupyLoopbackPort(t)
	portPath := filepath.Join(release, ".nextdeploy", sidecarPortFile)

	err = os.MkdirAll(filepath.Dir(portPath), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = writeSidecarPortAt(t, portPath, taken)
	if err != nil {
		t.Fatal(err)
	}

	manager := newSidecarManagerAt(t.TempDir())

	var logs synchronizedBuffer
	manager.SetLogger(log.New(&logs, "", 0))
	t.Cleanup(manager.Shutdown)

	port, err := manager.Upsert("demo-app", release, "", freeSidecarFixturePort(t), sidecarTestMeta(".next"))
	if err != nil {
		t.Fatalf("Upsert() with a taken persisted port = %v", err)
	}

	if port == taken {
		t.Fatalf("Upsert() returned the taken port %d", taken)
	}

	persisted, err := readSidecarPortAt(t, portPath)
	if err != nil || persisted != port {
		t.Fatalf("persisted port = %d, %v; want %d", persisted, err, port)
	}

	want := fmt.Sprintf("[gosidecar] persisted port %d for demo-app is taken; moved to %d", taken, port)
	if !strings.Contains(logs.String(), want) {
		t.Errorf("log %q does not contain %q", logs.String(), want)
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
	manager := newSidecarManagerForTest(t)

	var logs synchronizedBuffer
	manager.SetLogger(log.New(&logs, "", 0))

	portPath := filepath.Join(t.TempDir(), sidecarPortFile)

	first, port, err := manager.listenSidecar("demo-app", openSidecarTestRoot(t, filepath.Dir(portPath)), sidecarPortFile)
	if err != nil {
		t.Fatal(err)
	}

	err = closeSidecarListener(first)
	if err != nil {
		t.Fatal(err)
	}

	err = writeSidecarPortAt(t, portPath, port)
	if err != nil {
		t.Fatal(err)
	}

	second, reused, err := manager.listenSidecar("demo-app", openSidecarTestRoot(t, filepath.Dir(portPath)), sidecarPortFile)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		closeErr := second.Close()
		if closeErr != nil {
			t.Error(closeErr)
		}
	})

	// Another process may take the port once it is closed; listenSidecar
	// then moves and says so. Otherwise it must reuse the port.
	moved := fmt.Sprintf("persisted port %d for demo-app is taken; moved to %d", port, reused)
	if reused != port && !strings.Contains(logs.String(), moved) {
		t.Errorf("port = %d, want persisted %d", reused, port)
	}

	if reused == port && logs.String() != "" {
		t.Errorf("reused a free persisted port but logged %q", logs.String())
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

	_, _, err = newSidecarManagerForTest(t).listenSidecar("demo-app", openSidecarTestRoot(t, filepath.Dir(portPath)), sidecarPortFile)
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
