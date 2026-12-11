package scaffold

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"gopkg.in/yaml.v3"

	"github.com/aynaash/nextdeploy/v2/cli/internal/cicd"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

func read(t *testing.T, path string) string {
	t.Helper()

	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}

	return string(data)
}

// testOptions returns Options with every field explicit; tests override
// what they need.
func testOptions(appName, dir string) Options {
	return Options{
		AppName:         appName,
		Platform:        "",
		DBVariant:       "",
		EnableGoSidecar: false,
		Dir:             dir,
		InfraOnly:       false,
		NextVersion:     "",
	}
}

// mustScaffold runs Scaffold and fails the test on error.
func mustScaffold(t *testing.T, opts *Options) (written, skipped []string) {
	t.Helper()

	written, skipped, err := Scaffold(opts)
	if err != nil {
		t.Fatalf("Scaffold: %v", err)
	}

	return written, skipped
}

// mustScaffoldDefaults scaffolds app "a" into dir with default options.
func mustScaffoldDefaults(t *testing.T, dir string) (written, skipped []string) {
	t.Helper()

	opts := testOptions("a", dir)

	return mustScaffold(t, &opts)
}

func exists(path string) bool {
	_, err := os.Stat(path)

	return err == nil
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()

	err := os.MkdirAll(filepath.Dir(path), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(path, []byte(content), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

func TestScaffold_WritesDeploymentInfra(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	opts := testOptions("shop", dir)
	opts.DBVariant = DBD1

	written, skipped := mustScaffold(t, &opts)

	if len(skipped) != 0 {
		t.Errorf("fresh scaffold should skip nothing, got %v", skipped)
	}

	// Deployment infra files (not app business logic).
	for _, rel := range []string{
		"nextdeploy.yml", "proxy.ts", "lib/env.ts",
		".github/workflows/nextdeploy.yml", "package.json", "README.md",
		"next.config.mjs", "tsconfig.json",
		"migrations/0001_example.sql",
	} {
		if !exists(filepath.Join(dir, rel)) {
			t.Errorf("expected infra file %s", rel)
		}
	}

	if len(written) < 8 {
		t.Errorf("expected several files written, got %d", len(written))
	}

	if !slices.IsSorted(written) {
		t.Errorf("written not sorted: %v", written)
	}

	// We must NOT ship app business logic — that's the user's job.
	for _, rel := range []string{
		"lib/auth.ts", "lib/session.ts", "lib/schema.ts", "lib/db.ts",
		"app/api/login/route.ts", "drizzle.config.ts",
	} {
		if exists(filepath.Join(dir, rel)) {
			t.Errorf("scaffold must NOT ship app logic file %s — NextDeploy is a deploy pipeline, not an app generator", rel)
		}
	}

	// App name substituted; no leftover tokens.
	if pkg := read(t, filepath.Join(dir, "package.json")); !strings.Contains(pkg, `"name": "shop"`) {
		t.Errorf("app name not substituted:\n%s", pkg)
	}

	for _, rel := range written {
		body := read(t, rel)
		for _, placeholder := range []string{appNamePlaceholder, platformNamePlaceholder, platformSlugPlaceholder} {
			if strings.Contains(body, placeholder) {
				t.Errorf("unsubstituted %s left in %s", placeholder, rel)
			}
		}
	}
}

func TestScaffold_PackageJSON_NoAppFrameworkDeps(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	mustScaffoldDefaults(t, dir)

	pkg := read(t, filepath.Join(dir, "package.json"))
	// Auth/ORM are the user's choices — don't impose them.
	for _, dep := range []string{"better-auth", "drizzle-orm", "drizzle-kit"} {
		if strings.Contains(pkg, dep) {
			t.Errorf("package.json should not impose app dependency %q", dep)
		}
	}

	for _, dep := range []string{"next", "react"} {
		if !strings.Contains(pkg, dep) {
			t.Errorf("package.json missing framework dep %q", dep)
		}
	}
}

func TestScaffold_D1Variant_ConfiguresD1(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	opts := testOptions("a", dir)
	opts.DBVariant = DBD1
	mustScaffold(t, &opts)

	yml := read(t, filepath.Join(dir, "nextdeploy.yml"))
	if !strings.Contains(yml, "d1:") || !strings.Contains(yml, "migrations_dir: migrations") {
		t.Errorf("d1 variant nextdeploy.yml wrong:\n%s", yml)
	}
}

func TestScaffold_BYOVariant_ConfiguresHyperdrive(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	opts := testOptions("a", dir)
	opts.DBVariant = DBBYO
	mustScaffold(t, &opts)

	yml := read(t, filepath.Join(dir, "nextdeploy.yml"))
	if !strings.Contains(yml, "hyperdrive:") || !strings.Contains(yml, "origin_env: DATABASE_URL") {
		t.Errorf("byo variant nextdeploy.yml wrong:\n%s", yml)
	}
}

func TestScaffold_NoneVariant_OmitsDatabase(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	opts := testOptions("marketing", dir)
	opts.DBVariant = DBNone
	mustScaffold(t, &opts)

	yml := read(t, filepath.Join(dir, "nextdeploy.yml"))
	for _, forbidden := range []string{"d1:", "hyperdrive:", "migrations_dir:"} {
		if strings.Contains(yml, forbidden) {
			t.Errorf("none variant should not include %q:\n%s", forbidden, yml)
		}
	}

	for _, want := range []string{"provider: cloudflare", `domain: ""`, "r2:", "kv:", "protection:"} {
		if !strings.Contains(yml, want) {
			t.Errorf("none variant missing %q:\n%s", want, yml)
		}
	}

	if exists(filepath.Join(dir, "migrations")) {
		t.Error("none variant should not create migrations/ directory")
	}
}

func TestScaffold_DefaultsToD1(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	mustScaffoldDefaults(t, dir)

	if yml := read(t, filepath.Join(dir, "nextdeploy.yml")); !strings.Contains(yml, "d1:") {
		t.Errorf("empty variant should default to d1:\n%s", yml)
	}
}

func TestScaffold_ConfigHasProtectionAndObservability(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	mustScaffoldDefaults(t, dir)

	yml := read(t, filepath.Join(dir, "nextdeploy.yml"))
	for _, frag := range []string{"protection:", "rate_limit:", "secrets_store:"} {
		if !strings.Contains(yml, frag) {
			t.Errorf("nextdeploy.yml missing infra block %q:\n%s", frag, yml)
		}
	}
}

func TestScaffold_NeverOverwrites(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "package.json"), `{"name":"existing"}`)

	opts := testOptions("new", dir)
	opts.DBVariant = DBD1
	written, skipped := mustScaffold(t, &opts)

	if read(t, filepath.Join(dir, "package.json")) != `{"name":"existing"}` {
		t.Error("existing package.json was overwritten")
	}

	if !containsPath(skipped, filepath.Join(dir, "package.json")) {
		t.Errorf("package.json should be reported skipped, got %v", skipped)
	}

	if containsPath(written, filepath.Join(dir, "package.json")) {
		t.Error("package.json should not be in written list")
	}
}

func TestScaffold_ExistingWorkflowIsSkipped(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	wfPath := filepath.Join(dir, filepath.FromSlash(cicd.WorkflowPath))
	writeTestFile(t, wfPath, "name: mine\n")

	written, skipped := mustScaffoldDefaults(t, dir)

	if !containsPath(skipped, wfPath) || containsPath(written, wfPath) {
		t.Fatalf("workflow should be skipped: written=%v skipped=%v", written, skipped)
	}

	if read(t, wfPath) != "name: mine\n" {
		t.Error("existing workflow was overwritten")
	}
}

func TestScaffold_AttributionInReadme(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	mustScaffoldDefaults(t, dir)

	readme := read(t, filepath.Join(dir, "README.md"))
	if !strings.Contains(readme, "aynaash") || !strings.Contains(readme, "Hersi") {
		t.Errorf("README must credit the author (aynaash/Hersi):\n%s", readme)
	}
}

func TestScaffold_Validation(t *testing.T) {
	t.Parallel()

	badVariant := testOptions("a", t.TempDir())
	badVariant.DBVariant = "mongo"

	badPlatform := testOptions("a", t.TempDir())
	badPlatform.Platform = "heroku"

	tests := []struct {
		name    string
		opts    Options
		wantErr error
		wantMsg string
	}{
		{name: "empty app name", opts: testOptions("", t.TempDir()), wantErr: errAppNameRequired, wantMsg: "app name is required"},
		{name: "empty dir", opts: testOptions("a", ""), wantErr: errTargetDirRequired, wantMsg: "target dir is required"},
		{
			name: "unknown variant", opts: badVariant, wantErr: errUnknownDBVariant,
			wantMsg: `unknown db variant "mongo" (want d1, byo, or none)`,
		},
		{
			name: "unknown platform", opts: badPlatform, wantErr: errUnknownPlatform,
			wantMsg: `unknown platform "heroku" (want cloudflare, vps, or aws)`,
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			_, _, err := Scaffold(&testCase.opts)
			if !errors.Is(err, testCase.wantErr) {
				t.Fatalf("err = %v, want %v", err, testCase.wantErr)
			}

			if err.Error() != testCase.wantMsg {
				t.Fatalf("message = %q, want %q", err.Error(), testCase.wantMsg)
			}
		})
	}
}

