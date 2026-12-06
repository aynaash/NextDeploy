package infrasniff

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

func write(t *testing.T, dir, rel, content string) {
	t.Helper()

	path := filepath.Join(dir, rel)

	err := os.MkdirAll(filepath.Dir(path), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(path, []byte(content), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

func hasResource(r *Result, want Resource) bool {
	return slices.Contains(r.Resources(), want)
}

func reasonFor(r *Result, res Resource) []string {
	var out []string

	for _, s := range r.Signals {
		if s.Resource == res {
			out = append(out, s.Reason)
		}
	}

	return out
}

func TestSniff_D1FromImportAndDep(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "package.json", `{"dependencies":{"drizzle-orm":"^0.30.0","@libsql/client":"^0.6.0"}}`)
	write(t, dir, "src/db.ts", `import { drizzle } from "drizzle-orm/d1";
export function db(env: { DB: D1Database }) { return drizzle(env.DB); }`)

	res, err := Sniff(dir)
	if err != nil {
		t.Fatal(err)
	}

	if !hasResource(res, ResD1) {
		t.Fatalf("expected D1 detected, signals=%v", res.Signals)
	}
	// Both the dep and the source type should contribute reasons.
	reasons := reasonFor(res, ResD1)
	if len(reasons) < 2 {
		t.Errorf("expected multiple D1 reasons, got %v", reasons)
	}
}

func TestSniff_HyperdriveFromPostgres(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "package.json", `{"dependencies":{"postgres":"^3.4.0"}}`)
	write(t, dir, "lib/db.ts", `const url = process.env.DATABASE_URL!; // postgres://user:pw@host/db`)

	res, err := Sniff(dir)
	if err != nil {
		t.Fatal(err)
	}

	if !hasResource(res, ResHyperdrive) {
		t.Errorf("expected Hyperdrive, signals=%v", res.Signals)
	}

	if !contains(res.Secrets, "DATABASE_URL") {
		t.Errorf("expected DATABASE_URL secret, got %v", res.Secrets)
	}
}

func TestSniff_AIFromModelIDAndBinding(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "app/api/chat/route.ts", `export async function POST(req, { env }) {
  return env.AI.run("@cf/meta/llama-3-8b-instruct", { prompt: "hi" });
}`)

	res, err := Sniff(dir)
	if err != nil {
		t.Fatal(err)
	}

	if !hasResource(res, ResAI) {
		t.Errorf("expected AI, signals=%v", res.Signals)
	}
}

func TestSniff_R2KVVectorizeQueueTypes(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "worker-env.d.ts", `interface Env {
  ASSETS: R2Bucket;
  CACHE: KVNamespace;
  MEM: VectorizeIndex;
  JOBS: Queue<string>;
}`)

	res, err := Sniff(dir)
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []Resource{ResR2, ResKV, ResVectorize, ResQueue} {
		if !hasResource(res, want) {
			t.Errorf("expected %s detected, signals=%v", want, res.Signals)
		}
	}
}

func TestSniff_AuthDetection(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "package.json", `{"dependencies":{"better-auth":"^1.0.0"}}`)

	res, err := Sniff(dir)
	if err != nil {
		t.Fatal(err)
	}

	if !res.Auth {
		t.Error("expected Auth=true for better-auth dependency")
	}

	if !contains(res.Secrets, "AUTH_SECRET") {
		t.Errorf("expected AUTH_SECRET suggested, got %v", res.Secrets)
	}
}

func TestSniff_SecretsExcludePublicAndBindings(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "app/page.tsx", `const a = process.env.STRIPE_SECRET_KEY;
const b = process.env.NEXT_PUBLIC_URL;     // public, not a secret
const c = env.DB;                          // binding, not a secret
const d = process.env.RESEND_API_KEY;`)

	res, err := Sniff(dir)
	if err != nil {
		t.Fatal(err)
	}

	if !contains(res.Secrets, "STRIPE_SECRET_KEY") || !contains(res.Secrets, "RESEND_API_KEY") {
		t.Errorf("missing expected secrets: %v", res.Secrets)
	}

	if contains(res.Secrets, "NEXT_PUBLIC_URL") {
		t.Error("NEXT_PUBLIC_ vars must not be treated as secrets")
	}

	if contains(res.Secrets, "DB") {
		t.Error("binding names must not be treated as secrets")
	}
}

