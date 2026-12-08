package nextcompile

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

type parseCase struct {
	name    string
	in      string
	major   int
	minor   int
	patch   int
	wantErr error
}

func TestParseNextVersion(t *testing.T) {
	cases := []parseCase{
		{"exact", "14.2.3", 14, 2, 3, nil},
		{"caret", "^15.0.1", 15, 0, 1, nil},
		{"tilde", "~13.4.19", 13, 4, 19, nil},
		{"range", ">= 14.1.0", 14, 1, 0, nil},
		{"bounded range", ">=15.2.0 <17", 15, 2, 0, nil},
		{"alternatives", "15.5.0 || 16.1.0", 15, 5, 0, nil},
		{"v prefix", "v16.4.6", 16, 4, 6, nil},
		{"canary", "15.0.0-canary.42", 15, 0, 0, nil},
		{"rc", "14.0.0-rc.1", 14, 0, 0, nil},
		{"build metadata", "14.2.5+sha.1", 14, 2, 5, nil},
		{"two-segment", "14.2", 14, 2, 0, nil},
		{"patch with suffix", "14.2.7x", 14, 2, 7, nil},
		{"patch without digits", "14.2.x", 14, 2, 0, nil},
		{"workspace", "workspace:*", 0, 0, 0, errVersionDetectFormat},
		{"empty", "", 0, 0, 0, errVersionDetectEmpty},
		{"only operators", " ^~ ", 0, 0, 0, errVersionDetectEmpty},
		{"garbage", "latest", 0, 0, 0, errVersionDetectFormat},
		{"bad major", "x.2.3", 0, 0, 0, strconv.ErrSyntax},
		{"bad minor", "14.y.3", 0, 0, 0, strconv.ErrSyntax},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) { runParseCase(t, &testCase) })
	}
}

func runParseCase(t *testing.T, testCase *parseCase) {
	t.Helper()

	version, err := parseNextVersion(testCase.in)
	if version.Raw != testCase.in {
		t.Errorf("Raw not preserved: got %q, want %q", version.Raw, testCase.in)
	}

	if testCase.wantErr != nil {
		if err == nil {
			t.Fatalf("expected error for %q, got %+v", testCase.in, version)
		}

		if !errors.Is(err, testCase.wantErr) {
			t.Fatalf("error for %q = %v, want it to wrap %v", testCase.in, err, testCase.wantErr)
		}

		return
	}

	if err != nil {
		t.Fatalf("unexpected error for %q: %v", testCase.in, err)
	}

	if version.Major != testCase.major || version.Minor != testCase.minor || version.Patch != testCase.patch {
		t.Errorf("got %d.%d.%d, want %d.%d.%d",
			version.Major, version.Minor, version.Patch, testCase.major, testCase.minor, testCase.patch)
	}
}

func TestParseSemver_ErrorNamesTheDependency(t *testing.T) {
	_, err := parseReactVersion("")
	if err == nil || err.Error() != "react: empty version" {
		t.Fatalf("err = %v, want %q", err, "react: empty version")
	}
}

func TestParseLeadingPatch(t *testing.T) {
	overflow := strconv.FormatUint(math.MaxUint64, 10) + "0"

	cases := []struct {
		segment string
		want    int
	}{
		{"19", 19},
		{"0rc1", 0},
		{"7-beta", 7},
		{"x", 0},
		{"", 0},
		{overflow, 0},
	}
	for _, testCase := range cases {
		if got := parseLeadingPatch(testCase.segment); got != testCase.want {
			t.Errorf("parseLeadingPatch(%q) = %d, want %d", testCase.segment, got, testCase.want)
		}
	}
}

func TestTakeLeadingDigits(t *testing.T) {
	cases := map[string]string{"123abc": "123", "abc": "", "42": "42", "": ""}
	for segment, want := range cases {
		if got := takeLeadingDigits(segment); got != want {
			t.Errorf("takeLeadingDigits(%q) = %q, want %q", segment, got, want)
		}
	}
}

