package daemon

import (
	"errors"
	"io/fs"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/caddy"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// caddyTestBrokenMarker makes the fake caddy fail validation when it appears
// anywhere in the directory of the config it is asked to validate.
const caddyTestBrokenMarker = "this_is_not_a_real_caddy_directive_xyz"

// errCaddyTestValidate stands in for the exec error of a failed validate.
var errCaddyTestValidate = errors.New("exit status 1")

// caddyFakeTools records what the fake caddy and systemctl binaries saw.
type caddyFakeTools struct {
	logPath string
}

// calls returns every recorded invocation, one "tool args..." line each.
func (f caddyFakeTools) calls(t *testing.T) []string {
	t.Helper()

	data, err := os.ReadFile(f.logPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		t.Fatalf("read fake tool log: %v", err)
	}

	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

// installCaddyFakeTools puts shell stand-ins for caddy and systemctl first on
// PATH so no test ever reaches the host's Caddy. The fake caddy fails
// `validate` when the config's directory contains caddyTestBrokenMarker and
// otherwise exits with caddyExit; the fake systemctl exits with systemctlExit.
func installCaddyFakeTools(t *testing.T, caddyExit, systemctlExit string) caddyFakeTools {
	t.Helper()

	binDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "calls.log")

	caddyScript := "#!/bin/sh\n" +
		"echo \"caddy $*\" >> '" + logPath + "'\n" +
		"if [ \"$1\" = validate ] && grep -rq '" + caddyTestBrokenMarker + "' \"$(dirname \"$3\")\"; then\n" +
		"  echo 'Error: unrecognized directive'\n  exit 1\nfi\n" +
		"exit " + caddyExit + "\n"
	systemctlScript := "#!/bin/sh\necho \"systemctl $*\" >> '" + logPath + "'\nexit " + systemctlExit + "\n"

	for name, body := range map[string]string{"caddy": caddyScript, "systemctl": systemctlScript} {
		//nolint:gosec // G306: the fake tool must be executable to stand in for the real binary.
		err := os.WriteFile(filepath.Join(binDir, name), []byte(body), 0o700)
		if err != nil {
			t.Fatal(err)
		}
	}

	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	return caddyFakeTools{logPath: logPath}
}

// newCaddyManagerForTest returns a manager over a fresh fragment dir with the
// main Caddyfile path pointed into the test's temp tree.
func newCaddyManagerForTest(t *testing.T) *CaddyManager {
	t.Helper()

	root := t.TempDir()
	manager := newCaddyManagerAt(filepath.Join(root, "nextdeploy.d"))
	manager.mainCaddyfile = filepath.Join(root, "Caddyfile")
	manager.tlsDir = filepath.Join(root, "tls")
	manager.lockPath = testCaddyLockPath(t)

	return manager
}

func writeCaddyTestFile(t *testing.T, path, body string) {
	t.Helper()

	err := os.WriteFile(path, []byte(body), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

func readCaddyTestFile(t *testing.T, path string) string {
	t.Helper()

	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}

	return string(data)
}

func TestSanitizeAppName(t *testing.T) {
	valid := []string{"app", "my-app", "app123"}
	for _, name := range valid {
		err := sanitizeAppName(name)
		if err != nil {
			t.Errorf("expected %q valid, got %v", name, err)
		}
	}

	// Path traversal / separators / directive-ish characters must be rejected
	// before appName reaches filepath.Join(configDir, name+".caddy").
	// Uppercase, underscores and 1–2 char names are rejected too: sanitizeAppName
	// now shares one rule with the CLI and the daemon's validateAppName, so a
	// fragment can't be written under a name that ship would refuse.
	invalid := []string{
		"", "../etc/cron.d/x", "a/b", "a.b", "a b", "a;b", "..", "app$",
		"my_app", "App123", "a",
	}
	for _, name := range invalid {
		err := sanitizeAppName(name)
		if err == nil {
			t.Errorf("expected %q to be rejected", name)
		}
	}
}

func TestSanitizeAppNameKeepsSharedMessage(t *testing.T) {
	err := sanitizeAppName("Bad_Name")
	if err == nil {
		t.Fatal("expected an error")
	}

	if !strings.Contains(err.Error(), "INVALID app.name") {
		t.Errorf("message lost the shared box: %q", err.Error())
	}
}

// TestCaddyPreCommitValidation verifies a malformed fragment is trapped before
// it ever lands in the live import dir. Requires the caddy binary; skipped when
// it (or the coraza module the real Caddyfile expects) is unavailable.
func TestCaddyPreCommitValidation(t *testing.T) {
	_, lookErr := exec.LookPath("caddy")
	if lookErr != nil {
		t.Skip("caddy binary not available; skipping pre-commit validation test")
	}

	prodDir := t.TempDir()
	manager := &CaddyManager{
		configDir: prodDir, mainCaddyfile: filepath.Join(t.TempDir(), "Caddyfile"), tlsDir: "", dnsTokenDir: "", lookupCaddyGID: nil,
		lockPath: testCaddyLockPath(t), superseded: newSupersededRegistry(), lockHeld: false, onLockTaken: nil,
	}

	badFragment := []byte(`example.com {
	reverse_proxy localhost:3000 {
		this_is_not_a_real_caddy_directive_xyz
	}
}
`)

	err := manager.commitFragmentSafely(t.Context(), "broken-app", badFragment)
	if err == nil {
		t.Fatal("expected validation to reject the malformed fragment, but it passed")
	}

	_, statErr := os.Stat(filepath.Join(prodDir, "broken-app.caddy"))
	if !os.IsNotExist(statErr) {
		t.Error("malformed fragment leaked into the live config directory")
	}

	goodFragment := []byte(`example.com {
	reverse_proxy localhost:3000
}
`)

	err = manager.commitFragmentSafely(t.Context(), "good-app", goodFragment)
	if err != nil {
		t.Fatalf("expected valid fragment to commit, got %v", err)
	}

	_, statErr = os.Stat(filepath.Join(prodDir, "good-app.caddy"))
	if statErr != nil {
		t.Errorf("valid fragment was not committed to the live dir: %v", statErr)
	}
}

func TestNewCaddyManagerAtCreatesTraversableDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a", "nextdeploy.d")

	manager := newCaddyManagerAt(dir)
	if manager.configDir != dir {
		t.Fatalf("configDir = %q, want %q", manager.configDir, dir)
	}

	info, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("fragment dir not created: %v", err)
	}

	if perm := info.Mode().Perm(); perm != caddyFragmentDirPerm {
		t.Errorf("fragment dir mode = %o, want %o", perm, caddyFragmentDirPerm)
	}
}