func TestScaffold_WriteErrorIsReturned(t *testing.T) {
	t.Parallel()

	// A regular file where lib/ must be a directory makes the write fail.
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "lib"), "not a dir")

	_, _, err := Scaffold(new(testOptions("a", dir)))
	if err == nil || !strings.Contains(err.Error(), "copy template tree") {
		t.Fatalf("err = %v, want copy template tree error", err)
	}
}

func TestTemplateFiles_AllVariants(t *testing.T) {
	t.Parallel()

	for _, variant := range []DBVariant{DBD1, DBBYO, DBNone, ""} {
		files, err := TemplateFiles(variant)
		if err != nil {
			t.Fatal(err)
		}

		if !containsPath(files, "package.json") || !containsPath(files, "nextdeploy.yml") ||
			!containsPath(files, "middleware.ts") || !containsPath(files, filepath.FromSlash(cicd.WorkflowPath)) {
			t.Errorf("variant %s missing core infra files: %v", variant, files)
		}
	}
}

func TestTemplateFiles_UnknownVariant(t *testing.T) {
	t.Parallel()

	_, err := TemplateFiles("mongo")
	if err == nil || !strings.Contains(err.Error(), "list templates in templates/db-mongo") {
		t.Fatalf("err = %v", err)
	}
}

func containsPath(ss []string, want string) bool {
	return slices.Contains(ss, want)
}

