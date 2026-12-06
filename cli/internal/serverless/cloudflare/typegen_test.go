package cloudflare

import (
	"os"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// allBindingsYAML declares one binding of every kind GenerateEnvDTS knows.
const allBindingsYAML = `
serverless:
  provider: cloudflare
  cloudflare:
    static_assets: {mode: workers_assets}
    bindings:
      r2: [{name: UPLOADS, bucket: b}]
      d1: [{name: DB, ref: db}]
      kv: [{name: CACHE, ref: kv}]
      hyperdrive: [{name: PG, ref: pg}]
      queues: {producers: [{name: JOBS, queue: jobs}]}
      vectorize: [{name: IDX, index: idx}]
      ai: [{name: AI}]
      durable_objects: [{name: ROOMS, class_name: RoomDO}]
      workflows: [{name: wf, binding: ONBOARD, class_name: OnboardWF}]
      images: [{name: IMAGES}]
      services: [{name: AUTH, service: auth}]
      browser: [{name: BROWSER}]
      analytics_engine: [{name: METRICS, dataset: m}]
      dispatch_namespaces: [{name: TENANTS, namespace: t}]
      mtls_certificates: [{name: CERT, certificate_id: c}]
      ratelimit: [{name: RL, namespace_id: "1", limit: 10, period: 60}]
      secrets_store: [{name: STRIPE, store_id: s, secret_name: k}]
      version_metadata: {name: CF_VERSION_METADATA}
      plain_text: [{name: APP_ENV, value: prod}]
`

// edgeCaseBindingsYAML exercises custom static-asset binding names, names
// that need quoting, blank names, and a later binding overriding an earlier
// one with the same name.
const edgeCaseBindingsYAML = `
serverless:
  provider: cloudflare
  cloudflare:
    static_assets: {mode: WORKERS_ASSETS, binding: MY_ASSETS}
    bindings:
      r2: [{name: ASSETS, bucket: user}, {name: "  "}]
      kv: [{name: my-cache, ref: kv}, {name: SHARED, ref: kv}]
      plain_text: [{name: SHARED, value: x}, {name: 9lives, value: y}, {name: $dollar_ok, value: z}]
      version_metadata: {name: ""}
`

func loadTypegenTestConfig(t *testing.T, doc string) *config.NextDeployConfig {
	t.Helper()

	cfg := new(config.NextDeployConfig)

	err := yaml.Unmarshal([]byte(doc), cfg)
	if err != nil {
		t.Fatalf("parse test config: %v", err)
	}

	return cfg
}

func TestGenerateEnvDTS_AllBindingsAndSecrets(t *testing.T) {
	dts := GenerateEnvDTS(loadTypegenTestConfig(t, allBindingsYAML), []string{"DATABASE_URL", "APP_ENV"})
	for _, want := range []string{
		"ASSETS: R2Bucket;",
		"STATIC_ASSETS: Fetcher;",
		"UPLOADS: R2Bucket;",
		"DB: D1Database;",
		"CACHE: KVNamespace;",
		"PG: Hyperdrive;",
		"JOBS: Queue<unknown>;",
		"IDX: VectorizeIndex;",
		"AI: Ai;",
		"ROOMS: DurableObjectNamespace;",
		"ONBOARD: Workflow;",
		"IMAGES: ImagesBinding;",
		"AUTH: Fetcher;",
		"BROWSER: Fetcher;",
		"METRICS: AnalyticsEngineDataset;",
		"TENANTS: DispatchNamespace;",
		"CERT: Fetcher;",
		"RL: { limit(options: { key: string }): Promise<{ success: boolean }> };",
		"STRIPE: { get(): Promise<string> };",
		"CF_VERSION_METADATA: { id: string; tag: string; timestamp: string };",
		"APP_ENV: string;",
		"DATABASE_URL?: string;",
	} {
		if !strings.Contains(dts, want) {
			t.Errorf("generated d.ts missing %q\n--- got ---\n%s", want, dts)
		}
	}
	// PlainText APP_ENV must not be duplicated as optional secret.
	if strings.Contains(dts, "APP_ENV?: string;") {
		t.Error("PlainText binding should not be duplicated as optional secret")
	}
}

// TestGenerateEnvDTS_Golden pins the whole file byte for byte: the output is
// TypeScript that users commit, so any change shows up in their diffs.
func TestGenerateEnvDTS_Golden(t *testing.T) {
	cases := []struct {
		name    string
		cfg     *config.NextDeployConfig
		secrets []string
		want    string
	}{
		{name: "nil config", cfg: nil, secrets: nil, want: typegenGoldenNil},
		{
			name:    "all bindings",
			cfg:     loadTypegenTestConfig(t, allBindingsYAML),
			secrets: []string{"ZETA", " DATABASE_URL ", "", "APP_ENV", "my-secret"},
			want:    typegenGoldenAll,
		},
		{
			name:    "edge cases",
			cfg:     loadTypegenTestConfig(t, edgeCaseBindingsYAML),
			secrets: []string{"SHARED", "BETA", "ALPHA"},
			want:    typegenGoldenEdge,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got := GenerateEnvDTS(testCase.cfg, testCase.secrets)
			if os.Getenv("W16_PRINT_GOLDEN") != "" {
				t.Logf("GOLDEN %s\n%s", testCase.name, got)
			}

			if got != testCase.want {
				t.Errorf("GenerateEnvDTS changed:\n--- got ---\n%s\n--- want ---\n%s", got, testCase.want)
			}
		})
	}
}