func TestMainCaddyfilePath(t *testing.T) {
	t.Parallel()

	if got := new(CaddyManager).mainCaddyfilePath(); got != "/etc/caddy/Caddyfile" {
		t.Errorf("zero manager main Caddyfile = %q, want /etc/caddy/Caddyfile", got)
	}

	manager := newCaddyManagerAt(t.TempDir())
	if got := manager.mainCaddyfilePath(); got != "/etc/caddy/Caddyfile" {
		t.Errorf("constructed manager main Caddyfile = %q, want /etc/caddy/Caddyfile", got)
	}

	manager.mainCaddyfile = "/tmp/Caddyfile"
	if got := manager.mainCaddyfilePath(); got != "/tmp/Caddyfile" {
		t.Errorf("configured main Caddyfile = %q, want /tmp/Caddyfile", got)
	}
}

func TestNewCaddyManagerAtToleratesUncreatableDir(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "file")
	writeCaddyTestFile(t, blocker, "x")

	manager := newCaddyManagerAt(filepath.Join(blocker, "sub"))
	if manager == nil {
		t.Fatal("constructor returned nil")
	}
}

func TestCommitFragmentSafelyInstallsValidFragment(t *testing.T) {
	tools := installCaddyFakeTools(t, "0", "0")
	manager := newCaddyManagerForTest(t)

	writeCaddyTestFile(t, filepath.Join(manager.configDir, "other.caddy"), "other.com {\n}\n")
	writeCaddyTestFile(t, manager.mainCaddyfile, "import "+manager.configDir+"/*.caddy\n")

	content := []byte("example.com {\n\treverse_proxy localhost:3000\n}\n")

	err := manager.commitFragmentSafely(t.Context(), "good-app", content)
	if err != nil {
		t.Fatalf("commit: %v", err)
	}

	final := filepath.Join(manager.configDir, "good-app.caddy")
	if got := readCaddyTestFile(t, final); got != string(content) {
		t.Errorf("fragment content = %q, want %q", got, content)
	}

	info, err := os.Stat(final)
	if err != nil {
		t.Fatal(err)
	}

	if perm := info.Mode().Perm(); perm != caddyFragmentFilePerm {
		t.Errorf("fragment mode = %o, want %o (caddy must read it)", perm, caddyFragmentFilePerm)
	}

	calls := tools.calls(t)
	if len(calls) != 1 || !strings.HasPrefix(calls[0], "caddy validate --config ") {
		t.Fatalf("calls = %q, want one sandbox validate", calls)
	}

	if strings.Contains(calls[0], manager.configDir) {
		t.Errorf("validation ran against the live dir, not the sandbox: %q", calls[0])
	}
}