func TestRuntimeVariant(t *testing.T) {
	cases := []struct {
		major int
		want  string
	}{
		{13, "v13"},
		{14, "v14"},
		{15, "v15"},
		{16, "v15"}, // newer defaults forward.
		{12, "v14"}, // older defaults to safe middle.
	}
	for _, testCase := range cases {
		got := versionDetectTestMajor(testCase.major).RuntimeVariant()
		if got != testCase.want {
			t.Errorf("major=%d: got %q, want %q", testCase.major, got, testCase.want)
		}
	}
}

func TestDetectVersions_AppPackageJSON(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "package.json"), `{
		"name": "my-app",
		"dependencies": {
			"next": "14.2.3",
			"react": "18.3.1"
		}
	}`)

	nextVersion, reactVersion, err := DetectVersions(dir)
	if err != nil {
		t.Fatalf("DetectVersions: %v", err)
	}

	if nextVersion.Major != 14 || nextVersion.Minor != 2 || nextVersion.Patch != 3 {
		t.Errorf("next: got %+v, want 14.2.3", nextVersion)
	}

	if reactVersion.Major != 18 || reactVersion.Minor != 3 {
		t.Errorf("react: got %+v, want 18.3.x", reactVersion)
	}
}

func TestDetectVersions_NodeModulesNextPackage(t *testing.T) {
	dir := t.TempDir()

	nextDir := filepath.Join(dir, "node_modules", "next")

	err := os.MkdirAll(nextDir, 0o750)
	if err != nil {
		t.Fatal(err)
	}

	writeFile(t, filepath.Join(nextDir, "package.json"), `{
		"name": "next",
		"version": "15.0.0-canary.42",
		"dependencies": {"react": "19.0.0-rc.0"}
	}`)

	nextVersion, reactVersion, err := DetectVersions(dir)
	if err != nil {
		t.Fatalf("DetectVersions: %v", err)
	}

	if nextVersion.Major != 15 || nextVersion.Raw != "15.0.0-canary.42" {
		t.Errorf("next: got %+v, want 15.0.0-canary.42", nextVersion)
	}

	if reactVersion.Major != 19 {
		t.Errorf("react: got %+v, want major=19", reactVersion)
	}

	if nextVersion.RuntimeVariant() != "v15" {
		t.Errorf("runtime variant: got %q, want v15", nextVersion.RuntimeVariant())
	}
}

// The app's package.json declares a range; the build ran the installed
// version, and the runtime picks Next's defaults and wire formats by it.
func TestDetectVersions_InstalledVersionBeatsDeclaredRange(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "package.json"), `{"dependencies": {"next": "^16.0.10", "react": "^19.2.0"}}`)
	writeFile(t, filepath.Join(dir, "node_modules", "next", "package.json"), `{"name": "next", "version": "16.4.6"}`)
	writeFile(t, filepath.Join(dir, "node_modules", "react", "package.json"), `{"name": "react", "version": "19.2.9"}`)

	nextVersion, reactVersion, err := DetectVersions(dir)
	if err != nil {
		t.Fatalf("DetectVersions: %v", err)
	}

	if nextVersion.Raw != "16.4.6" || nextVersion.Minor != 4 {
		t.Errorf("next = %+v, want the installed 16.4.6", nextVersion)
	}

	if reactVersion.Raw != "19.2.9" {
		t.Errorf("react = %+v, want the installed 19.2.9", reactVersion)
	}
}

// <project>/.next/standalone has only the app's package.json; the installed
// next is hoisted to the project's (or a monorepo root's) node_modules.
func TestDetectVersions_HoistedInstalledVersion(t *testing.T) {
	root := t.TempDir()
	standalone := filepath.Join(root, "apps", "web", ".next", "standalone")
	writeFile(t, filepath.Join(standalone, "package.json"), `{"dependencies": {"next": "^15.3.0"}}`)
	writeFile(t, filepath.Join(root, "node_modules", "next", "package.json"), `{"name": "next", "version": "15.5.9"}`)
	// A package.json named something else under node_modules/next is not it.
	writeFile(t, filepath.Join(root, "apps", "node_modules", "next", "package.json"), `{"name": "not-next", "version": "1.0.0"}`)

	nextVersion, _, err := DetectVersions(standalone)
	if err != nil {
		t.Fatalf("DetectVersions: %v", err)
	}

	if nextVersion.Raw != "15.5.9" {
		t.Errorf("next = %+v, want the hoisted 15.5.9", nextVersion)
	}
}