func TestScaffold_VPSPlatform(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	opts := testOptions("vps-app", dir)
	opts.Platform = PlatformVPS
	opts.EnableGoSidecar = true

	written, skipped := mustScaffold(t, &opts)

	if len(skipped) != 0 {
		t.Errorf("fresh VPS scaffold should skip nothing, got %v", skipped)
	}

	for _, rel := range []string{
		"nextdeploy.yml", "package.json", "next.config.mjs", "tsconfig.json",
		"Dockerfile", ".dockerignore", "README.md",
		"app/globals.css", "app/layout.tsx", "app/page.tsx", "app/api/health/route.ts",
	} {
		if !exists(filepath.Join(dir, rel)) {
			t.Errorf("expected VPS file %s", rel)
		}
	}

	// Should NOT include Cloudflare-specific files.
	for _, rel := range []string{"middleware.ts", "proxy.ts"} {
		if exists(filepath.Join(dir, rel)) {
			t.Errorf("VPS scaffold should not include %s", rel)
		}
	}

	// Check nextdeploy.yml content.
	yml := read(t, filepath.Join(dir, "nextdeploy.yml"))
	if !strings.Contains(yml, "target: vps") {
		t.Errorf("VPS config missing 'target: vps':\n%s", yml)
	}

	if !strings.Contains(yml, sidecarEnabledLine) {
		t.Errorf("VPS config should have sidecar enabled:\n%s", yml)
	}

	if len(written) < 6 {
		t.Errorf("expected several files written, got %d", len(written))
	}
}

func TestScaffold_VPSPlatformSidecarDisabled(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	opts := testOptions("vps-app", dir)
	opts.Platform = PlatformVPS

	mustScaffold(t, &opts)

	yml := read(t, filepath.Join(dir, "nextdeploy.yml"))
	if !strings.Contains(yml, sidecarDisabledLine) || strings.Contains(yml, sidecarEnabledLine) {
		t.Errorf("VPS config should have sidecar disabled:\n%s", yml)
	}
}

func TestDisableGoSidecar_MissingFileIsIgnored(t *testing.T) {
	t.Parallel()

	err := disableGoSidecar(filepath.Join(t.TempDir(), "nextdeploy.yml"))
	if err != nil {
		t.Fatalf("disableGoSidecar: %v", err)
	}
}

