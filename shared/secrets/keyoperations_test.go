package secrets

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/zalando/go-keyring"
)

// useMockKeyring swaps the OS keyring for go-keyring's in-memory mock so the
// Windows code paths can run anywhere without touching a real keychain.
func useMockKeyring(t *testing.T) {
	t.Helper()
	keyring.MockInit()
}

func TestGenerateMasterKey(t *testing.T) {
	mgr := newTestManager(t, "genkey")

	first, err := mgr.GenerateMasterKey()
	if err != nil || len(first) != masterKeyLen {
		t.Fatalf("GenerateMasterKey = %d bytes, %v", len(first), err)
	}

	second, err := mgr.GenerateMasterKey()
	if err != nil || bytes.Equal(first, second) {
		t.Fatalf("GenerateMasterKey returned a repeated key (err %v)", err)
	}

	winKey, err := mgr.GenerateWindowsKey()
	if err != nil || len(winKey) != masterKeyLen {
		t.Fatalf("GenerateWindowsKey = %d bytes, %v", len(winKey), err)
	}
}

func TestPlatformKeyFor(t *testing.T) {
	useMockKeyring(t)

	mgr := newTestManager(t, "platform")

	keys := map[string]string{}

	for _, goos := range []string{goosLinux, goosDarwin, goosWindows} {
		key, err := mgr.platformKeyFor(goos)
		if err != nil || len(key) != masterKeyLen {
			t.Fatalf("platformKeyFor(%s) = %d bytes, %v", goos, len(key), err)
		}

		again, err := mgr.platformKeyFor(goos)
		if err != nil || again != key {
			t.Fatalf("platformKeyFor(%s) is not stable across calls (err %v)", goos, err)
		}

		keys[goos] = key
	}

	if keys[goosLinux] != keys[goosDarwin] {
		t.Fatal("linux and darwin share the file-backed key and salt; keys differ")
	}

	if keys[goosLinux] == keys[goosWindows] {
		t.Fatal("windows uses a different master key and salt; keys are equal")
	}

	_, err := mgr.platformKeyFor("plan9")
	if !errors.Is(err, ErrUnsupportedPlatform) {
		t.Fatalf("platformKeyFor(plan9) = %v, want ErrUnsupportedPlatform", err)
	}

	native, err := mgr.GeneratePlatformKey()
	if err != nil || len(native) != masterKeyLen {
		t.Fatalf("GeneratePlatformKey = %d bytes, %v", len(native), err)
	}
}

func TestMasterKeyDispatchUnsupported(t *testing.T) {
	mgr := newTestManager(t, "unsupported")

	_, err := mgr.loadMasterKey("plan9")
	if !errors.Is(err, ErrUnsupportedPlatform) {
		t.Fatalf("loadMasterKey(plan9) = %v", err)
	}

	err = mgr.storeMasterKey("plan9", []byte("k"))
	if !errors.Is(err, ErrUnsupportedPlatform) {
		t.Fatalf("storeMasterKey(plan9) = %v", err)
	}

	_, err = mgr.getOrCreateMasterKey("plan9")
	if !errors.Is(err, ErrUnsupportedPlatform) {
		t.Fatalf("getOrCreateMasterKey(plan9) = %v", err)
	}

	if mgr.isKeyExistFor("plan9") {
		t.Fatal("isKeyExistFor(plan9) = true")
	}
}

func TestGetOrCreateMasterKey_Windows(t *testing.T) {
	useMockKeyring(t)

	mgr := newTestManager(t, "win-create")

	if mgr.isKeyExistFor(goosWindows) {
		t.Fatal("key exists before creation")
	}

	created, err := mgr.getOrCreateMasterKey(goosWindows)
	if err != nil || len(created) != masterKeyLen {
		t.Fatalf("getOrCreateMasterKey(windows) = %d bytes, %v", len(created), err)
	}

	if !mgr.isKeyExistFor(goosWindows) {
		t.Fatal("key missing after creation")
	}

	loaded, err := mgr.getOrCreateMasterKey(goosWindows)
	if err != nil || !bytes.Equal(created, loaded) {
		t.Fatalf("second getOrCreateMasterKey returned a different key (err %v)", err)
	}
}

