package nextcore

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// recordingBuildFlagLogger captures every formatted message so tests can
// assert on exactly what MaybeInjectWebpackFlag logged.
type recordingBuildFlagLogger struct {
	infos []string
	warns []string
}

func newRecordingBuildFlagLogger() *recordingBuildFlagLogger {
	return &recordingBuildFlagLogger{infos: nil, warns: nil}
}

func (l *recordingBuildFlagLogger) Info(pattern string, args ...any) {
	l.infos = append(l.infos, fmt.Sprintf(pattern, args...))
}

func (l *recordingBuildFlagLogger) Warn(pattern string, args ...any) {
	l.warns = append(l.warns, fmt.Sprintf(pattern, args...))
}

// buildFlagsTestConfig returns a NextConfig with only the builder keys set.
func buildFlagsTestConfig(webpack, turbopack any) *NextConfig {
	var cfg NextConfig

	cfg.Webpack = webpack
	cfg.Turbopack = turbopack

	return &cfg
}

func TestMajorVersion(t *testing.T) {
	t.Parallel()

	cases := map[string]int{
		"16.1.6":   16,
		"^16.0.0":  16,
		"~15.2":    15,
		">=14":     14,
		"v13.4.1":  13,
		"  12.0  ": 12,
		"":         0,
		"^":        0,
		"latest":   0,
		"canary.1": 0,
	}
	for input, want := range cases {
		t.Run(input, func(t *testing.T) {
			t.Parallel()

			if got := MajorVersion(input); got != want {
				t.Errorf("MajorVersion(%q) = %d, want %d", input, got, want)
			}
		})
	}
}

func TestNeedsWebpackFlag(t *testing.T) {
	t.Parallel()

	webpackOnly := buildFlagsTestConfig("fn", nil)
	both := buildFlagsTestConfig("fn", map[string]any{})

	tests := []struct {
		name    string
		cfg     *NextConfig
		version string
		want    bool
	}{
		{name: "nil config", cfg: nil, version: "16.0.0", want: false},
		{name: "no webpack key", cfg: buildFlagsTestConfig(nil, nil), version: "16.0.0", want: false},
		{name: "turbopack key present", cfg: both, version: "16.0.0", want: false},
		{name: "next 15", cfg: webpackOnly, version: "15.3.0", want: false},
		{name: "next 16", cfg: webpackOnly, version: "^16.1.0", want: true},
		{name: "unparsable version", cfg: webpackOnly, version: "latest", want: false},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			if got := needsWebpackFlag(testCase.cfg, testCase.version); got != testCase.want {
				t.Errorf("needsWebpackFlag = %v, want %v", got, testCase.want)
			}
		})
	}
}

func TestScriptEndsWithNextBuild(t *testing.T) {
	t.Parallel()

	tests := map[string]bool{
		"next build":                       true,
		"next build --profile":             true,
		"next-build":                       true,
		"npx next build":                   true,
		"npx --no-install next build":      true,
		"bunx next build":                  true,
		"yarn next build":                  true,
		"pnpm exec next build":             true,
		"prisma generate && next build":    true,
		"lint || true; next build":         true,
		"next build && node postbuild.js":  false,
		"next build | tee build.log":       true,
		"":                                 false,
		"   ":                              false,
		"vite build":                       false,
		"echo hi;":                         false,
		"next lint && next build --debug ": true,
	}
	for script, want := range tests {
		t.Run(script, func(t *testing.T) {
			t.Parallel()

			if got := scriptEndsWithNextBuild(script); got != want {
				t.Errorf("scriptEndsWithNextBuild(%q) = %v, want %v", script, got, want)
			}
		})
	}
}

func TestLastCommandInScript(t *testing.T) {
	t.Parallel()

	tests := map[string]string{
		"next build":                 "next build",
		"a && b":                     " b",
		"a || b":                     " b",
		"a; b":                       " b",
		"a && b || c; d":             " d",
		"a; b && c":                  " c",
		"a | b":                      "a | b",
		"trailing &&":                "",
		"x ;y&&z||w":                 "w",
		"no separators at all here ": "no separators at all here ",
	}
	for script, want := range tests {
		t.Run(script, func(t *testing.T) {
			t.Parallel()

			if got := lastCommandInScript(script); got != want {
				t.Errorf("lastCommandInScript(%q) = %q, want %q", script, got, want)
			}
		})
	}
}

func TestScriptAlreadyPicksBuilder(t *testing.T) {
	t.Parallel()

	tests := map[string]bool{
		"next build --webpack":   true,
		"next build --turbopack": true,
		"next build":             false,
	}
	for script, want := range tests {
		t.Run(script, func(t *testing.T) {
			t.Parallel()

			if got := scriptAlreadyPicksBuilder(script); got != want {
				t.Errorf("scriptAlreadyPicksBuilder(%q) = %v, want %v", script, got, want)
			}
		})
	}
}