func TestScaffold_AWSPlatform(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	opts := testOptions("aws-app", dir)
	opts.Platform = PlatformAWS

	written, skipped := mustScaffold(t, &opts)

	if len(skipped) != 0 {
		t.Errorf("fresh AWS scaffold should skip nothing, got %v", skipped)
	}

	for _, rel := range []string{
		"nextdeploy.yml", "package.json", "next.config.mjs", "tsconfig.json",
		"README.md", "app/globals.css", "app/layout.tsx", "app/page.tsx",
		"app/api/health/route.ts",
	} {
		if !exists(filepath.Join(dir, rel)) {
			t.Errorf("expected AWS file %s", rel)
		}
	}

	// Check nextdeploy.yml content.
	yml := read(t, filepath.Join(dir, "nextdeploy.yml"))
	if !strings.Contains(yml, "target: serverless") || !strings.Contains(yml, "provider: aws") {
		t.Errorf("AWS config missing serverless provider aws:\n%s", yml)
	}

	if len(written) < 6 {
		t.Errorf("expected several files written, got %d", len(written))
	}
}

func TestScaffold_CloudflareInfraOnlySkipsStarterAppPages(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	opts := testOptions("existing-app", dir)
	opts.Platform = PlatformCloudflare
	opts.DBVariant = DBD1
	opts.InfraOnly = true

	written, _ := mustScaffold(t, &opts)

	for _, want := range []string{
		"nextdeploy.yml", "middleware.ts", "lib/env.ts",
		"migrations/0001_example.sql", ".github/workflows/nextdeploy.yml",
	} {
		if !exists(filepath.Join(dir, want)) {
			t.Errorf("expected infra file %s", want)
		}
	}

	for _, forbidden := range []string{
		"package.json", "tsconfig.json", "next.config.mjs", "README.md",
		"app/page.tsx", "app/layout.tsx", "app/app/page.tsx", "app/login/page.tsx",
	} {
		if exists(filepath.Join(dir, forbidden)) {
			t.Errorf("InfraOnly must not create %s", forbidden)
		}
	}

	yml := read(t, filepath.Join(dir, "nextdeploy.yml"))
	if !strings.Contains(yml, `domain: ""`) {
		t.Errorf("scaffolded Cloudflare nextdeploy.yml missing app.domain field:\n%s", yml)
	}

	if len(written) != 5 {
		t.Errorf("expected 5 infra files written, got %d: %v", len(written), written)
	}
}