func TestSniff_ExcludesPackageManagerAndRuntimeEnvVars(t *testing.T) {
	dir := t.TempDir()
	// App code references a real secret plus runtime/PM plumbing.
	write(t, dir, "app/page.tsx", `const a = process.env.STRIPE_SECRET_KEY;
const b = process.env.NODE_ENV;
const c = process.env.NODE_OPTIONS;
const d = process.env.NEXT_RUNTIME;
const e = process.env.PNP_DEBUG_LEVEL;
const f = process.env.YARN_ZIP_DATA_EPILOGUE;
const g = process.env.WATCH_REPORT_DEPENDENCIES;`)
	// Yarn PnP runtime files (should be skipped wholesale).
	write(t, dir, ".pnp.cjs", `process.env.PNP_ALWAYS_WARN_ON_FALLBACK; process.env.SNUCK_VIA_PNP;`)
	write(t, dir, ".yarn/releases/yarn.cjs", `process.env.SNUCK_VIA_YARN_DIR;`)

	res, err := Sniff(dir)
	if err != nil {
		t.Fatal(err)
	}

	if !contains(res.Secrets, "STRIPE_SECRET_KEY") {
		t.Errorf("real secret dropped: %v", res.Secrets)
	}

	for _, noise := range []string{
		"NODE_ENV", "NODE_OPTIONS", "NEXT_RUNTIME", "PNP_DEBUG_LEVEL",
		"YARN_ZIP_DATA_EPILOGUE", "WATCH_REPORT_DEPENDENCIES",
		"PNP_ALWAYS_WARN_ON_FALLBACK", "SNUCK_VIA_PNP", "SNUCK_VIA_YARN_DIR",
	} {
		if contains(res.Secrets, noise) {
			t.Errorf("%s must not be treated as an app secret: %v", noise, res.Secrets)
		}
	}
}

func TestIsInfraEnvVar(t *testing.T) {
	infra := []string{"PNP_DEBUG_LEVEL", "YARN_IS_TEST_ENV", "NPM_CONFIG_X", "NODE_ENV", "NODE_OPTIONS", "NEXT_RUNTIME", "WATCH_REPORT_DEPENDENCIES"}
	for _, n := range infra {
		if !isInfraEnvVar(n) {
			t.Errorf("isInfraEnvVar(%q) = false, want true", n)
		}
	}

	appSecrets := []string{"STRIPE_SECRET_KEY", "DATABASE_URL", "AUTH_SECRET", "NEXTAUTH_URL", "RESEND_API_KEY"}
	for _, n := range appSecrets {
		if isInfraEnvVar(n) {
			t.Errorf("isInfraEnvVar(%q) = true, want false", n)
		}
	}
}

func TestSniff_SkipsNodeModulesAndBuildDirs(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "node_modules/pkg/index.js", `const x = R2Bucket; process.env.LEAKED_SECRET;`)
	write(t, dir, ".next/server/app.js", `D1Database; process.env.ALSO_LEAKED;`)
	write(t, dir, "app/page.tsx", `export default function P(){return null}`)

	res, err := Sniff(dir)
	if err != nil {
		t.Fatal(err)
	}

	if hasResource(res, ResR2) || hasResource(res, ResD1) {
		t.Errorf("must not scan node_modules/.next, signals=%v", res.Signals)
	}

	if contains(res.Secrets, "LEAKED_SECRET") || contains(res.Secrets, "ALSO_LEAKED") {
		t.Errorf("must not collect secrets from skipped dirs: %v", res.Secrets)
	}
}

