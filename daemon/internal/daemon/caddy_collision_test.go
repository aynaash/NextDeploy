package daemon

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func newTestCaddyManager(t *testing.T) *CaddyManager {
	t.Helper()

	return &CaddyManager{
		configDir: t.TempDir(), mainCaddyfile: filepath.Join(t.TempDir(), "Caddyfile"), tlsDir: "", dnsTokenDir: "", lookupCaddyGID: nil,
		lockPath: testCaddyLockPath(t), superseded: newSupersededRegistry(), lockHeld: false, onLockTaken: nil,
	}
}

func writeFragment(t *testing.T, manager *CaddyManager, appName, body string) string {
	t.Helper()

	path := filepath.Join(manager.configDir, appName+".caddy")

	err := os.WriteFile(path, []byte(body), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	return path
}

// supersedeClaiming supersedes every other app's fragment claiming one of
// addrs, as GenerateConfig does once its sandbox validation passed, and
// returns the apps superseded.
func supersedeClaiming(manager *CaddyManager, appName string, addrs []string) ([]string, error) {
	claiming, err := manager.fragmentsClaiming(addrs, appName)
	if err != nil {
		return nil, err
	}

	fragments, err := manager.supersedeFragments(claiming)

	apps := make([]string, 0, len(fragments))
	for _, frag := range fragments {
		apps = append(apps, frag.app)
	}

	if len(apps) == 0 {
		apps = nil
	}

	return apps, err
}

func TestSiteAddrs(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want []string
	}{
		{"single", "a.com {\n\troot * /x\n}\n", []string{"a.com"}},
		{"comma list", "a.com, www.a.com {\n}\n", []string{"a.com", "www.a.com"}},
		{"leading newline", "\na.com,www.a.com {\n}\n", []string{"a.com", "www.a.com"}},
		{"tabs", "a.com,\twww.a.com\t{\n}\n", []string{"a.com", "www.a.com"}},
		{"no brace", "a.com", []string{"a.com"}},
		{"empty", "", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := siteAddrs([]byte(c.in)); !reflect.DeepEqual(got, c.want) {
				t.Errorf("siteAddrs(%q) = %v, want %v", c.in, got, c.want)
			}
		})
	}
}

func TestSupersedeConflictsRemovesStaleFragment(t *testing.T) {
	manager := newTestCaddyManager(t)
	stale := writeFragment(t, manager, "old", "a.com, www.a.com {\n\troot * /old\n}\n")
	unrelated := writeFragment(t, manager, "other", "b.com {\n\troot * /other\n}\n")

	superseded, err := supersedeClaiming(manager, "new", []string{"a.com", "www.a.com"})
	if err != nil {
		t.Fatalf("supersedeClaiming: %v", err)
	}

	if !reflect.DeepEqual(superseded, []string{"old"}) {
		t.Errorf("superseded = %v, want [old]", superseded)
	}

	_, err = os.Stat(stale)
	if !os.IsNotExist(err) {
		t.Error("stale fragment was not removed")
	}

	_, err = os.Stat(unrelated)
	if err != nil {
		t.Errorf("unrelated fragment was removed: %v", err)
	}
}

func TestSupersedeConflictsPartialOverlapStillCollides(t *testing.T) {
	// Caddy's constraint is per site address, so sharing even ONE address is a
	// collision — the old fragment must go even if its other address differs.
	manager := newTestCaddyManager(t)
	writeFragment(t, manager, "old", "a.com, legacy.a.com {\n}\n")

	superseded, err := supersedeClaiming(manager, "new", []string{"a.com", "www.a.com"})
	if err != nil {
		t.Fatalf("supersedeClaiming: %v", err)
	}

	if !reflect.DeepEqual(superseded, []string{"old"}) {
		t.Errorf("superseded = %v, want [old]", superseded)
	}
}