func TestScaffold_CloudflareNext16UsesProxyAndSrcLayout(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	err := os.MkdirAll(filepath.Join(dir, "src", "app"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	opts := testOptions("next16-app", dir)
	opts.Platform = PlatformCloudflare
	opts.DBVariant = DBNone
	opts.InfraOnly = true
	opts.NextVersion = "^16.0.0"
	mustScaffold(t, &opts)

	body := read(t, filepath.Join(dir, "src", "proxy.ts"))
	if !strings.Contains(body, "export default function proxy(") {
		t.Errorf("expected Next 16 proxy export in src/proxy.ts:\n%s", body)
	}

	if exists(filepath.Join(dir, "middleware.ts")) {
		t.Error("Next 16 src/app project should not create root middleware.ts")
	}

	if exists(filepath.Join(dir, "proxy.ts")) {
		t.Error("src/app project should place proxy.ts inside src/, not root")
	}
}

func TestScaffold_CloudflareSkipsWhenInterceptorAlreadyExists(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	existing := filepath.Join(dir, "src", "middleware.ts")
	writeTestFile(t, existing, "export function middleware() {}")

	opts := testOptions("has-mw", dir)
	opts.Platform = PlatformCloudflare
	opts.DBVariant = DBNone
	opts.InfraOnly = true
	opts.NextVersion = "^16.0.0"

	_, skipped := mustScaffold(t, &opts)

	if !containsPath(skipped, existing) {
		t.Errorf("expected existing %s to be skipped, got %v", existing, skipped)
	}

	if exists(filepath.Join(dir, "proxy.ts")) {
		t.Error("must not create conflicting proxy.ts when src/middleware.ts already exists")
	}
}

func TestUsesProxyConvention(t *testing.T) {
	t.Parallel()

	tests := map[string]bool{
		"":          false,
		"  ":        false,
		"^15.1.0":   false,
		"14":        false,
		"^16.0.0":   true,
		">=16":      true,
		"v17.2.0":   true,
		"latest":    true,
		"LATEST":    true,
		"canary":    true,
		"canary-15": true,
		"next":      false,
	}
	for version, want := range tests {
		t.Run(version, func(t *testing.T) {
			t.Parallel()

			if got := usesProxyConvention(version); got != want {
				t.Fatalf("usesProxyConvention(%q) = %v, want %v", version, got, want)
			}
		})
	}
}

func TestLeadingMajor(t *testing.T) {
	t.Parallel()

	tests := []struct {
		version string
		want    int
		wantOK  bool
	}{
		{version: "^16.0.0", want: 16, wantOK: true},
		{version: "v9", want: 9, wantOK: true},
		{version: "~15.2.3-canary.1", want: 15, wantOK: true},
		{version: "latest", want: 0, wantOK: false},
	}
	for _, testCase := range tests {
		t.Run(testCase.version, func(t *testing.T) {
			t.Parallel()

			got, ok := leadingMajor(testCase.version)
			if got != testCase.want || ok != testCase.wantOK {
				t.Fatalf("leadingMajor(%q) = %d, %v", testCase.version, got, ok)
			}
		})
	}
}

func TestPlanTargetAndInterceptorRel(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	copier := &treeCopier{
		destDir:      dir,
		appName:      "a",
		platformName: "P",
		platformSlug: "p",
		infraOnly:    true,
		useProxy:     false,
		useSrcDir:    false,
	}

	if _, skippedPath, skip := copier.planTarget("app/page.tsx"); !skip || skippedPath != "" {
		t.Error("infra-only should silently skip app/ pages")
	}

	if _, _, skip := copier.planTarget("README.md"); !skip {
		t.Error("infra-only should skip README.md")
	}

	if target, _, skip := copier.planTarget("lib/env.ts"); skip || target != filepath.Join(dir, "lib", "env.ts") {
		t.Errorf("lib/env.ts target = %q skip=%v", target, skip)
	}

	if target, _, _ := copier.planTarget(middlewareFile); target != filepath.Join(dir, "middleware.ts") {
		t.Errorf("middleware target = %q", target)
	}

	copier.useProxy = true
	copier.useSrcDir = true

	if got := copier.interceptorRel(); got != filepath.Join("src", "proxy.ts") {
		t.Errorf("interceptorRel = %q", got)
	}

	writeTestFile(t, filepath.Join(dir, "proxy.js"), "")

	if _, skippedPath, skip := copier.planTarget(middlewareFile); !skip || skippedPath != filepath.Join(dir, "proxy.js") {
		t.Errorf("existing proxy.js should be reported: %q %v", skippedPath, skip)
	}
}

func TestRender(t *testing.T) {
	t.Parallel()

	copier := &treeCopier{
		destDir:      "",
		appName:      "shop",
		platformName: "Cloudflare Workers",
		platformSlug: "cloudflare",
		infraOnly:    false,
		useProxy:     true,
		useSrcDir:    false,
	}
	src := "// middleware.ts — Next.js middleware\n__APP_NAME__ on __PLATFORM_NAME__ (__PLATFORM_SLUG__)\n" +
		"export function middleware(req) {}\n"

	got := copier.render(src, middlewareFile)
	want := "// proxy.ts — Next.js 16+ proxy\nshop on Cloudflare Workers (cloudflare)\n" +
		"export default function proxy(req) {}\n"

	if got != want {
		t.Fatalf("render =\n%s\nwant\n%s", got, want)
	}

	if other := copier.render(src, "lib/env.ts"); strings.Contains(other, "proxy") {
		t.Fatalf("non-interceptor files must not be rewritten:\n%s", other)
	}
}

func TestHasSrcAppLayout(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		dirs []string
		want bool
	}{
		{name: "empty", dirs: nil, want: false},
		{name: "src/app", dirs: []string{"src/app"}, want: true},
		{name: "src/pages", dirs: []string{"src/pages"}, want: true},
		{name: "root app wins", dirs: []string{"app", "src/app"}, want: false},
		{name: "root pages wins", dirs: []string{"pages", "src/pages"}, want: false},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			for _, sub := range testCase.dirs {
				err := os.MkdirAll(filepath.Join(dir, filepath.FromSlash(sub)), 0o750)
				if err != nil {
					t.Fatal(err)
				}
			}

			if got := hasSrcAppLayout(dir); got != testCase.want {
				t.Fatalf("hasSrcAppLayout = %v, want %v", got, testCase.want)
			}
		})
	}
}