func TestSniff_EmptyProjectNoSignals(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "app/page.tsx", `export default function Home(){ return <div/> }`)

	res, err := Sniff(dir)
	if err != nil {
		t.Fatal(err)
	}

	if len(res.Resources()) != 0 {
		t.Errorf("expected no resources, got %v", res.Resources())
	}

	if res.FilesParsed != 1 {
		t.Errorf("expected 1 file parsed, got %d", res.FilesParsed)
	}
}

func TestSniff_MissingDirIsNotFatal(t *testing.T) {
	res, err := Sniff(filepath.Join(t.TempDir(), "nope"))
	if err != nil {
		t.Fatalf("missing dir should not error: %v", err)
	}

	if len(res.Resources()) != 0 {
		t.Errorf("expected empty result, got %v", res.Resources())
	}
}

func TestSniff_WranglerParseErrorAndVarsExcluded(t *testing.T) {
	// Malformed wrangler.jsonc surfaces as a warning instead of being silently dropped.
	badDir := t.TempDir()
	write(t, badDir, "wrangler.jsonc", `{ "name": broken`)

	resBad, err := Sniff(badDir)
	if err != nil {
		t.Fatal(err)
	}

	if len(resBad.Warnings) == 0 || !strings.Contains(resBad.Summary(), "Warning:") {
		t.Errorf("expected wrangler parse warning, warnings=%v summary=%q", resBad.Warnings, resBad.Summary())
	}

	// Plain-text wrangler vars must not be suggested as secrets.
	varsDir := t.TempDir()
	write(t, varsDir, "wrangler.jsonc", `{ "vars": { "PUBLIC_STAGE": "prod" } }`)
	write(t, varsDir, "app/page.tsx", `const a = env.PUBLIC_STAGE; const b = process.env.REAL_SECRET;`)

	resVars, err := Sniff(varsDir)
	if err != nil {
		t.Fatal(err)
	}

	if contains(resVars.Secrets, "PUBLIC_STAGE") {
		t.Errorf("wrangler plain-text var should not be listed as secret: %v", resVars.Secrets)
	}

	if !contains(resVars.Secrets, "REAL_SECRET") {
		t.Errorf("expected REAL_SECRET in secrets: %v", resVars.Secrets)
	}
}

func contains(ss []string, want string) bool {
	return slices.Contains(ss, want)
}

// TestSniff_ProjectDirNamedLikeSkippedDir is the regression test for a project
// directory whose own name is in the skip list (e.g. an app checked out at
// ~/code/build). The old filepath.WalkDir-based scan matched the root's base
// name against the skip list and returned no signals at all.
func TestSniff_ProjectDirNamedLikeSkippedDir(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"build", "out", "dist"} {
		dir := filepath.Join(t.TempDir(), name)
		write(t, dir, "app/db.ts", `const db: D1Database = env.DB; process.env.MY_SECRET;`)

		res := mustSniff(t, dir)
		if !hasResource(res, ResD1) || !contains(res.Secrets, "MY_SECRET") || res.FilesParsed != 1 {
			t.Errorf("%s: project root must be scanned, got signals=%v secrets=%v files=%d",
				name, res.Signals, res.Secrets, res.FilesParsed)
		}
	}
}

func TestSniff_DependencySignalsAndAuthLibraries(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	write(t, dir, "package.json", `{
  "dependencies": {"pg": "1", "openai": "1", "@clerk/nextjs": "1"},
  "devDependencies": {"@vectorize/client": "1", "mysql2": "1"}
}`)

	res := mustSniff(t, dir)
	for _, want := range []Resource{ResHyperdrive, ResAI, ResVectorize} {
		if !hasResource(res, want) {
			t.Errorf("expected %s from dependencies, signals=%v", want, res.Signals)
		}
	}

	if !res.Auth || !contains(res.Secrets, "AUTH_SECRET") {
		t.Errorf("devDependency/dependency auth library not detected: auth=%v secrets=%v", res.Auth, res.Secrets)
	}

	if reasons := reasonFor(res, ResHyperdrive); !slices.Equal(reasons, []string{`dep "pg"`, `dep "mysql2"`}) {
		t.Errorf("dependency reasons out of order: %v", reasons)
	}
}