func TestDetectVersions_DevDependenciesAndUnparseableReact(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "package.json"), `{
		"devDependencies": {"next": "^14.1.0", "react": "latest"}
	}`)

	nextVersion, reactVersion, err := DetectVersions(dir)
	if err != nil {
		t.Fatalf("DetectVersions: %v", err)
	}

	if nextVersion.Major != 14 || nextVersion.Minor != 1 {
		t.Errorf("next: got %+v, want 14.1", nextVersion)
	}

	// React is best-effort: an unparseable spec keeps Raw and zero numbers.
	want := manifestTestReact("latest")
	if reactVersion != want {
		t.Errorf("react = %+v, want %+v", reactVersion, want)
	}
}

func TestDetectVersions_UnparseableNextIsAnError(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "package.json"), `{"dependencies": {"next": "workspace:*"}}`)

	_, _, err := DetectVersions(dir)
	if !errors.Is(err, errVersionDetectFormat) {
		t.Fatalf("err = %v, want errVersionDetectFormat", err)
	}
}

func TestDetectVersions_NotFound(t *testing.T) {
	dir := t.TempDir()

	_, _, err := DetectVersions(dir)
	if !errors.Is(err, ErrVersionNotFound) {
		t.Fatalf("expected ErrVersionNotFound, got %v", err)
	}
}

func TestReadPackageJSON_Shapes(t *testing.T) {
	cases := []struct {
		name      string
		body      string
		wantNext  string
		wantReact string
		wantFound bool
	}{
		{
			"next package itself", `{"name":"next","version":"15.1.0","dependencies":{"react":"19.0.0"}}`,
			"15.1.0", "19.0.0", true,
		},
		{
			"next package without version falls back to deps", `{"name":"next","dependencies":{"next":"14.0.0"}}`,
			"14.0.0", "", true,
		},
		{"consumer deps", `{"dependencies":{"next":"14.2.3","react":"18.3.1"}}`, "14.2.3", "18.3.1", true},
		{"consumer devDeps", `{"devDependencies":{"next":"13.5.0"}}`, "13.5.0", "", true},
		{"no next anywhere", `{"dependencies":{"react":"18.3.1"}}`, "", "", false},
		{"malformed json", `{not json`, "", "", false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "package.json")
			writeFile(t, path, testCase.body)

			gotNext, gotReact, found := readPackageJSON(path)
			if gotNext != testCase.wantNext || gotReact != testCase.wantReact || found != testCase.wantFound {
				t.Errorf("readPackageJSON = (%q, %q, %v), want (%q, %q, %v)",
					gotNext, gotReact, found, testCase.wantNext, testCase.wantReact, testCase.wantFound)
			}
		})
	}

	t.Run("missing file", func(t *testing.T) {
		_, _, found := readPackageJSON(filepath.Join(t.TempDir(), "absent.json"))
		if found {
			t.Error("missing file must report not found")
		}
	})
}

func TestLookupDep(t *testing.T) {
	if got := lookupDep(nil, "next"); got != "" {
		t.Errorf("lookupDep(nil) = %q, want empty", got)
	}

	if got := lookupDep(map[string]string{"next": "14"}, "next"); got != "14" {
		t.Errorf("lookupDep = %q, want 14", got)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()

	dir := filepath.Dir(path)

	err := os.MkdirAll(dir, 0o750)
	if err != nil {
		t.Fatal(err)
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		closeErr := root.Close()
		if closeErr != nil {
			t.Fatal(closeErr)
		}
	}()

	err = root.WriteFile(filepath.Base(path), []byte(content), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

// versionDetectTestMajor builds a NextVersion with only Major set.
func versionDetectTestMajor(major int) NextVersion {
	return NextVersion{Major: major, Minor: 0, Patch: 0, Raw: ""}
}