func TestWriteProjectFile_ParentIsFile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "blocker"), "x")

	err := writeProjectFile(filepath.Join(dir, "blocker", "child.txt"), []byte("y"))
	if err == nil || !strings.Contains(err.Error(), "create dir for") {
		t.Fatalf("err = %v", err)
	}
}

func TestFreshScaffoldFollowsTemplateNextVersion(t *testing.T) {
	t.Parallel()

	version := templateNextVersion()
	if !usesProxyConvention(version) {
		t.Fatalf("base template pins next %q; new projects should start on Next.js 16+", version)
	}

	dir := t.TempDir()
	opts := Options{
		AppName:         "shop",
		Platform:        PlatformCloudflare,
		DBVariant:       DBNone,
		EnableGoSidecar: false,
		Dir:             dir,
		InfraOnly:       false,
		NextVersion:     "",
	}
	mustScaffold(t, &opts)

	body := read(t, filepath.Join(dir, "proxy.ts"))
	if !strings.Contains(body, "export default function proxy(") {
		t.Errorf("fresh scaffold should write a Next 16 proxy.ts:\n%s", body)
	}

	if exists(filepath.Join(dir, "middleware.ts")) {
		t.Error("fresh scaffold should not also write middleware.ts")
	}
}

func TestTargetNextVersion(t *testing.T) {
	t.Parallel()

	opts := func(nextVersion string, infraOnly bool) *Options {
		return &Options{
			AppName:         "shop",
			Platform:        PlatformCloudflare,
			DBVariant:       DBNone,
			EnableGoSidecar: false,
			Dir:             ".",
			InfraOnly:       infraOnly,
			NextVersion:     nextVersion,
		}
	}

	if got := targetNextVersion(opts("15.1.0", true)); got != "15.1.0" {
		t.Errorf("detected version must win, got %q", got)
	}

	if got := targetNextVersion(opts("", true)); got != "" {
		t.Errorf("an existing app of unknown version must stay unknown, got %q", got)
	}

	if got := targetNextVersion(opts("", false)); got != templateNextVersion() {
		t.Errorf("a new project must follow the template, got %q", got)
	}
}

func TestNextRangeIn(t *testing.T) {
	t.Parallel()

	fsys := fstest.MapFS{
		"ok/package.json":     {Data: []byte(`{"dependencies":{"next":"^16.5.1"}}`)},
		"bad/package.json":    {Data: []byte(`{not json`)},
		"nonext/package.json": {Data: []byte(`{"dependencies":{"react":"^19"}}`)},
	}

	tests := map[string]string{
		"ok/package.json":      "^16.5.1",
		"bad/package.json":     "",
		"nonext/package.json":  "",
		"missing/package.json": "",
	}
	for path, want := range tests {
		if got := nextRangeIn(fsys, path); got != want {
			t.Errorf("nextRangeIn(%s) = %q, want %q", path, got, want)
		}
	}
}

// TestScaffold_CloudflareUsesLatestCompatDate: a freshly scaffolded app must
// not be told its compatibility_date is OUTDATED on its first deploy.
func TestScaffold_CloudflareUsesLatestCompatDate(t *testing.T) {
	t.Parallel()

	for _, variant := range []DBVariant{DBD1, DBBYO, DBNone} {
		t.Run(string(variant), func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			opts := testOptions("a", dir)
			opts.DBVariant = variant
			mustScaffold(t, &opts)

			var parsed config.NextDeployConfig

			err := yaml.Unmarshal([]byte(read(t, filepath.Join(dir, "nextdeploy.yml"))), &parsed)
			if err != nil || parsed.Serverless == nil || parsed.Serverless.Cloudflare == nil {
				t.Fatalf("parse nextdeploy.yml: %v", err)
			}

			cloudflare := parsed.Serverless.Cloudflare

			date := cloudflare.CompatibilityDate
			if date != config.LatestCFCompatDate || config.CFCompatDateAdvice(date) != "" {
				t.Errorf("compatibility_date = %q, want %q", date, config.LatestCFCompatDate)
			}

			if len(cloudflare.CompatibilityFlags) != 0 {
				t.Errorf("compatibility_flags = %q, want none (Node.js compat is the default from %s)",
					cloudflare.CompatibilityFlags, config.CFNodeCompatDefaultDate)
			}
		})
	}
}