func TestPredicates(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		check func(string) bool
		yes   []string
		no    []string
	}{
		{"isBindingName", isBindingName, []string{"DB", "RATE_LIMIT", "HYPERDRIVE"}, []string{"DATABASE_URL", "db", ""}},
		{"isSourceExt", isSourceExt, []string{".ts", ".tsx", ".mjs", ".cjs"}, []string{".go", ".TS", ".json", ""}},
		{"isSkippedDir", isSkippedDir, []string{"node_modules", ".next", ".yarn", "build"}, []string{"app", "src", "."}},
		{"isInfraEnvVar", isInfraEnvVar, []string{"CI", "HOME", "BERRY_X"}, []string{"API_KEY"}},
		{"hasInfraEnvPrefix", hasInfraEnvPrefix, []string{"NPM_TOKEN", "WATCH_X"}, []string{"NODE_ENV", "MY_NPM_X"}},
		{"isScannedFile", isScannedFile, []string{"app/page.tsx", "lib/x.CJS"}, []string{".pnp.cjs", "dir/.pnp.loader.mjs", "a.go"}},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			for _, in := range testCase.yes {
				if !testCase.check(in) {
					t.Errorf("%s(%q) = false, want true", testCase.name, in)
				}
			}

			for _, in := range testCase.no {
				if testCase.check(in) {
					t.Errorf("%s(%q) = true, want false", testCase.name, in)
				}
			}
		})
	}
}

func TestSignalTables(t *testing.T) {
	t.Parallel()

	for _, sig := range newSourceSignals() {
		if sig.re == nil || sig.resource == "" || sig.reason == "" {
			t.Errorf("incomplete source signal %+v", sig)
		}
	}

	for _, sig := range depSignals() {
		if sig.dep == "" || sig.resource == "" {
			t.Errorf("incomplete dep signal %+v", sig)
		}
	}

	if !slices.Contains(authDeps(), "better-auth") {
		t.Errorf("authDeps missing better-auth: %v", authDeps())
	}
}

func TestEnvRef(t *testing.T) {
	t.Parallel()

	src := "process.env.API_KEY env.DB process.env.X env.lower process.env.AB"

	matches := envRef.FindAllStringSubmatch(src, -1)

	got := make([]string, 0, len(matches))
	for _, match := range matches {
		got = append(got, match[1])
	}

	if want := []string{"API_KEY", "DB", "AB"}; !slices.Equal(got, want) {
		t.Errorf("envRef matches = %v, want %v", got, want)
	}
}

func TestSniffer_AddSignalDedups(t *testing.T) {
	t.Parallel()

	snf := newSniffer()
	snf.addSignal(ResD1, "a")
	snf.addSignal(ResD1, "a")
	snf.addSignal(ResD1, "b")
	snf.addSignal(ResKV, "a")

	want := []Signal{{ResD1, "a"}, {ResD1, "b"}, {ResKV, "a"}}
	if !slices.Equal(snf.res.Signals, want) {
		t.Errorf("signals = %v, want %v", snf.res.Signals, want)
	}
}

