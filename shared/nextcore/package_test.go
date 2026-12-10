package nextcore

import (
	"errors"
	"testing"
)

// clearPackageManagerEnv blanks the installer env vars DetectPackageManager
// reads so the host environment cannot skew scores.
func clearPackageManagerEnv(t *testing.T) {
	t.Helper()

	for _, envVar := range packageManagerEnvVars() {
		t.Setenv(envVar.name, "")
	}
}

func TestDetectPackageManagerNoPackageJSON(t *testing.T) {
	clearPackageManagerEnv(t)

	got, err := DetectPackageManager(t.TempDir())
	if !errors.Is(err, errNotNodeProject) || got != Unknown {
		t.Fatalf("got (%q, %v), want (unknown, errNotNodeProject)", got, err)
	}

	if err.Error() != "not a Node.js project" {
		t.Fatalf("error text changed: %q", err.Error())
	}
}

func TestDetectPackageManagerFiles(t *testing.T) {
	cases := []struct {
		name        string
		packageJSON string // Empty means a minimal {"name":"app"}.
		files       map[string]string
		want        PackageManager
	}{
		{name: "pnpm lockfile", packageJSON: "", files: map[string]string{"pnpm-lock.yaml": ""}, want: PNPM},
		{name: "yarn lockfile", packageJSON: "", files: map[string]string{"yarn.lock": ""}, want: Yarn},
		{name: "npm lockfile", packageJSON: "", files: map[string]string{"package-lock.json": "{}"}, want: NPM},
		{name: "bun text lockfile", packageJSON: "", files: map[string]string{"bun.lock": ""}, want: BUN},
		{name: "bunfig only", packageJSON: "", files: map[string]string{"bunfig.toml": ""}, want: BUN},
		{name: "yarn store dir", packageJSON: "", files: map[string]string{".yarn/releases/x": ""}, want: Yarn},
		{
			name:        "packageManager field in package.json",
			packageJSON: `{"name":"app","packageManager":"pnpm@9"}`,
			files:       map[string]string{},
			want:        PNPM,
		},
		{
			// Regression: equal scores used to be broken by random map order.
			name:        "tie between lockfiles is deterministic",
			packageJSON: "",
			files:       map[string]string{"yarn.lock": "", "package-lock.json": "{}"},
			want:        Yarn,
		},
		{name: "no signal, bun binary", packageJSON: "", files: map[string]string{"node_modules/.bin/bun": ""}, want: BUN},
		{name: "no signal, pnpm binary", packageJSON: "", files: map[string]string{"node_modules/.bin/pnpm": ""}, want: PNPM},
		{name: "no signal, yarn binary", packageJSON: "", files: map[string]string{"node_modules/.bin/yarn": ""}, want: Yarn},
		{name: "no signal at all defaults to npm", packageJSON: "", files: map[string]string{}, want: NPM},
		{
			// Regression: "bundle" contains "bun", which used to vote bun.
			name:        "bundle-analyzer without lockfile is npm",
			packageJSON: `{"name":"app","devDependencies":{"@next/bundle-analyzer":"15.0.0"},"scripts":{"x":"bunx y"}}`,
			files:       map[string]string{},
			want:        NPM,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			clearPackageManagerEnv(t)

			projectDir := t.TempDir()

			pkgJSON := testCase.packageJSON
			if pkgJSON == "" {
				pkgJSON = `{"name":"app"}`
			}

			writeMetadataTestFile(t, projectDir, "package.json", pkgJSON)

			for rel, content := range testCase.files {
				writeMetadataTestFile(t, projectDir, rel, content)
			}

			got, err := DetectPackageManager(projectDir)
			if err != nil {
				t.Fatal(err)
			}

			if got != testCase.want {
				t.Fatalf("DetectPackageManager = %q, want %q", got, testCase.want)
			}
		})
	}
}

func TestDetectPackageManagerEnvVarAloneIsNotASignal(t *testing.T) {
	clearPackageManagerEnv(t)
	t.Setenv("PNPM_HOME", "/opt/pnpm")

	projectDir := t.TempDir()
	writeMetadataTestFile(t, projectDir, "package.json", `{"name":"app"}`)

	got, err := DetectPackageManager(projectDir)
	if err != nil || got != NPM {
		t.Fatalf("got (%q, %v), want npm: PNPM_HOME describes the machine, not the project", got, err)
	}
}