func TestCommitFragmentSafelyRejectsBrokenFragment(t *testing.T) {
	installCaddyFakeTools(t, "0", "0")
	manager := newCaddyManagerForTest(t)

	content := []byte("example.com {\n\t" + caddyTestBrokenMarker + "\n}\n")

	err := manager.commitFragmentSafely(t.Context(), "broken-app", content)
	if err == nil || !strings.Contains(err.Error(), "pre-flight validation failed") {
		t.Fatalf("err = %v, want pre-flight failure", err)
	}

	_, statErr := os.Stat(filepath.Join(manager.configDir, "broken-app.caddy"))
	if !os.IsNotExist(statErr) {
		t.Error("broken fragment leaked into the live dir")
	}
}

func TestCommitFragmentSafelyNamesConflictingApp(t *testing.T) {
	installCaddyFakeTools(t, "0", "0")
	manager := newCaddyManagerForTest(t)

	// The OTHER app's fragment carries the marker, so validation fails and the
	// error must name that app.
	writeCaddyTestFile(t, filepath.Join(manager.configDir, "squatter.caddy"),
		"example.com {\n\t"+caddyTestBrokenMarker+"\n}\n")

	err := manager.commitFragmentSafely(t.Context(), "mine", []byte("example.com {\n}\n"))
	if !errors.Is(err, errCaddySiteAddressClaimed) {
		t.Fatalf("err = %v, want errCaddySiteAddressClaimed", err)
	}

	if !strings.Contains(err.Error(), "squatter") {
		t.Errorf("error does not name the conflicting app: %v", err)
	}
}

func TestCommitFragmentSafelyFailsWhenLiveDirMissing(t *testing.T) {
	installCaddyFakeTools(t, "0", "0")

	manager := &CaddyManager{
		configDir: filepath.Join(t.TempDir(), "absent"), mainCaddyfile: filepath.Join(t.TempDir(), "Caddyfile"), tlsDir: "", dnsTokenDir: "", lookupCaddyGID: nil,
		lockPath: testCaddyLockPath(t), superseded: newSupersededRegistry(), lockHeld: false, onLockTaken: nil,
	}

	err := manager.commitFragmentSafely(t.Context(), "app", []byte("a.com {\n}\n"))
	if err == nil || !strings.Contains(err.Error(), "failed to create temp caddy fragment") {
		t.Fatalf("err = %v, want temp-file failure", err)
	}
}

func TestPreflightErrorWithoutConflict(t *testing.T) {
	manager := &CaddyManager{
		configDir: t.TempDir(), mainCaddyfile: filepath.Join(t.TempDir(), "Caddyfile"), tlsDir: "", dnsTokenDir: "", lookupCaddyGID: nil,
		lockPath: testCaddyLockPath(t), superseded: newSupersededRegistry(), lockHeld: false, onLockTaken: nil,
	}
	validateErr := errCaddyTestValidate

	err := manager.preflightError("app", []byte("a.com {\n}\n"), []byte("bad"), validateErr, nil)
	if !errors.Is(err, validateErr) {
		t.Fatalf("err = %v, want it to wrap the validate error", err)
	}

	if errors.Is(err, errCaddySiteAddressClaimed) {
		t.Error("no other fragment exists, so this is not a conflict")
	}
}