func TestSniffer_AddWranglerSignalsOrder(t *testing.T) {
	t.Parallel()

	cfg := newWrangler(func(target *WranglerConfig) {
		target.D1 = []WranglerBinding{binding("DB", "", "", "")}
		target.KV = []WranglerBinding{binding("K", "", "", "")}
		target.R2 = []WranglerBinding{binding("R", "", "", "")}
		target.Hyperdrive = []WranglerBinding{binding("H", "", "", "")}
		target.Vectorize = []WranglerBinding{binding("V", "", "", "")}
		target.Queues = []WranglerBinding{binding("Q", "", "", "")}
		target.QueueConsumers = []WranglerQueueConsumer{consumer("jobs", 0, 0, 0, "")}
		target.DurableObjects = []WranglerDOBinding{{Name: "DO", ClassName: "C", Script: ""}}
		target.AI = "AI"
	})

	snf := newSniffer()
	snf.addWranglerSignals(cfg)

	want := []Signal{
		{ResD1, "wrangler d1_databases[DB]"},
		{ResKV, "wrangler kv_namespaces[K]"},
		{ResR2, "wrangler r2_buckets[R]"},
		{ResHyperdrive, "wrangler hyperdrive[H]"},
		{ResVectorize, "wrangler vectorize[V]"},
		{ResQueue, "wrangler queues[Q]"},
		{ResQueue, "wrangler queues.consumers[jobs]"},
		{ResDO, "wrangler durable_objects[DO]"},
		{ResAI, "wrangler ai[AI]"},
	}
	if !slices.Equal(snf.res.Signals, want) {
		t.Errorf("signals =\n%v\nwant\n%v", snf.res.Signals, want)
	}

	empty := newSniffer()
	empty.addWranglerSignals(newWrangler(nil))

	if len(empty.res.Signals) != 0 {
		t.Errorf("empty config must add no signals, got %v", empty.res.Signals)
	}
}

func TestSniffer_ScanWrangler(t *testing.T) {
	t.Parallel()

	none := newSniffer()
	none.scanWrangler(t.TempDir())

	if none.res.Wrangler != nil || len(none.res.Warnings) != 0 {
		t.Errorf("absent config must leave the result untouched: %+v", none.res)
	}

	badDir := t.TempDir()
	write(t, badDir, "wrangler.json", "{")

	bad := newSniffer()
	bad.scanWrangler(badDir)

	if len(bad.res.Warnings) != 1 || !strings.HasPrefix(bad.res.Warnings[0], "failed to parse wrangler config: ") {
		t.Errorf("malformed config must become one warning, got %v", bad.res.Warnings)
	}

	goodDir := t.TempDir()
	write(t, goodDir, "wrangler.json", `{"vars": {"STAGE": "prod"}}`)

	good := newSniffer()
	good.scanWrangler(goodDir)

	if good.res.Wrangler == nil || !good.wranglerVars["STAGE"] {
		t.Errorf("wrangler vars not recorded: %+v", good.wranglerVars)
	}
}

func TestSniffer_IsSecretName(t *testing.T) {
	t.Parallel()

	snf := newSniffer()
	snf.wranglerVars["STAGE"] = true

	for name, want := range map[string]bool{
		"API_KEY":         true,
		"NEXT_PUBLIC_URL": false,
		"DB":              false,
		"NODE_ENV":        false,
		"STAGE":           false,
	} {
		if got := snf.isSecretName(name); got != want {
			t.Errorf("isSecretName(%q) = %v, want %v", name, got, want)
		}
	}
}

// failingFS serves files from a MapFS but fails to open the named path. It
// implements only Open (not ReadFile/Stat/ReadDir), so every fs helper goes
// through the failure check.
type failingFS struct {
	files  fstest.MapFS
	broken string
}

var errBrokenFile = errors.New("broken file")

func (f failingFS) Open(name string) (fs.File, error) {
	if name == f.broken {
		return nil, errBrokenFile
	}

	file, err := f.files.Open(name)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", name, err)
	}

	return file, nil
}