func TestDetectPackageManagerEnvVarBreaksTie(t *testing.T) {
	clearPackageManagerEnv(t)
	t.Setenv("PNPM_HOME", "/opt/pnpm")

	projectDir := t.TempDir()
	writeMetadataTestFile(t, projectDir, "package.json", `{"name":"app"}`)
	writeMetadataTestFile(t, projectDir, "yarn.lock", "")
	writeMetadataTestFile(t, projectDir, "pnpm-lock.yaml", "")

	got, err := DetectPackageManager(projectDir)
	if err != nil || got != PNPM {
		t.Fatalf("got (%q, %v), want pnpm: PNPM_HOME breaks the lockfile tie", got, err)
	}
}

func TestAddPackageJSONScores(t *testing.T) {
	t.Parallel()

	scores := make(map[PackageManager]int)
	addPackageJSONScores(scores, `{"scripts":{"build":"bunx next build"},"packageManager":"yarn@4","x":"yarn",`+
		`"engines":{"pnpm":">=9"},"devDependencies":{"@next/bundle-analyzer":"15.0.0","@types/bun":"1"}}`)

	if scores[BUN] != 0 {
		t.Errorf("bun = %d, want 0: substrings and scoped names are not votes", scores[BUN])
	}

	if scores[Yarn] != pmScorePackageJSONName {
		t.Errorf("yarn = %d, want the packageManager score only", scores[Yarn])
	}

	if scores[PNPM] != pmScorePackageJSONWord {
		t.Errorf("pnpm = %d, want the engines score", scores[PNPM])
	}

	if scores[NPM] != 0 {
		t.Errorf("unexpected scores %v", scores)
	}

	bad := make(map[PackageManager]int)
	addPackageJSONScores(bad, `{"packageManager": "pnpm@9"`)

	if len(bad) != 0 {
		t.Errorf("invalid JSON scored %v, want nothing", bad)
	}
}

func TestAddEnvVarScores(t *testing.T) {
	clearPackageManagerEnv(t)
	t.Setenv("BUN_INSTALL", "/root/.bun")
	t.Setenv("YARN_VERSION", "4.0.0")

	scores := map[PackageManager]int{Yarn: pmScoreLockfile, NPM: 0, PNPM: 0, BUN: 0, Unknown: 0}
	addEnvVarScores(scores)

	if scores[BUN] != 0 || scores[Yarn] != pmScoreLockfile+pmScoreEnvVar || scores[PNPM] != 0 {
		t.Fatalf("scores = %v, want only the already-voted yarn bumped", scores)
	}
}

func TestHighestScoringPackageManager(t *testing.T) {
	t.Parallel()

	type scoreEntry struct {
		manager PackageManager
		score   int
	}

	cases := []struct {
		name      string
		entries   []scoreEntry
		want      PackageManager
		wantScore int
	}{
		{name: "empty", entries: nil, want: "", wantScore: 0},
		{name: "single", entries: []scoreEntry{{manager: BUN, score: 40}}, want: BUN, wantScore: 40},
		{
			name:    "highest wins",
			entries: []scoreEntry{{manager: NPM, score: 100}, {manager: BUN, score: 140}},
			want:    BUN, wantScore: 140,
		},
		{
			name:    "tie goes to priority",
			entries: []scoreEntry{{manager: BUN, score: 100}, {manager: NPM, score: 100}, {manager: Yarn, score: 100}},
			want:    Yarn, wantScore: 100,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			scores := make(map[PackageManager]int)
			for _, entry := range testCase.entries {
				scores[entry.manager] = entry.score
			}

			got, score := highestScoringPackageManager(scores)
			if got != testCase.want || score != testCase.wantScore {
				t.Fatalf("got (%q, %d), want (%q, %d)", got, score, testCase.want, testCase.wantScore)
			}
		})
	}
}

func TestPackageManagerString(t *testing.T) {
	t.Parallel()

	if PNPM.String() != "pnpm" || Unknown.String() != "unknown" {
		t.Fatal("String() must return the raw value")
	}
}

func TestPackageManagerIndicatorsCoverEveryManager(t *testing.T) {
	t.Parallel()

	seen := make(map[PackageManager]bool)
	for _, indicator := range packageManagerIndicators() {
		seen[indicator.manager] = true
	}

	for _, manager := range packageManagerPriority() {
		if !seen[manager] {
			t.Errorf("no indicator file for %s", manager)
		}
	}

	if packageManagerLogger() == nil {
		t.Error("packageManagerLogger returned nil")
	}
}
