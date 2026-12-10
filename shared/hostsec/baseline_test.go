package hostsec

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

var errNoSuchCommand = errors.New("no such command")

// scriptedSystem is a System rooted at a temp dir whose commands return the
// scripted output for the exact command line, or errNoSuchCommand.
func scriptedSystem(t *testing.T, cmds map[string]string) System {
	t.Helper()

	return System{
		Root: t.TempDir(),
		Run: func(name string, args ...string) (string, error) {
			out, ok := cmds[strings.TrimSpace(name+" "+strings.Join(args, " "))]
			if !ok {
				return "", errNoSuchCommand
			}

			return out, nil
		},
		Country: nil,
		Now:     func() time.Time { return time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC) },
	}
}

// writeRooted writes content at host path p inside sys.Root.
func writeRooted(t *testing.T, sys System, p, content string) {
	t.Helper()

	full := sys.path(p)

	err := os.MkdirAll(filepath.Dir(full), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(full, []byte(content), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

func TestSystemDefaults(t *testing.T) {
	t.Parallel()

	var sys System

	_, err := sys.run("true")
	if !errors.Is(err, errNoRunner) {
		t.Errorf("run without a runner: %v", err)
	}

	if sys.path("/etc/passwd") != "/etc/passwd" {
		t.Error("an unrooted System must use host paths")
	}

	if sys.now().IsZero() {
		t.Error("now() should fall back to the wall clock")
	}
}

func TestLocalSystem(t *testing.T) {
	t.Parallel()

	sys := LocalSystem()
	if sys.Root != "" || sys.Now == nil || sys.Run == nil {
		t.Fatalf("unexpected LocalSystem: %+v", sys)
	}

	_, err := sys.run("nextdeploy-hostsec-no-such-binary")
	if err == nil || !strings.Contains(err.Error(), "run nextdeploy-hostsec-no-such-binary") {
		t.Errorf("missing binary error = %v", err)
	}

	bin, err := exec.LookPath("true")
	if err != nil {
		t.Skip("no `true` binary")
	}

	out, err := runLocal(bin)
	if err != nil || out != "" {
		t.Errorf("runLocal(true) = %q, %v", out, err)
	}
}

func TestSystemReadWrapsError(t *testing.T) {
	t.Parallel()

	sys := scriptedSystem(t, nil)

	_, err := sys.read("/missing")
	if !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "read /missing") {
		t.Errorf("read error = %v", err)
	}
}

func TestGlobStripsRootAndSorts(t *testing.T) {
	t.Parallel()

	sys := scriptedSystem(t, nil)
	writeRooted(t, sys, "/etc/cron.d/b", "")
	writeRooted(t, sys, "/etc/cron.d/a", "")

	got := sys.glob("/etc/cron.d/*")
	if !slices.Equal(got, []string{"/etc/cron.d/a", "/etc/cron.d/b"}) {
		t.Errorf("glob = %v", got)
	}

	if bad := sys.glob("/etc/["); len(bad) != 0 {
		t.Errorf("malformed pattern should match nothing: %v", bad)
	}
}

func TestLoadBaselineErrors(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	corrupt := filepath.Join(dir, "corrupt.json")

	err := os.WriteFile(corrupt, []byte("{"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	_, found, err := LoadBaseline(corrupt)
	if found || err == nil || !strings.Contains(err.Error(), "corrupt baseline") {
		t.Errorf("corrupt: found=%v err=%v", found, err)
	}

	_, found, err = LoadBaseline(dir) // a directory can't be read as a file.
	if found || err == nil || !strings.Contains(err.Error(), "read baseline") {
		t.Errorf("directory: found=%v err=%v", found, err)
	}
}

func TestSaveBaselineErrors(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	blocker := filepath.Join(dir, "file")

	err := os.WriteFile(blocker, nil, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	base := Baseline{CreatedAt: time.Time{}, Users: nil, SSHKeys: nil, Files: nil, Services: nil, Listeners: nil}

	err = SaveBaseline(filepath.Join(blocker, "sub", "baseline.json"), &base)
	if err == nil || !strings.Contains(err.Error(), "create ") {
		t.Errorf("parent is a file: %v", err)
	}

	target := filepath.Join(dir, "target")

	// The old fixed temp name, target.tmp, is taken: the write no longer uses
	// it (a planted link there was followed as root), so it still succeeds.
	err = os.Mkdir(target+".tmp", 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = SaveBaseline(target, &base)
	if err != nil {
		t.Errorf("a taken target.tmp must not matter: %v", err)
	}

	info, err := os.Stat(target + ".tmp")
	if err != nil || !info.IsDir() {
		t.Errorf("target.tmp was touched: %v", err)
	}

	if os.Geteuid() == 0 {
		return // root writes into a read-only directory anyway.
	}

	readOnly := filepath.Join(dir, "ro")

	err = os.Mkdir(readOnly, 0o500)
	if err != nil {
		t.Fatal(err)
	}

	err = SaveBaseline(filepath.Join(readOnly, "baseline.json"), &base)
	if err == nil || !strings.Contains(err.Error(), "write ") {
		t.Errorf("read-only dir: %v", err)
	}
}

func TestWriteFileAtomicRenameError(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	target := filepath.Join(dir, "target")

	err := os.MkdirAll(filepath.Join(target, "child"), 0o750) // a non-empty dir can't be replaced.
	if err != nil {
		t.Fatal(err)
	}

	err = writeFileAtomic(target, []byte("x"))
	if err == nil || !strings.Contains(err.Error(), "rename ") {
		t.Errorf("rename over a non-empty dir: %v", err)
	}
}

func TestIsNoLoginShell(t *testing.T) {
	t.Parallel()

	tests := map[string]bool{
		"/usr/sbin/nologin": true, "/bin/false": true, "": true, "/sbin/halt": true,
		"/bin/bash": false, "/usr/bin/zsh": false,
	}
	for shell, want := range tests {
		if got := isNoLoginShell(shell); got != want {
			t.Errorf("isNoLoginShell(%q) = %v, want %v", shell, got, want)
		}
	}
}

func TestLoginUsers(t *testing.T) {
	t.Parallel()

	sys := scriptedSystem(t, nil)
	if loginUsers(sys) != nil {
		t.Error("no /etc/passwd should mean no users")
	}

	writeRooted(t, sys, "/etc/passwd", "root:x:0:0:root:/root:/usr/sbin/nologin\n"+
		"daemon:x:1:1:daemon:/usr/sbin:/usr/sbin/nologin\nalice:x:1000:1000::/home/alice:/bin/bash\nshort:x\n")

	users := loginUsers(sys)
	names := make([]string, 0, len(users))

	for _, u := range users {
		names = append(names, u.key())
	}

	want := []string{"root:0:/usr/sbin/nologin", "alice:1000:/bin/bash"}
	if !slices.Equal(names, want) {
		t.Errorf("loginUsers = %v, want %v", names, want)
	}
}

func TestKeyFingerprint(t *testing.T) {
	t.Parallel()

	const blob = "AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl"

	tests := []struct {
		name, line, prefix string
		exact              bool
	}{
		{name: "blank", line: "   ", prefix: "", exact: true},
		{name: "comment", line: "# my key", prefix: "", exact: true},
		{name: "no comment", line: "ssh-ed25519 " + blob, prefix: "SHA256:", exact: false},
		{name: "with comment", line: "ssh-ed25519 " + blob + " me@laptop", prefix: "SHA256:", exact: false},
		{name: "ecdsa type", line: "ecdsa-sha2-nistp256 " + blob, prefix: "SHA256:", exact: false},
		{name: "bad base64", line: "ssh-ed25519 !!!notbase64", prefix: "unparsed:", exact: false},
		{name: "garbage", line: "hello world", prefix: "unparsed:", exact: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			got := keyFingerprint(test.line)
			if test.exact && got != test.prefix {
				t.Errorf("keyFingerprint(%q) = %q, want %q", test.line, got, test.prefix)
			}

			if !strings.HasPrefix(got, test.prefix) {
				t.Errorf("keyFingerprint(%q) = %q, want prefix %q", test.line, got, test.prefix)
			}
		})
	}

	if got := keyFingerprint("ssh-ed25519 " + blob + " me@laptop"); !strings.HasSuffix(got, " me@laptop") {
		t.Errorf("comment dropped: %q", got)
	}
}

func TestAuthorizedKeysDedupes(t *testing.T) {
	t.Parallel()

	sys := scriptedSystem(t, nil)
	if authorizedKeys(sys, "") != nil {
		t.Error("no home should mean no keys")
	}

	writeRooted(t, sys, "/home/a/.ssh/authorized_keys", opKey+"\n# comment\n")
	writeRooted(t, sys, "/home/a/.ssh/authorized_keys2", opKey+"\n")

	if got := authorizedKeys(sys, "/home/a"); len(got) != 1 {
		t.Errorf("authorizedKeys = %v", got)
	}
}

const listUnitsCommand = "systemctl list-unit-files --state=enabled --type=service,timer --no-legend --no-pager"

// TestEnabledServicesAllowsOnlyNextDeployUnits is finding D21: only the
// exact units NextDeploy creates are left out of the baseline, so an
// attacker's nextdeploy-evil.service is a new boot service.
func TestEnabledServicesAllowsOnlyNextDeployUnits(t *testing.T) {
	t.Parallel()

	sys := scriptedSystem(t, map[string]string{listUnitsCommand: strings.Join([]string{
		"nextdeployd.service enabled",
		"nextdeploy-shop-r1.service enabled",
		"nextdeploy-shop.service enabled",
		"nextdeploy-shop-r9.service enabled",
		"nextdeploy-evil.service enabled",
		"nextdeploy.timer enabled",
	}, "\n")})
	writeRooted(t, sys, "/opt/nextdeploy/apps/shop/releases/r1/server.js", "x")

	want := []string{"nextdeploy-evil.service", "nextdeploy-shop-r9.service", "nextdeploy.timer"}
	if got := enabledServices(sys, DefaultAppsDir); !slices.Equal(got, want) {
		t.Errorf("enabledServices = %v, want %v", got, want)
	}

	opts := emptyOptions().withDefaults()
	opts.HasBaseline = true

	got := checkServices(sys, &opts)
	if len(got) != 1 || got[0].Severity != High || !slices.Contains(got[0].Detail, "nextdeploy-evil.service") {
		t.Errorf("checkServices = %+v", got)
	}
}

func TestEnabledServices(t *testing.T) {
	t.Parallel()

	sys := scriptedSystem(t, map[string]string{
		listUnitsCommand: "z.service enabled\nnextdeployd.service enabled\na.timer enabled\n\n",
	})
	if got := enabledServices(sys, DefaultAppsDir); !slices.Equal(got, []string{"a.timer", "z.service"}) {
		t.Errorf("enabledServices = %v", got)
	}

	if enabledServices(scriptedSystem(t, nil), DefaultAppsDir) != nil {
		t.Error("systemctl failure should mean no services")
	}
}

func TestWatchedFilesSkipsDirectories(t *testing.T) {
	t.Parallel()

	sys := scriptedSystem(t, nil)
	writeRooted(t, sys, "/etc/sudoers", "root ALL=(ALL) ALL\n")
	writeRooted(t, sys, "/etc/cron.d/sub/inner", "")

	got := watchedFiles(sys)
	if !slices.Equal(got, []string{"/etc/sudoers"}) {
		t.Errorf("watchedFiles = %v", got)
	}

	hashes := hashFiles(sys, append(got, "/etc/missing"))
	if len(hashes) != 1 || len(hashes["/etc/sudoers"]) != 64 {
		t.Errorf("hashFiles = %v", hashes)
	}
}