func TestSniffer_ScanSources(t *testing.T) {
	t.Parallel()

	fsys := failingFS{
		files: fstest.MapFS{
			"app/page.tsx":             {Data: []byte("const b: R2Bucket = env.ASSETS; process.env.STRIPE_KEY")},
			"app/broken.ts":            {Data: []byte("process.env.NEVER_READ")},
			"node_modules/x/index.js":  {Data: []byte("D1Database")},
			"nested/build/out.js":      {Data: []byte("KVNamespace")},
			".pnp.cjs":                 {Data: []byte("process.env.PNP_X")},
			"README.md":                {Data: []byte("D1Database")},
			"src/lib/queue.mts":        {Data: []byte("Queue<x>")},
			"src/lib/worker.mjs":       {Data: []byte("@cf/meta/llama/")},
			"src/lib/legacy.CJS":       {Data: []byte("process.env.LEGACY_TOKEN")},
			"src/types/env.d.ts":       {Data: []byte("VectorizeIndex")},
			"src/components/Button.js": {Data: []byte("export {}")},
		},
		broken: "app/broken.ts",
	}

	snf := newSniffer()

	err := snf.scanSources(fsys)
	if err != nil {
		t.Fatal(err)
	}

	got := snf.res.Resources()
	if want := []Resource{ResAI, ResR2, ResVectorize}; !slices.Equal(got, want) {
		t.Errorf("resources = %v, want %v", got, want)
	}

	if secrets := sortedKeys(snf.secretSet); !slices.Equal(secrets, []string{"LEGACY_TOKEN", "STRIPE_KEY"}) {
		t.Errorf("secrets = %v", secrets)
	}

	if snf.res.FilesParsed != 5 {
		t.Errorf("FilesParsed = %d, want 5", snf.res.FilesParsed)
	}
}

func TestSniffer_ScanSourcesUnreadableRoot(t *testing.T) {
	t.Parallel()

	snf := newSniffer()

	err := snf.scanSources(failingFS{files: fstest.MapFS{"a.ts": {Data: []byte("D1Database")}}, broken: "."})
	if err != nil {
		t.Fatalf("an unreadable root must be skipped, got %v", err)
	}

	if snf.res.FilesParsed != 0 {
		t.Errorf("FilesParsed = %d, want 0", snf.res.FilesParsed)
	}
}

func TestReadSource(t *testing.T) {
	t.Parallel()

	fsys := failingFS{files: fstest.MapFS{"a.ts": {Data: []byte("x")}}, broken: "b.ts"}

	if src, ok := readSource(fsys, "a.ts"); !ok || src != "x" {
		t.Errorf("readSource(a.ts) = %q, %v", src, ok)
	}

	if _, ok := readSource(fsys, "b.ts"); ok {
		t.Error("unreadable file must report false")
	}
}

func TestFindMigrationsDir(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		files []string
		want  string
	}{
		{"none", nil, ""},
		{"drizzle", []string{"drizzle/0001.sql"}, "drizzle"},
		{"migrations preferred", []string{"drizzle/0001.sql", "migrations/0001.sql"}, "migrations"},
		{"file is not a dir", []string{"migrations"}, ""},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			for _, rel := range testCase.files {
				write(t, dir, rel, "x")
			}

			if got := findMigrationsDir(dir); got != testCase.want {
				t.Errorf("findMigrationsDir = %q, want %q", got, testCase.want)
			}
		})
	}
}

func TestReadDeps(t *testing.T) {
	t.Parallel()

	_, err := readDeps(t.TempDir())
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing package.json: err = %v, want fs.ErrNotExist", err)
	}

	badDir := t.TempDir()
	write(t, badDir, "package.json", "{")

	_, err = readDeps(badDir)

	if _, ok := errors.AsType[*json.SyntaxError](err); !ok {
		t.Errorf("malformed package.json: err = %v, want *json.SyntaxError", err)
	}

	goodDir := t.TempDir()
	write(t, goodDir, "package.json", `{"dependencies":{"a":"1"},"devDependencies":{"b":"1"}}`)

	deps, err := readDeps(goodDir)
	if err != nil {
		t.Fatal(err)
	}

	if !deps["a"] || !deps["b"] || len(deps) != 2 {
		t.Errorf("deps = %v", deps)
	}
}

func TestSortedKeys(t *testing.T) {
	t.Parallel()

	if got := sortedKeys(map[string]bool{"b": true, "a": false}); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("sortedKeys = %v", got)
	}

	if got := sortedKeys(nil); got == nil || len(got) != 0 {
		t.Errorf("sortedKeys(nil) = %#v, want empty non-nil", got)
	}
}