func writeBuildFlagsPackageJSON(t *testing.T, dir, body string) {
	t.Helper()

	err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(body), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

func TestReadBuildScriptBody(t *testing.T) {
	t.Parallel()

	t.Run("missing package.json", func(t *testing.T) {
		t.Parallel()

		if got := readBuildScriptBody(t.TempDir()); got != "" {
			t.Errorf("got %q, want empty", got)
		}
	})

	t.Run("invalid json", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		writeBuildFlagsPackageJSON(t, dir, "{not json")

		if got := readBuildScriptBody(dir); got != "" {
			t.Errorf("got %q, want empty", got)
		}
	})

	t.Run("build script present", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		writeBuildFlagsPackageJSON(t, dir, `{"scripts":{"build":"next build"}}`)

		if got := readBuildScriptBody(dir); got != "next build" {
			t.Errorf("got %q, want %q", got, "next build")
		}
	})
}

// The three messages below are the literal strings the code used before
// they were split across lines. The test pins them byte-for-byte.
const (
	wantUnreadableScriptWarning = "Detected Next >=16 with webpack config but no turbopack key, and could not read scripts.build from package.json — leaving build command unchanged. Add `turbopack: {}` to next.config or run `next build --webpack` manually."
	wantExoticScriptWarningFmt  = "Detected Next >=16 with webpack config but no turbopack key. Your `build` script doesn't end with a plain `next build` invocation (got: %q), so NextDeploy cannot safely inject --webpack. The build will likely fail under Turbopack — either add `turbopack: {}` to next.config or pin `--webpack` in your build script."
	wantInjectedInfo            = "Next >=16 detected with webpack config but no turbopack key — appending `-- --webpack` to build command so Turbopack is bypassed."
)

func TestWebpackFlagMessagesAreUnchanged(t *testing.T) {
	t.Parallel()

	if webpackFlagUnreadableScriptWarning != wantUnreadableScriptWarning {
		t.Errorf("unreadable-script warning changed:\n got %q\nwant %q",
			webpackFlagUnreadableScriptWarning, wantUnreadableScriptWarning)
	}

	if webpackFlagExoticScriptWarning != wantExoticScriptWarningFmt {
		t.Errorf("exotic-script warning changed:\n got %q\nwant %q",
			webpackFlagExoticScriptWarning, wantExoticScriptWarningFmt)
	}

	if webpackFlagInjectedInfo != wantInjectedInfo {
		t.Errorf("injected info changed:\n got %q\nwant %q", webpackFlagInjectedInfo, wantInjectedInfo)
	}
}

func TestMaybeInjectWebpackFlag(t *testing.T) {
	t.Parallel()

	webpackOnly := buildFlagsTestConfig("fn", nil)

	tests := []struct {
		name        string
		packageJSON string // Empty means no package.json on disk.
		cfg         *NextConfig
		version     string
		want        string
		wantInfos   []string
		wantWarns   []string
	}{
		{
			name:        "not needed leaves command alone",
			packageJSON: "",
			cfg:         buildFlagsTestConfig(nil, nil),
			version:     "16.0.0",
			want:        "npm run build",
			wantInfos:   nil,
			wantWarns:   nil,
		},
		{
			name:        "unreadable script warns",
			packageJSON: "",
			cfg:         webpackOnly,
			version:     "16.0.0",
			want:        "npm run build",
			wantInfos:   nil,
			wantWarns:   []string{wantUnreadableScriptWarning},
		},
		{
			name:        "script already pins builder",
			packageJSON: `{"scripts":{"build":"next build --turbopack"}}`,
			cfg:         webpackOnly,
			version:     "16.0.0",
			want:        "npm run build",
			wantInfos:   nil,
			wantWarns:   nil,
		},
		{
			name:        "exotic script warns",
			packageJSON: `{"scripts":{"build":"next build && node post.js"}}`,
			cfg:         webpackOnly,
			version:     "16.0.0",
			want:        "npm run build",
			wantInfos:   nil,
			wantWarns:   []string{fmt.Sprintf(wantExoticScriptWarningFmt, "next build && node post.js")},
		},
		{
			name:        "plain next build gets flag",
			packageJSON: `{"scripts":{"build":"next build"}}`,
			cfg:         webpackOnly,
			version:     "16.0.0",
			want:        "npm run build -- --webpack",
			wantInfos:   []string{wantInjectedInfo},
			wantWarns:   nil,
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			if testCase.packageJSON != "" {
				writeBuildFlagsPackageJSON(t, dir, testCase.packageJSON)
			}

			logger := newRecordingBuildFlagLogger()

			got := MaybeInjectWebpackFlag("npm run build", dir, testCase.cfg, testCase.version, logger)
			if got != testCase.want {
				t.Errorf("command = %q, want %q", got, testCase.want)
			}

			assertBuildFlagMessages(t, "info", logger.infos, testCase.wantInfos)
			assertBuildFlagMessages(t, "warn", logger.warns, testCase.wantWarns)

			// A nil logger must never panic and must return the same command.
			again := MaybeInjectWebpackFlag("npm run build", dir, testCase.cfg, testCase.version, nil)
			if again != testCase.want {
				t.Errorf("nil logger: command = %q, want %q", again, testCase.want)
			}
		})
	}
}

func assertBuildFlagMessages(t *testing.T, kind string, got, want []string) {
	t.Helper()

	if len(got) != len(want) {
		t.Fatalf("%s messages = %q, want %q", kind, got, want)
	}

	for i := range got {
		if got[i] != want[i] {
			t.Errorf("%s[%d] = %q, want %q", kind, i, got[i], want[i])
		}
	}
}