func TestWindowsKeyring(t *testing.T) {
	useMockKeyring(t)

	mgr := newTestManager(t, "win-keyring")

	_, err := mgr.loadWindowsKey()
	if !errors.Is(err, keyring.ErrNotFound) {
		t.Fatalf("loadWindowsKey(empty) = %v, want keyring.ErrNotFound", err)
	}

	err = mgr.storeWindowsKey([]byte("stored-key"))
	if err != nil {
		t.Fatalf("storeWindowsKey: %v", err)
	}

	got, err := mgr.loadWindowsKey()
	if err != nil || string(got) != "stored-key" {
		t.Fatalf("loadWindowsKey = %q, %v", got, err)
	}
}

func TestWindowsKeyringErrors(t *testing.T) {
	keyring.MockInitWithError(errFakeProvider)
	t.Cleanup(keyring.MockInit)

	mgr := newTestManager(t, "win-err")

	_, err := mgr.loadWindowsKey()
	if !errors.Is(err, errFakeProvider) {
		t.Fatalf("loadWindowsKey = %v, want errFakeProvider", err)
	}

	err = mgr.storeWindowsKey([]byte("k"))
	if !errors.Is(err, errFakeProvider) {
		t.Fatalf("storeWindowsKey = %v, want errFakeProvider", err)
	}

	_, err = mgr.getOrCreateMasterKey(goosWindows)
	if !errors.Is(err, errFakeProvider) {
		t.Fatalf("getOrCreateMasterKey = %v, want errFakeProvider", err)
	}

	if mgr.isWindowsKeyExist() {
		t.Fatal("isWindowsKeyExist = true on keyring error")
	}
}

func TestKeyOpsRequireAppName(t *testing.T) {
	useMockKeyring(t)

	mgr := newTestManager(t, "named")
	mgr.cfg.App.Name = ""

	_, err := mgr.appName()
	if !errors.Is(err, errAppNameNotSet) {
		t.Fatalf("appName = %v", err)
	}

	_, dirErr := mgr.appKeyDir()
	_, loadUnixErr := mgr.loadUnixKey()
	_, loadWinErr := mgr.loadWindowsKey()

	checks := map[string]error{
		"appKeyDir":       dirErr,
		"storeUnixKey":    mgr.storeUnixKey([]byte("k")),
		"storeWindowsKey": mgr.storeWindowsKey([]byte("k")),
		"loadUnixKey":     loadUnixErr,
		"loadWindowsKey":  loadWinErr,
	}
	for name, checkErr := range checks {
		if !errors.Is(checkErr, errAppNameNotSet) {
			t.Errorf("%s = %v, want errAppNameNotSet", name, checkErr)
		}
	}

	if mgr.isUnixKeyExist() || mgr.isWindowsKeyExist() {
		t.Fatal("key reported as existing without an app name")
	}

	mgr.cfg = nil

	_, err = mgr.appName()
	if !errors.Is(err, errAppNameNotSet) {
		t.Fatalf("appName(nil cfg) = %v", err)
	}
}

func TestUnixKeyFile(t *testing.T) {
	mgr := newTestManager(t, "unixkey")

	appDir, err := mgr.appKeyDir()
	if err != nil {
		t.Fatalf("appKeyDir: %v", err)
	}

	if want := filepath.Join(os.Getenv("HOME"), ".nextdeploy", "unixkey"); appDir != want {
		t.Fatalf("appKeyDir = %q, want %q", appDir, want)
	}

	if mgr.isUnixKeyExist() || mgr.IsKeyExist() {
		t.Fatal("key exists before creation")
	}

	created, err := mgr.loadUnixKey()
	if err != nil || len(created) != masterKeyLen {
		t.Fatalf("loadUnixKey (create) = %d bytes, %v", len(created), err)
	}

	if !mgr.isUnixKeyExist() || !mgr.IsKeyExist() {
		t.Fatal("key missing after creation")
	}

	loaded, err := mgr.loadUnixKey()
	if err != nil || !bytes.Equal(created, loaded) {
		t.Fatalf("loadUnixKey (existing) returned a different key (err %v)", err)
	}

	err = mgr.storeUnixKey([]byte("replacement"))
	if err != nil {
		t.Fatalf("storeUnixKey: %v", err)
	}

	loaded, err = mgr.loadUnixKey()
	if err != nil || string(loaded) != "replacement" {
		t.Fatalf("loadUnixKey after store = %q, %v", loaded, err)
	}
}