func TestMirrorCaddyFragmentsCopiesOnlyFragments(t *testing.T) {
	src := t.TempDir()
	dst := t.TempDir()

	writeCaddyTestFile(t, filepath.Join(src, "a.caddy"), "a")
	writeCaddyTestFile(t, filepath.Join(src, "notes.txt"), "n")

	err := os.Mkdir(filepath.Join(src, "dir.caddy"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	mirrorCaddyFragments(src, dst, nil)

	entries, err := os.ReadDir(dst)
	if err != nil {
		t.Fatal(err)
	}

	if len(entries) != 1 || entries[0].Name() != "a.caddy" {
		t.Fatalf("mirrored %v, want only a.caddy", entries)
	}

	// A missing source is skipped, not fatal.
	mirrorCaddyFragments(filepath.Join(src, "absent"), dst, nil)
}

func TestWriteCandidateMainCaddyfile(t *testing.T) {
	tests := []struct {
		name     string
		existing string
		want     func(sandbox, live string) string
	}{
		{
			name:     "no main Caddyfile imports the sandbox",
			existing: "",
			want:     func(sandbox, _ string) string { return "import " + sandbox + "/*.caddy\n" },
		},
		{
			name:     "existing main Caddyfile is repointed at the sandbox",
			existing: "{\n\torder coraza_waf first\n}\nimport LIVE/*.caddy\n",
			want: func(sandbox, _ string) string {
				return "{\n\torder coraza_waf first\n}\nimport " + sandbox + "/*.caddy\n"
			},
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			root := t.TempDir()
			live := filepath.Join(root, "live")
			sandbox := t.TempDir()
			mainPath := filepath.Join(root, "Caddyfile")

			if testCase.existing != "" {
				writeCaddyTestFile(t, mainPath, strings.ReplaceAll(testCase.existing, "LIVE", live))
			}

			path, err := writeCandidateMainCaddyfile(sandbox, live, mainPath)
			if err != nil {
				t.Fatal(err)
			}

			if got, want := readCaddyTestFile(t, path), testCase.want(sandbox, live); got != want {
				t.Errorf("candidate = %q, want %q", got, want)
			}
		})
	}
}

func TestWriteCandidateMainCaddyfileFailsOnMissingSandbox(t *testing.T) {
	_, err := writeCandidateMainCaddyfile(filepath.Join(t.TempDir(), "absent"), "/live", filepath.Join(t.TempDir(), "Caddyfile"))
	if err == nil {
		t.Fatal("expected an error for a missing sandbox")
	}
}

func TestInstallCaddyFragmentReplacesAtomically(t *testing.T) {
	dir := t.TempDir()
	writeCaddyTestFile(t, filepath.Join(dir, "app.caddy"), "old")

	err := installCaddyFragment(dir, "app", []byte("new"))
	if err != nil {
		t.Fatal(err)
	}

	if got := readCaddyTestFile(t, filepath.Join(dir, "app.caddy")); got != "new" {
		t.Errorf("content = %q, want new", got)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	if len(entries) != 1 {
		t.Errorf("temp files left behind: %v", entries)
	}
}

func TestInstallCaddyFragmentRenameFailureCleansUp(t *testing.T) {
	dir := t.TempDir()

	// A non-empty directory at the final path makes the rename fail.
	err := os.MkdirAll(filepath.Join(dir, "app.caddy", "child"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = installCaddyFragment(dir, "app", []byte("new"))
	if err == nil || !strings.Contains(err.Error(), "failed to commit validated caddy fragment") {
		t.Fatalf("err = %v, want commit failure", err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	if len(entries) != 1 {
		t.Errorf("temp fragment left behind: %v", entries)
	}
}

func TestRemoveTempCaddyFragment(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tmp")
	writeCaddyTestFile(t, path, "x")

	err := removeTempCaddyFragment(path)
	if err != nil {
		t.Fatalf("remove existing: %v", err)
	}

	err = removeTempCaddyFragment(path)
	if err != nil {
		t.Fatalf("remove missing should be a no-op: %v", err)
	}

	nonEmpty := filepath.Join(dir, "full")

	err = os.MkdirAll(filepath.Join(nonEmpty, "child"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = removeTempCaddyFragment(nonEmpty)
	if err == nil {
		t.Fatal("expected an error removing a non-empty directory")
	}
}

func TestRemoveCaddySandbox(t *testing.T) {
	sandbox := filepath.Join(t.TempDir(), "sbx")

	err := os.MkdirAll(filepath.Join(sandbox, "x"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	removeCaddySandbox(sandbox)

	_, statErr := os.Stat(sandbox)
	if !os.IsNotExist(statErr) {
		t.Errorf("sandbox still exists: %v", statErr)
	}
}

func TestStripDefaultCaddySiteBlock(t *testing.T) {
	in := "# header\n:80 {\n\troot * /usr/share/caddy\n\tfile_server\n}\nexample.com {\n}\n"
	want := "# header\nexample.com {\n}\n"

	if got := stripDefaultCaddySiteBlock(in); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestConvergeMainCaddyfile(t *testing.T) {
	global := caddy.GlobalOptions() + "\n"
	importLine := "import /etc/caddy/nextdeploy.d/*.caddy\n"

	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "empty file gets global block and import",
			in:   "",
			want: global + importLine,
		},
		{
			name: "converged file is unchanged",
			in:   global + importLine,
			want: global + importLine,
		},
		{
			name: "default welcome block is stripped",
			in:   ":80 {\n\troot * /usr/share/caddy\n\tfile_server\n}\n",
			want: global + importLine,
		},
		{
			name: "missing trailing newline is added before import",
			in:   global + "site.com {\n}",
			want: global + "site.com {\n}\n" + importLine,
		},
		{
			name: "legacy global block is upgraded",
			in:   "{\n\torder coraza_waf first\n}\n" + importLine,
			want: caddy.GlobalOptions() + importLine,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			if got := convergeMainCaddyfile(testCase.in, global, importLine); got != testCase.want {
				t.Errorf("got %q\nwant %q", got, testCase.want)
			}
		})
	}
}

func TestEnsureMainCaddyfileCreatesMissingFile(t *testing.T) {
	manager := newCaddyManagerForTest(t)

	err := manager.EnsureMainCaddyfile()
	if err != nil {
		t.Fatal(err)
	}

	want := caddy.GlobalOptions() + "\n" + "import " + manager.banFilePath() + "\n" +
		"import " + manager.configDir + "/*.caddy\n"
	if got := readCaddyTestFile(t, manager.mainCaddyfile); got != want {
		t.Errorf("created %q, want %q", got, want)
	}

	info, err := os.Stat(manager.mainCaddyfile)
	if err != nil {
		t.Fatal(err)
	}

	if perm := info.Mode().Perm(); perm != mainCaddyfilePerm {
		t.Errorf("mode = %o, want %o", perm, mainCaddyfilePerm)
	}
}

func TestEnsureMainCaddyfileUpdatesExistingFile(t *testing.T) {
	manager := newCaddyManagerForTest(t)
	writeCaddyTestFile(t, manager.mainCaddyfile, ":80 {\n\troot * /usr/share/caddy\n}\n")

	err := manager.EnsureMainCaddyfile()
	if err != nil {
		t.Fatal(err)
	}

	got := readCaddyTestFile(t, manager.mainCaddyfile)
	if strings.Contains(got, ":80 {") || !strings.Contains(got, "import "+manager.configDir) {
		t.Errorf("not converged: %q", got)
	}

	// A second run is a no-op.
	err = manager.EnsureMainCaddyfile()
	if err != nil {
		t.Fatal(err)
	}

	if again := readCaddyTestFile(t, manager.mainCaddyfile); again != got {
		t.Errorf("second run changed the file:\n%q\n%q", got, again)
	}
}

// TestEnsureMainCaddyfileAddsTheBanImport covers a host whose main Caddyfile
// predates fail2ban's Caddy bans: the ban file is created empty and imported
// before the fragments, because Caddy needs a snippet defined before use.
func TestEnsureMainCaddyfileAddsTheBanImport(t *testing.T) {
	manager := newCaddyManagerForTest(t)
	fragments := "import " + manager.configDir + "/*.caddy\n"
	writeCaddyTestFile(t, manager.mainCaddyfile, caddy.GlobalOptions()+"\n"+fragments)

	err := manager.EnsureMainCaddyfile()
	if err != nil {
		t.Fatal(err)
	}

	want := caddy.GlobalOptions() + "\n" + "import " + manager.banFilePath() + "\n" + fragments
	if got := readCaddyTestFile(t, manager.mainCaddyfile); got != want {
		t.Errorf("main Caddyfile = %q, want %q", got, want)
	}

	if got := readCaddyTestFile(t, manager.banFilePath()); got != caddy.BanSnippet(nil) {
		t.Errorf("ban file = %q, want the empty snippet", got)
	}
}

// TestEnsureMainCaddyfileKeepsExistingBans checks the daemon never clobbers
// bans fail2ban wrote.
func TestEnsureMainCaddyfileKeepsExistingBans(t *testing.T) {
	manager := newCaddyManagerForTest(t)
	bans := caddy.BanSnippet([]netip.Addr{netip.MustParseAddr("203.0.113.9")})
	writeCaddyTestFile(t, manager.banFilePath(), bans)

	err := manager.EnsureMainCaddyfile()
	if err != nil {
		t.Fatal(err)
	}

	if got := readCaddyTestFile(t, manager.banFilePath()); got != bans {
		t.Errorf("ban file = %q, want it unchanged %q", got, bans)
	}
}

// TestEnsureMainCaddyfileMakesItReadableByCaddy: caddy.service reloads and
// starts as User=caddy, so a main Caddyfile an older daemon left at 0600
// root is repaired, while a mode caddy can already read is kept.
func TestEnsureMainCaddyfileMakesItReadableByCaddy(t *testing.T) {
	for _, test := range []struct {
		have, want os.FileMode
	}{
		{have: 0o600, want: mainCaddyfilePerm},
		{have: 0o640, want: 0o640},
		{have: 0o644, want: 0o644},
	} {
		manager := newCaddyManagerForTest(t)
		writeCaddyTestFile(t, manager.mainCaddyfile, caddy.GlobalOptions()+"\n")

		err := os.Chmod(manager.mainCaddyfile, test.have)
		if err != nil {
			t.Fatal(err)
		}

		err = manager.EnsureMainCaddyfile()
		if err != nil {
			t.Fatal(err)
		}

		info, err := os.Stat(manager.mainCaddyfile)
		if err != nil {
			t.Fatal(err)
		}

		if got := info.Mode().Perm(); got != test.want {
			t.Errorf("%o: mode = %o, want %o", test.have, got, test.want)
		}
	}
}

func TestEnsureMainCaddyfileErrors(t *testing.T) {
	t.Run("unreadable path", func(t *testing.T) {
		manager := newCaddyManagerForTest(t)

		err := os.Mkdir(manager.mainCaddyfile, 0o750)
		if err != nil {
			t.Fatal(err)
		}

		err = manager.EnsureMainCaddyfile()
		if err == nil || !strings.Contains(err.Error(), "failed to read main Caddyfile") {
			t.Fatalf("err = %v, want read failure", err)
		}
	})

	t.Run("missing parent dir", func(t *testing.T) {
		manager := newCaddyManagerForTest(t)
		manager.mainCaddyfile = filepath.Join(t.TempDir(), "absent", "Caddyfile")

		err := manager.EnsureMainCaddyfile()
		if err == nil {
			t.Fatal("expected a write failure")
		}
	})
}

func TestReloadCaddy(t *testing.T) {
	tests := []struct {
		name          string
		caddyExit     string
		systemctlExit string
		wantErr       string
		wantCalls     []string
	}{
		{
			name:          "systemctl reload succeeds",
			caddyExit:     "0",
			systemctlExit: "0",
			wantErr:       "",
			wantCalls:     []string{"caddy validate", "systemctl reload caddy"},
		},
		{
			name:          "falls back to caddy reload",
			caddyExit:     "0",
			systemctlExit: "1",
			wantErr:       "",
			wantCalls:     []string{"caddy validate", "systemctl reload caddy", "caddy reload"},
		},
		{
			name:          "validation failure stops before reload",
			caddyExit:     "1",
			systemctlExit: "0",
			wantErr:       "config validation failed before reload",
			wantCalls:     []string{"caddy validate"},
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			tools := installCaddyFakeTools(t, testCase.caddyExit, testCase.systemctlExit)
			manager := newCaddyManagerForTest(t)

			err := manager.Reload()
			if testCase.wantErr == "" && err != nil {
				t.Fatalf("Reload: %v", err)
			}

			if testCase.wantErr != "" && (err == nil || !strings.Contains(err.Error(), testCase.wantErr)) {
				t.Fatalf("err = %v, want %q", err, testCase.wantErr)
			}

			calls := tools.calls(t)
			if len(calls) != len(testCase.wantCalls) {
				t.Fatalf("calls = %q, want prefixes %q", calls, testCase.wantCalls)
			}

			for i, prefix := range testCase.wantCalls {
				if !strings.HasPrefix(calls[i], prefix) {
					t.Errorf("call %d = %q, want prefix %q", i, calls[i], prefix)
				}
			}
		})
	}
}

func TestReloadCaddyBothPathsFail(t *testing.T) {
	binDir := t.TempDir()
	// caddy passes `validate` but fails `reload`; systemctl always fails.
	scripts := map[string]string{
		"caddy":     "#!/bin/sh\n[ \"$1\" = validate ] && exit 0\necho boom\nexit 1\n",
		"systemctl": "#!/bin/sh\nexit 1\n",
	}

	for name, body := range scripts {
		//nolint:gosec // G306: the fake tool must be executable.
		err := os.WriteFile(filepath.Join(binDir, name), []byte(body), 0o700)
		if err != nil {
			t.Fatal(err)
		}
	}

	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	manager := newCaddyManagerForTest(t)

	err := manager.Reload()
	if err == nil || !strings.Contains(err.Error(), "systemctl and fallback") || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("err = %v, want combined failure with caddy output", err)
	}
}

func TestValidate(t *testing.T) {
	installCaddyFakeTools(t, "1", "0")
	manager := newCaddyManagerForTest(t)

	err := manager.Validate()
	if err == nil || !strings.Contains(err.Error(), "caddy validation failed") {
		t.Fatalf("err = %v, want validation failure", err)
	}
}

// testAppSite is a standalone example.com site on port 3000 with no sidecar.
func testAppSite(appName, appDir, distDir string) *AppSite {
	return &AppSite{
		AppName:     appName,
		Domain:      "example.com",
		OutputMode:  "standalone",
		Port:        3000,
		AppDir:      appDir,
		Features:    nil,
		DistDir:     distDir,
		ExportDir:   "",
		SidecarPort: 0,
		HSTS:        nil,
		WAF:         nil,
		CSP:         nil,
		OriginCA:    false,
		DNSProvider: "",
		DNSToken:    "",
	}
}

// A positive SidecarPort routes through the sidecar first; zero routes
// straight to Node.js, exactly as passing no sidecar port did before.
func TestGenerateConfigSidecarPort(t *testing.T) {
	installCaddyFakeTools(t, "0", "0")
	manager := newCaddyManagerForTest(t)

	site := testAppSite("app", filepath.Join(t.TempDir(), "releases", "r1"), ".next")
	site.SidecarPort = 4100

	err := manager.GenerateConfig(site)
	if err != nil {
		t.Fatalf("GenerateConfig: %v", err)
	}

	fragment := filepath.Join(manager.configDir, "app.caddy")
	if got := readCaddyTestFile(t, fragment); !strings.Contains(got, "reverse_proxy 127.0.0.1:4100 127.0.0.1:3000") {
		t.Errorf("sidecar fragment does not route through the sidecar first: %q", got)
	}

	site.SidecarPort = 0

	err = manager.GenerateConfig(site)
	if err != nil {
		t.Fatalf("GenerateConfig: %v", err)
	}

	if got := readCaddyTestFile(t, fragment); strings.Contains(got, "4100") {
		t.Errorf("fragment still routes to the sidecar: %q", got)
	}
}

// app.waf reaches the fragment: unset is detect, block turns the engine On,
// off drops the coraza_waf block.
func TestGenerateConfigRendersWAFMode(t *testing.T) {
	installCaddyFakeTools(t, "0", "0")
	manager := newCaddyManagerForTest(t)

	site := testAppSite("app", filepath.Join(t.TempDir(), "releases", "r1"), ".next")
	fragment := filepath.Join(manager.configDir, "app.caddy")

	for _, tcase := range []struct {
		waf  *config.WAFConfig
		want string
	}{
		{waf: nil, want: "SecRuleEngine DetectionOnly"},
		{waf: &config.WAFConfig{Mode: config.WAFModeBlock}, want: "SecRuleEngine On"},
		{waf: &config.WAFConfig{Mode: config.WAFModeOff}, want: ""},
	} {
		site.WAF = tcase.waf

		err := manager.GenerateConfig(site)
		if err != nil {
			t.Fatalf("GenerateConfig: %v", err)
		}

		got := readCaddyTestFile(t, fragment)
		if tcase.want == "" {
			if strings.Contains(got, "coraza_waf") {
				t.Errorf("waf off still renders coraza_waf: %q", got)
			}

			continue
		}

		if !strings.Contains(got, tcase.want) {
			t.Errorf("waf %+v: fragment lacks %q: %q", tcase.waf, tcase.want, got)
		}
	}
}

func TestGenerateConfigSupersedesOtherAppsDomain(t *testing.T) {
	installCaddyFakeTools(t, "0", "0")
	manager := newCaddyManagerForTest(t)

	writeCaddyTestFile(t, filepath.Join(manager.configDir, "old-app.caddy"), "example.com {\n}\n")

	err := manager.GenerateConfig(testAppSite("new-app", filepath.Join(t.TempDir(), "releases", "r1"), ".next"))
	if err != nil {
		t.Fatalf("GenerateConfig: %v", err)
	}

	_, statErr := os.Stat(filepath.Join(manager.configDir, "old-app.caddy"))
	if !os.IsNotExist(statErr) {
		t.Error("stale fragment claiming the domain was not removed")
	}

	got := readCaddyTestFile(t, filepath.Join(manager.configDir, "new-app.caddy"))
	if !strings.Contains(got, "example.com") || !strings.Contains(got, "3000") {
		t.Errorf("unexpected fragment: %q", got)
	}
}

func TestGenerateConfigRejectsBadNameAndValidationFailure(t *testing.T) {
	installCaddyFakeTools(t, "1", "0")
	manager := newCaddyManagerForTest(t)

	err := manager.GenerateConfig(testAppSite("../evil", "/x", ""))
	if err == nil {
		t.Fatal("expected traversal name to be rejected")
	}

	err = manager.GenerateConfig(testAppSite("app", "/x", ""))
	if err == nil || !strings.Contains(err.Error(), "pre-flight") {
		t.Fatalf("err = %v, want pre-flight failure", err)
	}
}

func TestGenerateConfigReportsUnreadableFragmentDir(t *testing.T) {
	notADir := filepath.Join(t.TempDir(), "file")
	writeCaddyTestFile(t, notADir, "x")

	manager := &CaddyManager{
		configDir: notADir, mainCaddyfile: filepath.Join(t.TempDir(), "Caddyfile"), tlsDir: "", dnsTokenDir: "", lookupCaddyGID: nil,
		lockPath: testCaddyLockPath(t), superseded: newSupersededRegistry(), lockHeld: false, onLockTaken: nil,
	}

	err := manager.GenerateConfig(testAppSite("app", "/x", ""))
	if err == nil || !strings.Contains(err.Error(), "failed to read caddy fragment dir") {
		t.Fatalf("err = %v, want fragment dir read failure", err)
	}
}

func TestFragmentReadRemoveRestore(t *testing.T) {
	installCaddyFakeTools(t, "0", "0")
	manager := newCaddyManagerForTest(t)

	content, existed, err := manager.ReadConfigFragment("app")
	if err != nil || existed || content != nil {
		t.Fatalf("missing fragment: content=%q existed=%v err=%v", content, existed, err)
	}

	err = manager.RestoreConfigFragment("app", []byte("a.com {\n}\n"))
	if err != nil {
		t.Fatalf("restore existed: %v", err)
	}

	content, existed, err = manager.ReadConfigFragment("app")
	if err != nil || !existed || string(content) != "a.com {\n}\n" {
		t.Fatalf("after restore: content=%q existed=%v err=%v", content, existed, err)
	}

	err = manager.RemoveConfig("app")
	if err != nil {
		t.Fatalf("remove: %v", err)
	}

	_, existed, err = manager.ReadConfigFragment("app")
	if err != nil || existed {
		t.Fatalf("remove left the fragment: existed=%v err=%v", existed, err)
	}

	// Removing an already-absent fragment is not an error.
	err = manager.RemoveConfig("app")
	if err != nil {
		t.Fatalf("remove absent: %v", err)
	}
}

// restorePreviousFragment picks between re-committing the captured fragment
// and removing the app's fragment, based on whether one existed before.
func TestRestorePreviousFragment(t *testing.T) {
	installCaddyFakeTools(t, "0", "0")

	act := new(releaseActivation)
	act.ch = new(CommandHandler)
	act.ch.caddyManager = newCaddyManagerForTest(t)
	act.ctx = new(ReleaseContext)
	act.ctx.AppName = "app"

	fragment := filepath.Join(act.ch.caddyManager.configDir, "app.caddy")

	act.oldFragment, act.hadOldFragment = []byte("old.com {\n}\n"), true

	err := act.restorePreviousFragment()
	if err != nil {
		t.Fatalf("restore existing: %v", err)
	}

	data, err := os.ReadFile(filepath.Clean(fragment))
	if err != nil || string(data) != "old.com {\n}\n" {
		t.Fatalf("restored fragment = %q, %v", data, err)
	}

	act.oldFragment, act.hadOldFragment = nil, false

	err = act.restorePreviousFragment()
	if err != nil {
		t.Fatalf("restore absent: %v", err)
	}

	_, err = os.Stat(fragment)
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("fragment still present after restoring an absent one: %v", err)
	}
}

func TestFragmentOperationsRejectBadNames(t *testing.T) {
	manager := &CaddyManager{
		configDir: t.TempDir(), mainCaddyfile: filepath.Join(t.TempDir(), "Caddyfile"), tlsDir: "", dnsTokenDir: "", lookupCaddyGID: nil,
		lockPath: testCaddyLockPath(t), superseded: newSupersededRegistry(), lockHeld: false, onLockTaken: nil,
	}

	_, _, readErr := manager.ReadConfigFragment("../x")
	removeErr := manager.RemoveConfig("../x")
	restoreErr := manager.RestoreConfigFragment("../x", nil)

	for name, err := range map[string]error{"read": readErr, "remove": removeErr, "restore": restoreErr} {
		if err == nil {
			t.Errorf("%s accepted a traversal name", name)
		}
	}
}

func TestFragmentOperationsReportIOErrors(t *testing.T) {
	installCaddyFakeTools(t, "1", "0")
	manager := newCaddyManagerForTest(t)

	// A non-empty directory where the fragment should be: unreadable as a file
	// and not removable.
	err := os.MkdirAll(filepath.Join(manager.configDir, "app.caddy", "child"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	_, _, err = manager.ReadConfigFragment("app")
	if err == nil {
		t.Error("read of a directory fragment should fail")
	}

	err = manager.RemoveConfig("app")
	if err == nil {
		t.Error("remove of a non-empty directory should fail")
	}

	err = manager.RestoreConfigFragment("app", []byte("a.com {\n}\n"))
	if err == nil || !strings.Contains(err.Error(), "restore caddy config") {
		t.Errorf("err = %v, want wrapped restore failure", err)
	}
}

func TestSiteAddrHelpers(t *testing.T) {
	want := map[string]bool{"a.com": true}

	if !fragmentDeclaresAny([]byte("b.com, a.com {\n}"), want) {
		t.Error("a.com should match")
	}

	if fragmentDeclaresAny([]byte("b.com {\n}"), want) {
		t.Error("b.com should not match")
	}

	for _, char := range ",  \n\t\r" {
		if !isSiteAddrSeparator(char) {
			t.Errorf("%q should separate addresses", char)
		}
	}

	if isSiteAddrSeparator('.') {
		t.Error("'.' is part of an address")
	}
}

func TestIsCaddyFragmentEntry(t *testing.T) {
	dir := t.TempDir()
	writeCaddyTestFile(t, filepath.Join(dir, "a.caddy"), "")
	writeCaddyTestFile(t, filepath.Join(dir, "b.txt"), "")

	err := os.Mkdir(filepath.Join(dir, "c.caddy"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	got := map[string]bool{}
	for _, entry := range entries {
		got[entry.Name()] = isCaddyFragmentEntry(entry)
	}

	want := map[string]bool{"a.caddy": true, "b.txt": false, "c.caddy": false}
	for name, isFragment := range want {
		if got[name] != isFragment {
			t.Errorf("isCaddyFragmentEntry(%s) = %v, want %v", name, got[name], isFragment)
		}
	}
}
