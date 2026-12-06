package nextcore

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGetNextJsVersion(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		content string // Empty means no package.json is written.
		want    string
		wantErr error
	}{
		{name: "dependency", content: `{"dependencies":{"next":"15.1.0"}}`, want: "15.1.0", wantErr: nil},
		{name: "dev dependency", content: `{"devDependencies":{"next":"^14"}}`, want: "^14", wantErr: nil},
		{
			name:    "dependency wins over dev",
			content: `{"dependencies":{"next":"1"},"devDependencies":{"next":"2"}}`,
			want:    "1",
			wantErr: nil,
		},
		{name: "no next", content: `{"dependencies":{"react":"19"}}`, want: "", wantErr: errNextDependencyNotFound},
		{name: "missing file", content: "", want: "", wantErr: errNextPackageJSONNotFound},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			if testCase.content != "" {
				writeMetadataTestFile(t, dir, "package.json", testCase.content)
			}

			got, err := GetNextJsVersion(filepath.Join(dir, "package.json"))
			if !errors.Is(err, testCase.wantErr) {
				t.Fatalf("err = %v, want %v", err, testCase.wantErr)
			}

			if got != testCase.want {
				t.Fatalf("version = %q, want %q", got, testCase.want)
			}
		})
	}
}

func TestGetNextJsVersionErrorText(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "package.json")

	_, err := GetNextJsVersion(path)
	if err == nil || err.Error() != "package.json not found at "+path {
		t.Fatalf("missing-file text changed: %v", err)
	}

	writeMetadataTestFile(t, dir, "package.json", "{")

	_, err = GetNextJsVersion(path)
	if err == nil || !strings.HasPrefix(err.Error(), "error parsing package.json: ") {
		t.Fatalf("parse error text changed: %v", err)
	}

	writeMetadataTestFile(t, dir, "package.json", `{}`)

	_, err = GetNextJsVersion(path)
	if err == nil || err.Error() != "next.js dependency not found in package.json" {
		t.Fatalf("not-found text changed: %v", err)
	}
}

func TestGetNextJsVersionReadError(t *testing.T) {
	t.Parallel()

	// Reading a directory fails with something other than ErrNotExist.
	_, err := GetNextJsVersion(t.TempDir())
	if err == nil || !strings.HasPrefix(err.Error(), "error reading package.json: ") {
		t.Fatalf("got %v", err)
	}
}

func TestIsNextJSProject(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		files      map[string]string
		dirs       []string
		want       bool
		wantReason string
	}{
		{name: "no package.json", files: nil, dirs: nil, want: false, wantReason: "no package.json found"},
		{
			name: "next dependency", files: map[string]string{"package.json": `{"dependencies":{"next":"15"}}`},
			dirs: nil, want: true, wantReason: "",
		},
		{
			name: "next dev dependency", files: map[string]string{"package.json": `{"devDependencies":{"next":"15"}}`},
			dirs: nil, want: true, wantReason: "",
		},
		{
			name: "next script", files: map[string]string{"package.json": `{"scripts":{"dev":"NEXT dev"}}`},
			dirs: nil, want: true, wantReason: "",
		},
		{
			name:  "next-env.d.ts marker",
			files: map[string]string{"package.json": `{}`, "next-env.d.ts": ""},
			dirs:  nil, want: true, wantReason: "",
		},
		{
			name: "Pages dir (case-insensitive)", files: map[string]string{"package.json": `{}`},
			dirs: []string{"Pages"}, want: true, wantReason: "",
		},
		{
			name: "plain node project", files: map[string]string{"package.json": `{"dependencies":{"express":"4"}}`},
			dirs: []string{"lib"}, want: false,
			wantReason: "no Next.js dependencies, scripts, or project structure found",
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			for rel, content := range testCase.files {
				writeMetadataTestFile(t, dir, rel, content)
			}

			for _, sub := range testCase.dirs {
				err := os.MkdirAll(filepath.Join(dir, sub), 0o750)
				if err != nil {
					t.Fatal(err)
				}
			}

			got, reason, err := IsNextJSProject(dir)
			if err != nil {
				t.Fatal(err)
			}

			if got != testCase.want || reason != testCase.wantReason {
				t.Fatalf("got (%v, %q), want (%v, %q)", got, reason, testCase.want, testCase.wantReason)
			}
		})
	}
}