func TestSupersedeConflictsSpareOwnFragment(t *testing.T) {
	// Re-deploying the same app must not delete its own fragment — the commit
	// step overwrites it atomically, and removing it first would open a window
	// where the site is unrouted.
	manager := newTestCaddyManager(t)
	own := writeFragment(t, manager, "myapp", "a.com {\n}\n")

	superseded, err := supersedeClaiming(manager, "myapp", []string{"a.com"})
	if err != nil {
		t.Fatalf("supersedeClaiming: %v", err)
	}

	if len(superseded) != 0 {
		t.Errorf("superseded = %v, want none", superseded)
	}

	_, err = os.Stat(own)
	if err != nil {
		t.Errorf("own fragment was removed: %v", err)
	}
}

func TestSupersedeConflictsNoOpWhenNoOverlap(t *testing.T) {
	manager := newTestCaddyManager(t)
	keep := writeFragment(t, manager, "other", "b.com {\n}\n")

	superseded, err := supersedeClaiming(manager, "new", []string{"a.com"})
	if err != nil {
		t.Fatalf("supersedeClaiming: %v", err)
	}

	if len(superseded) != 0 {
		t.Errorf("superseded = %v, want none", superseded)
	}

	_, err = os.Stat(keep)
	if err != nil {
		t.Errorf("unrelated fragment was removed: %v", err)
	}
}

func TestSupersedeConflictsIgnoresNonFragments(t *testing.T) {
	manager := newTestCaddyManager(t)

	notes := filepath.Join(manager.configDir, "notes.txt")

	err := os.WriteFile(notes, []byte("a.com {\n}\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = os.MkdirAll(filepath.Join(manager.configDir, "sub.caddy"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	superseded, err := supersedeClaiming(manager, "new", []string{"a.com"})
	if err != nil {
		t.Fatalf("supersedeClaiming: %v", err)
	}

	if len(superseded) != 0 {
		t.Errorf("superseded = %v, want none", superseded)
	}

	_, err = os.Stat(notes)
	if err != nil {
		t.Error("a non-.caddy file was removed")
	}
}

func TestSupersedeConflictsMissingDirIsNotAnError(t *testing.T) {
	manager := &CaddyManager{
		configDir: filepath.Join(t.TempDir(), "absent"), mainCaddyfile: filepath.Join(t.TempDir(), "Caddyfile"), tlsDir: "", dnsTokenDir: "", lookupCaddyGID: nil,
		lockPath: testCaddyLockPath(t), superseded: newSupersededRegistry(), lockHeld: false, onLockTaken: nil,
	}

	superseded, err := supersedeClaiming(manager, "new", []string{"a.com"})
	if err != nil {
		t.Fatalf("supersedeClaiming on a missing dir: %v", err)
	}

	if len(superseded) != 0 {
		t.Errorf("superseded = %v, want none", superseded)
	}
}

func TestFragmentsClaimingNamesTheConflict(t *testing.T) {
	// This is what turns the opaque "ambiguous site definition" JSON dump into
	// an answer: the daemon already knows which app owns the domain.
	manager := newTestCaddyManager(t)
	writeFragment(t, manager, "exampleapp-old", "example.com {\n}\n")
	writeFragment(t, manager, "elsewhere", "other.example.com {\n}\n")

	claiming, err := manager.fragmentsClaiming([]string{"example.com"}, "exampleapp")
	if err != nil {
		t.Fatalf("fragmentsClaiming: %v", err)
	}

	if !reflect.DeepEqual(claiming, []string{"exampleapp-old"}) {
		t.Fatalf("claiming = %v, want [exampleapp-old]", claiming)
	}

	// And the name is what an operator would search for.
	if !strings.Contains(strings.Join(claiming, ","), "exampleapp-old") {
		t.Error("conflict name not usable in an error message")
	}
}

// The takeover warning must name commands that exist: the laptop CLI's
// destroy has no --appName flag, the daemon's does.
func TestSupersededWarningNamesRealCommands(t *testing.T) {
	t.Parallel()

	got := supersededWarning("blog", "my-app")

	if strings.Contains(got, "nextdeploy destroy --appName") {
		t.Errorf("warning tells the user to pass --appName to the CLI, which has no such flag: %q", got)
	}

	for _, want := range []string{"`nextdeploy destroy` from its project", "`sudo nextdeployd destroy --appName=my-app`"} {
		if !strings.Contains(got, want) {
			t.Errorf("warning = %q, want it to contain %q", got, want)
		}
	}
}