func TestLoadUnixKey_EmptyFile(t *testing.T) {
	mgr := newTestManager(t, "emptykey")

	err := mgr.storeUnixKey(nil)
	if err != nil {
		t.Fatalf("storeUnixKey: %v", err)
	}

	_, err = mgr.loadUnixKey()
	if !errors.Is(err, errEmptyMasterKey) {
		t.Fatalf("loadUnixKey(empty) = %v, want errEmptyMasterKey", err)
	}

	_, err = mgr.getOrCreateMasterKey(goosLinux)
	if !errors.Is(err, errEmptyMasterKey) {
		t.Fatalf("getOrCreateMasterKey(empty) = %v, want errEmptyMasterKey", err)
	}
}

func TestUnixKey_PathIsDirectory(t *testing.T) {
	mgr := newTestManager(t, "dirkey")

	appDir, err := mgr.appKeyDir()
	if err != nil {
		t.Fatalf("appKeyDir: %v", err)
	}

	err = os.MkdirAll(filepath.Join(appDir, masterKeyFile), 0o700)
	if err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	if mgr.isUnixKeyExist() {
		t.Fatal("a directory named master.key must not count as a key")
	}

	_, err = mgr.loadUnixKey()
	if err == nil {
		t.Fatal("loadUnixKey on a directory: want error")
	}

	err = mgr.storeUnixKey([]byte("k"))
	if err == nil {
		t.Fatal("storeUnixKey over a directory: want error")
	}
}

func TestWriteKeyFile(t *testing.T) {
	appDir := filepath.Join(t.TempDir(), "nested", "app")

	err := writeKeyFile(appDir, []byte("key-bytes"))
	if err != nil {
		t.Fatalf("writeKeyFile: %v", err)
	}

	info, err := os.Stat(filepath.Join(appDir, masterKeyFile))
	if err != nil || info.Mode().Perm() != keyFileMode {
		t.Fatalf("key file mode = %v, err %v", info, err)
	}

	dirInfo, err := os.Stat(appDir)
	if err != nil || dirInfo.Mode().Perm() != keyDirMode {
		t.Fatalf("key dir mode = %v, err %v", dirInfo, err)
	}

	// A regular file where the directory should be makes MkdirAll fail.
	blocker := filepath.Join(t.TempDir(), "blocker")

	err = os.WriteFile(blocker, nil, 0o600)
	if err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	err = writeKeyFile(filepath.Join(blocker, "app"), []byte("k"))
	if err == nil {
		t.Fatal("writeKeyFile under a file: want error")
	}
}

func TestGetKeyOsAgnosticPath(t *testing.T) {
	mgr := newTestManager(t, "agnostic")

	want := filepath.Join(os.Getenv("HOME"), ".nextdeploy", "agnostic", masterKeyFile)
	if got := mgr.GetKeyOsAgnosticPath(); got != want {
		t.Fatalf("GetKeyOsAgnosticPath = %q, want %q", got, want)
	}

	mgr.cfg = nil

	want = filepath.Join(os.Getenv("HOME"), ".nextdeploy", defaultAppName, masterKeyFile)
	if got := mgr.GetKeyOsAgnosticPath(); got != want {
		t.Fatalf("GetKeyOsAgnosticPath(nil cfg) = %q, want %q", got, want)
	}

	t.Setenv("HOME", "")

	if got := mgr.GetKeyOsAgnosticPath(); got != "" {
		t.Fatalf("GetKeyOsAgnosticPath without HOME = %q, want empty", got)
	}
}

func TestHomeDirErrors(t *testing.T) {
	mgr := newTestManager(t, "nohome")
	t.Setenv("HOME", "")

	_, err := mgr.appKeyDir()
	if err == nil {
		t.Fatal("appKeyDir without HOME: want error")
	}

	if mgr.isUnixKeyExist() {
		t.Fatal("isUnixKeyExist without HOME = true")
	}

	if got := mgr.GetKey(); got != noKeyPath {
		t.Fatalf("GetKey without HOME = %q, want %q", got, noKeyPath)
	}
}