func TestFormatTSProp(t *testing.T) {
	cases := []struct{ in, want string }{
		{in: "ASSETS", want: "ASSETS"},
		{in: "_private", want: "_private"},
		{in: "$dollar", want: "$dollar"},
		{in: "abc123", want: "abc123"},
		{in: "9lives", want: `"9lives"`},
		{in: "my-var", want: `"my-var"`},
		{in: "with space", want: `"with space"`},
		{in: "", want: ""},
	}
	for _, testCase := range cases {
		if got := formatTSProp(testCase.in); got != testCase.want {
			t.Errorf("formatTSProp(%q) = %q, want %q", testCase.in, got, testCase.want)
		}
	}
}

func TestIsTSIdentRune(t *testing.T) {
	cases := []struct {
		char  rune
		first bool
		want  bool
	}{
		{char: 'a', first: true, want: true},
		{char: 'Z', first: true, want: true},
		{char: '_', first: true, want: true},
		{char: '$', first: true, want: true},
		{char: '7', first: true, want: false},
		{char: '7', first: false, want: true},
		{char: '-', first: false, want: false},
		{char: 'é', first: false, want: false},
	}
	for _, testCase := range cases {
		if got := isTSIdentRune(testCase.char, testCase.first); got != testCase.want {
			t.Errorf("isTSIdentRune(%q, first=%v) = %v, want %v", testCase.char, testCase.first, got, testCase.want)
		}
	}
}

func TestEnvDTSOptionalSecrets(t *testing.T) {
	entries := envDTSEntries{}
	entries.add(" BOUND ", "string")
	entries.add("   ", "ignored")

	if len(entries) != 1 || entries["BOUND"] != "string" {
		t.Fatalf("add must trim names and skip blanks, got %v", entries)
	}

	got := envDTSOptionalSecrets([]string{"ZED", "", " BOUND", "ALPHA "}, entries)
	if strings.Join(got, ",") != "ALPHA,ZED" {
		t.Errorf("optional secrets = %v, want [ALPHA ZED]", got)
	}
}

func TestAddEnvDTSEach_LaterWins(t *testing.T) {
	entries := envDTSEntries{}
	names := []string{"A", "B"}
	addEnvDTSEach(entries, names, func(name *string) string { return *name }, "first")
	addEnvDTSEach(entries, names[:1], func(name *string) string { return *name }, "second")

	if entries["A"] != "second" || entries["B"] != "first" {
		t.Errorf("entries = %v, want A overridden by the later add", entries)
	}

	if got := collectEnvDTSEntries(new(config.NextDeployConfig)); len(got) != 1 || got["ASSETS"] != "R2Bucket" {
		t.Errorf("empty config entries = %v, want only ASSETS", got)
	}
}

// Goldens captured from the implementation before the lint refactor.
const typegenGoldenNil = "// Code generated by `nextdeploy types`. DO NOT EDIT.\n// Re-run `nextdeploy types` whenever bindings in nextdeploy.yml change.\n\ndeclare global {\n  interface CloudflareEnv {\n    ASSETS: R2Bucket;\n  }\n\n  var __nextdeployEnv: CloudflareEnv | undefined;\n}\n\nexport type NextDeployEnv = CloudflareEnv;\n\nexport function getNextDeployEnv(): CloudflareEnv {\n  return (globalThis.__nextdeployEnv ?? {}) as CloudflareEnv;\n}\n"

const typegenGoldenAll = "// Code generated by `nextdeploy types`. DO NOT EDIT.\n// Re-run `nextdeploy types` whenever bindings in nextdeploy.yml change.\n\ndeclare global {\n  interface CloudflareEnv {\n    AI: Ai;\n    APP_ENV: string;\n    ASSETS: R2Bucket;\n    AUTH: Fetcher;\n    BROWSER: Fetcher;\n    CACHE: KVNamespace;\n    CERT: Fetcher;\n    CF_VERSION_METADATA: { id: string; tag: string; timestamp: string };\n    DB: D1Database;\n    IDX: VectorizeIndex;\n    IMAGES: ImagesBinding;\n    JOBS: Queue<unknown>;\n    METRICS: AnalyticsEngineDataset;\n    ONBOARD: Workflow;\n    PG: Hyperdrive;\n    RL: { limit(options: { key: string }): Promise<{ success: boolean }> };\n    ROOMS: DurableObjectNamespace;\n    STATIC_ASSETS: Fetcher;\n    STRIPE: { get(): Promise<string> };\n    TENANTS: DispatchNamespace;\n    UPLOADS: R2Bucket;\n    DATABASE_URL?: string;\n    ZETA?: string;\n    \"my-secret\"?: string;\n  }\n\n  var __nextdeployEnv: CloudflareEnv | undefined;\n}\n\nexport type NextDeployEnv = CloudflareEnv;\n\nexport function getNextDeployEnv(): CloudflareEnv {\n  return (globalThis.__nextdeployEnv ?? {}) as CloudflareEnv;\n}\n"

const typegenGoldenEdge = "// Code generated by `nextdeploy types`. DO NOT EDIT.\n// Re-run `nextdeploy types` whenever bindings in nextdeploy.yml change.\n\ndeclare global {\n  interface CloudflareEnv {\n    $dollar_ok: string;\n    \"9lives\": string;\n    ASSETS: R2Bucket;\n    MY_ASSETS: Fetcher;\n    SHARED: string;\n    \"my-cache\": KVNamespace;\n    ALPHA?: string;\n    BETA?: string;\n  }\n\n  var __nextdeployEnv: CloudflareEnv | undefined;\n}\n\nexport type NextDeployEnv = CloudflareEnv;\n\nexport function getNextDeployEnv(): CloudflareEnv {\n  return (globalThis.__nextdeployEnv ?? {}) as CloudflareEnv;\n}\n"