func TestIsNextJSProjectBadPackageJSON(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeMetadataTestFile(t, dir, "package.json", "{")

	_, _, err := IsNextJSProject(dir)
	if err == nil {
		t.Fatal("malformed package.json should error")
	}
}

func TestReadPackageJSON(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	_, err := readPackageJSON(dir)
	if !errors.Is(err, errNoPackageJSON) {
		t.Fatalf("missing: got %v", err)
	}

	writeMetadataTestFile(t, dir, "package.json", `{"name":"app","private":true}`)

	pkg, err := readPackageJSON(dir)
	if err != nil || pkg.Name != "app" || !pkg.Private {
		t.Fatalf("got (%+v, %v)", pkg, err)
	}

	unreadable := filepath.Join(dir, "nested")
	writeMetadataTestFile(t, unreadable, "package.json/x", "")

	_, err = readPackageJSON(unreadable)
	if err == nil || errors.Is(err, errNoPackageJSON) {
		t.Fatalf("package.json that is a dir should be a read error, got %v", err)
	}
}

func TestHasNextJSStructureIgnoresFilesNamedLikeDirs(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeMetadataTestFile(t, dir, "app", "a file, not a directory")

	if hasNextJSStructure(dir) {
		t.Fatal("a regular file named app must not count")
	}

	if hasNextJSStructure(filepath.Join(dir, "missing")) {
		t.Fatal("unreadable dir must not count")
	}
}

func TestValidateNextJSProject(t *testing.T) {
	t.Parallel()

	nextDir := t.TempDir()
	writeMetadataTestFile(t, nextDir, "package.json", `{"dependencies":{"next":"15"}}`)

	err := ValidateNextJSProject(nil, []string{nextDir})
	if err != nil {
		t.Fatalf("valid project: %v", err)
	}

	plainDir := t.TempDir()
	writeMetadataTestFile(t, plainDir, "package.json", `{}`)

	err = ValidateNextJSProject(nil, []string{plainDir})
	if !errors.Is(err, errNotNextJSProject) {
		t.Fatalf("plain project: got %v", err)
	}

	wantText := "directory '" + plainDir + "' is not a Next.js project: " +
		"no Next.js dependencies, scripts, or project structure found"
	if err.Error() != wantText {
		t.Fatalf("text changed:\n got %q\nwant %q", err.Error(), wantText)
	}

	badDir := t.TempDir()
	writeMetadataTestFile(t, badDir, "package.json", "{")

	err = ValidateNextJSProject(nil, []string{badDir})
	if err == nil || !strings.HasPrefix(err.Error(), "failed to validate Next.js project: ") {
		t.Fatalf("bad package.json: got %v", err)
	}
}

func TestValidateNextJSProjectDirectoryErrors(t *testing.T) {
	t.Parallel()

	missing := filepath.Join(t.TempDir(), "missing")

	err := ValidateNextJSProject(nil, []string{missing})
	if !errors.Is(err, errProjectDirNotExist) {
		t.Fatalf("missing dir: got %v", err)
	}

	if !strings.HasSuffix(err.Error(), "directory '"+missing+"' does not exist") {
		t.Fatalf("missing dir text changed: %q", err.Error())
	}

	file := filepath.Join(t.TempDir(), "file")
	writeMetadataTestFile(t, filepath.Dir(file), "file", "")

	err = ValidateNextJSProject(nil, []string{file})
	if !errors.Is(err, errProjectPathNotDir) || !strings.HasSuffix(err.Error(), "'"+file+"' is not a directory") {
		t.Fatalf("file instead of dir: got %v", err)
	}
}

func TestValidateNextJSProjectDefaultsToCwd(t *testing.T) {
	dir := t.TempDir()
	writeMetadataTestFile(t, dir, "package.json", `{"devDependencies":{"next":"15"}}`)
	t.Chdir(dir)

	err := ValidateNextJSProject(nil, nil)
	if err != nil {
		t.Fatalf("cwd project: %v", err)
	}
}
