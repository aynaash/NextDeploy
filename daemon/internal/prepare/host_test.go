package prepare

import (
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// These tests drive LocalHost against the real machine, but only with local
// processes (sh, echo, sleep, chown on our own file) and paths under
// t.TempDir(): nothing here needs root or the network.

func testLocalHost(timeout time.Duration) *LocalHost {
	return &LocalHost{timeout: timeout}
}

func TestNewHostUsesTheDefaultCommandTimeout(t *testing.T) {
	t.Parallel()

	if got := NewHost().timeout; got != defaultCommandTimeout {
		t.Errorf("NewHost timeout = %s, want %s", got, defaultCommandTimeout)
	}
}

func TestLocalHostRun(t *testing.T) {
	t.Parallel()

	host := testLocalHost(time.Minute)

	out, err := host.Run("sh", "-c", "echo hello")
	if err != nil || strings.TrimSpace(out) != "hello" {
		t.Fatalf("Run = %q, %v; want hello, nil", out, err)
	}

	out, err = host.Run("sh", "-c", "echo broken; exit 3")
	if err == nil {
		t.Fatal("a non-zero exit should be an error")
	}
	// The error names the command and carries its output, so the step
	// summary is actionable without re-running anything.
	for _, want := range []string{"sh -c", "exit status 3", "broken"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Run error missing %q: %v", want, err)
		}
	}

	if strings.TrimSpace(out) != "broken" {
		t.Errorf("Run should still return the output on failure, got %q", out)
	}
}

func TestLocalHostRunShell(t *testing.T) {
	t.Parallel()

	host := testLocalHost(time.Minute)

	out, err := host.RunShell("printf %s ok")
	if err != nil || out != "ok" {
		t.Fatalf("RunShell = %q, %v; want ok, nil", out, err)
	}

	_, err = host.RunShell("echo nope >&2; exit 1")
	if err == nil || !strings.Contains(err.Error(), "shell:") || !strings.Contains(err.Error(), "nope") {
		t.Errorf("RunShell error should say shell and carry stderr, got %v", err)
	}
}

// TestLocalHostEnforcesTheCommandTimeout is the regression test for the
// timeout field that was documented ("a hung package manager can't wedge the
// whole run") but never applied: commands ran with exec.Command and no limit.
func TestLocalHostEnforcesTheCommandTimeout(t *testing.T) {
	t.Parallel()

	host := testLocalHost(50 * time.Millisecond)

	for name, run := range map[string]func() error{
		"Run": func() error {
			_, err := host.Run("sleep", "5")

			return err
		},
		"RunShell": func() error {
			_, err := host.RunShell("sleep 5")

			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			start := time.Now()

			err := run()
			if err == nil {
				t.Fatal("a command past its timeout should fail")
			}

			if elapsed := time.Since(start); elapsed > 3*time.Second {
				t.Errorf("command ran %s despite a 50ms timeout", elapsed)
			}
		})
	}
}

func TestLocalHostLookPath(t *testing.T) {
	t.Parallel()

	host := testLocalHost(time.Minute)

	if path, ok := host.LookPath("sh"); !ok || path == "" {
		t.Errorf("LookPath(sh) = %q, %v; want a path", path, ok)
	}

	if path, ok := host.LookPath("nextdeploy-no-such-binary"); ok || path != "" {
		t.Errorf("LookPath of a missing binary = %q, %v; want \"\", false", path, ok)
	}
}

func TestLocalHostFiles(t *testing.T) {
	t.Parallel()

	host := testLocalHost(time.Minute)
	dir := filepath.Join(t.TempDir(), "a", "b")
	file := filepath.Join(dir, "conf")

	if host.Exists(dir) {
		t.Fatal("Exists reported a directory that was never made")
	}

	err := host.MkdirAll(dir, privateDirPerm)
	if err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	err = host.WriteFile(file, []byte("data"), configFilePerm)
	if err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	got, err := host.ReadFile(file)
	if err != nil || string(got) != "data" {
		t.Fatalf("ReadFile = %q, %v; want data, nil", got, err)
	}

	if !host.Exists(file) {
		t.Error("Exists missed a file that was just written")
	}
}

func TestLocalHostFileErrorsKeepTheCause(t *testing.T) {
	t.Parallel()

	host := testLocalHost(time.Minute)
	missing := filepath.Join(t.TempDir(), "missing")

	_, err := host.ReadFile(missing)
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("ReadFile of a missing file = %v, want os.ErrNotExist", err)
	}

	err = host.WriteFile(filepath.Join(missing, "file"), []byte("x"), configFilePerm)
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("WriteFile under a missing dir = %v, want os.ErrNotExist", err)
	}

	// A regular file where a directory should go.
	blocker := filepath.Join(t.TempDir(), "blocker")

	err = os.WriteFile(blocker, nil, secretFilePerm)
	if err != nil {
		t.Fatal(err)
	}

	err = host.MkdirAll(filepath.Join(blocker, "sub"), privateDirPerm)
	if err == nil || !strings.Contains(err.Error(), "create directory") {
		t.Errorf("MkdirAll through a file = %v, want a create directory error", err)
	}
}

func TestOwnerSpec(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct{ owner, group, want string }{
		{"caddy", "caddy", "caddy:caddy"},
		{"root", "", "root"},
	} {
		if got := ownerSpec(testCase.owner, testCase.group); got != testCase.want {
			t.Errorf("ownerSpec(%q, %q) = %q, want %q", testCase.owner, testCase.group, got, testCase.want)
		}
	}
}

// currentAccount is the user running the tests and their primary group.
func currentAccount(t *testing.T) (username, group string) {
	t.Helper()

	account, err := user.Current()
	if err != nil {
		t.Skipf("no current user: %v", err)
	}

	grp, err := user.LookupGroupId(account.Gid)
	if err != nil {
		t.Skipf("no primary group: %v", err)
	}

	return account.Username, grp.Name
}

func TestLocalHostChownToOurselves(t *testing.T) {
	t.Parallel()

	username, group := currentAccount(t)
	host := testLocalHost(time.Minute)
	file := filepath.Join(t.TempDir(), "owned")

	err := os.WriteFile(file, nil, secretFilePerm)
	if err != nil {
		t.Fatal(err)
	}

	// Giving a file to the user (and group) that already own it needs no
	// privileges, so this exercises the real chown(8) path without root.
	for _, grp := range []string{"", group} {
		err = host.Chown(file, username, grp)
		if err != nil {
			t.Errorf("Chown(%q, %q) = %v", username, grp, err)
		}
	}

	err = host.Chown(filepath.Join(t.TempDir(), "missing"), username, "")
	if err == nil {
		t.Error("Chown of a missing path should fail")
	}
}

func TestLocalHostAccounts(t *testing.T) {
	t.Parallel()

	username, group := currentAccount(t)
	host := testLocalHost(time.Minute)

	if !host.UserExists(username) || !host.GroupExists(group) {
		t.Errorf("current user %q / group %q not found", username, group)
	}

	const missing = "nextdeploy-no-such-account"

	if host.UserExists(missing) || host.GroupExists(missing) {
		t.Error("a made-up account was reported as existing")
	}

	if host.UserInGroup(missing, group) || host.UserInGroup(username, missing) {
		t.Error("UserInGroup should be false when the user or group doesn't exist")
	}

	if !host.UserInGroup(username, group) {
		t.Errorf("%s should be in its primary group %s", username, group)
	}
}
