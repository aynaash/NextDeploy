package config

import (
	"errors"
	"testing"

	"gopkg.in/yaml.v3"
)

// decodeCloudflare decodes a serverless.cloudflare YAML body (indented by four
// spaces) into a config, leniently, so tests can build any shape.
func decodeCloudflare(t *testing.T, body string) *NextDeployConfig {
	t.Helper()

	var cfg NextDeployConfig

	err := yaml.Unmarshal([]byte("serverless:\n  provider: cloudflare\n  cloudflare:\n"+body), &cfg)
	if err != nil {
		t.Fatalf("decode test config: %v", err)
	}

	return &cfg
}

// TestValidateCloudflareConfig_ErrorText pins the exact message of every
// validation failure: docs and users quote these strings.
func TestValidateCloudflareConfig_ErrorText(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{
			name: "engine",
			body: "    engine: bogus\n",
			want: `serverless.cloudflare.engine "bogus" is invalid (must be auto, nextserver, or legacy)`,
		},
		{
			name: "whitespace engine is not empty",
			body: "    engine: \"  \"\n",
			want: `serverless.cloudflare.engine "  " is invalid (must be auto, nextserver, or legacy)`,
		},
		{
			name: "compatibility date",
			body: "    compatibility_date: 05/01/2026\n",
			want: `serverless.cloudflare.compatibility_date "05/01/2026" must use YYYY-MM-DD format`,
		},
		{
			name: "placement mode",
			body: "    placement: { mode: fast }\n",
			want: `serverless.cloudflare.placement.mode "fast" is invalid (must be smart or off)`,
		},
		{
			name: "cpu below range",
			body: "    limits: { cpu_ms: 5 }\n",
			want: `serverless.cloudflare.limits.cpu_ms=5 out of range (10..300000)`,
		},
		{
			name: "cpu above range",
			body: "    limits: { cpu_ms: 300001 }\n",
			want: `serverless.cloudflare.limits.cpu_ms=300001 out of range (10..300000)`,
		},
		{
			name: "static assets mode",
			body: "    static_assets: { mode: cdn }\n",
			want: `serverless.cloudflare.static_assets.mode "cdn" is invalid (must be r2 or workers_assets)`,
		},
		{
			name: "static assets SPA fallback",
			body: "    static_assets: { mode: workers_assets, not_found_handling: single-page-application }\n",
			want: `serverless.cloudflare.static_assets.not_found_handling "single-page-application" is not supported: ` +
				`Cloudflare applies it before the Worker runs, so it would answer Next.js routes ` +
				`(dynamic pages, middleware, protected paths) with a static file. Next.js renders ` +
				`its own not-found page in the Worker; remove the setting or use "none"`,
		},
		{
			name: "static assets 404 page",
			body: "    static_assets: { mode: workers_assets, not_found_handling: 404-page }\n",
			want: `serverless.cloudflare.static_assets.not_found_handling "404-page" is not supported: ` +
				`Cloudflare applies it before the Worker runs, so it would answer Next.js routes ` +
				`(dynamic pages, middleware, protected paths) with a static file. Next.js renders ` +
				`its own not-found page in the Worker; remove the setting or use "none"`,
		},
		{
			name: "static assets not found unknown",
			body: "    static_assets: { not_found_handling: spa }\n",
			want: `serverless.cloudflare.static_assets.not_found_handling "spa" is invalid (must be none)`,
		},
		{
			name: "static assets binding takes the R2 name",
			body: "    static_assets: { mode: workers_assets, binding: assets }\n",
			want: `serverless.cloudflare.static_assets.binding "assets" is reserved for the R2 asset bucket ` +
				`the Worker reads; pick another name (default STATIC_ASSETS)`,
		},
		{
			name: "run_worker_first rule syntax",
			body: "    static_assets: { mode: workers_assets, run_worker_first: [\"admin/*\"] }\n",
			want: `serverless.cloudflare.static_assets.run_worker_first rule "admin/*" must start with / or !/`,
		},
		{
			name: "run_worker_first only negated",
			body: "    static_assets: { mode: workers_assets, run_worker_first: [\"!/a\", \"!/b\"] }\n",
			want: `serverless.cloudflare.static_assets.run_worker_first "!/a, !/b" needs at least one rule that is not negated`,
		},
		{
			name: "cache purge strategy",
			body: "    cache_purge: { strategy: all }\n",
			want: `serverless.cloudflare.cache_purge.strategy "all" is invalid ` +
				`(must be hosts, prefixes, tags, everything, or none)`,
		},
		{
			name: "vectorize without name",
			body: "    resources:\n      vectorize: [{ dimensions: 3, metric: cosine }]\n",
			want: `serverless.cloudflare.resources.vectorize entry requires name`,
		},
		{
			name: "vectorize dimensions",
			body: "    resources:\n      vectorize: [{ name: vec, metric: cosine }]\n",
			want: `serverless.cloudflare.resources.vectorize[vec]: dimensions must be > 0`,
		},
		{
			name: "vectorize metric",
			body: "    resources:\n      vectorize: [{ name: vec, dimensions: 3, metric: l2 }]\n",
			want: `serverless.cloudflare.resources.vectorize[vec]: metric "l2" must be cosine, euclidean, or dot-product`,
		},
		{
			name: "vectorize metadata index type",
			body: "    resources:\n      vectorize:\n        - name: vec\n          dimensions: 3\n" +
				"          metric: Dot-Product\n          metadata_indexes: [{ property_name: ts, type: date }]\n",
			want: `serverless.cloudflare.resources.vectorize[vec].metadata_indexes[ts]: ` +
				`type "date" must be string, number, or boolean`,
		},
		{
			name: "d1 read replication",
			body: "    resources:\n      d1: [{ name: db, read_replication: always }]\n",
			want: `serverless.cloudflare.resources.d1[db]: read_replication "always" must be auto or disabled`,
		},
		{
			name: "dns record type",
			body: "    resources:\n      dns: [{ name: www, type: PTR }]\n",
			want: `serverless.cloudflare.resources.dns[www]: unsupported record type "PTR"`,
		},
		{
			name: "blank binding name",
			body: "    bindings:\n      r2: [{ name: \" \" }]\n",
			want: `serverless.cloudflare.bindings.r2: binding name is required`,
		},
		{
			name: "duplicate across kinds",
			body: "    bindings:\n      r2: [{ name: X }]\n      plain_text: [{ name: X, value: v }]\n",
			want: `duplicate Cloudflare Worker binding name "X" (declared in both r2 and plain_text)`,
		},
		{
			name: "duplicate version metadata",
			body: "    bindings:\n      browser: [{ name: META }]\n      version_metadata: { name: META }\n",
			want: `duplicate Cloudflare Worker binding name "META" (declared in both browser and version_metadata)`,
		},
		{
			name: "durable object class",
			body: "    bindings:\n      durable_objects: [{ name: ROOM }]\n",
			want: `serverless.cloudflare.bindings.durable_objects[ROOM]: class (or class_name) is required`,
		},
		{
			name: "workflow fields",
			body: "    bindings:\n      workflows: [{ binding: WF, name: wf }]\n",
			want: `serverless.cloudflare.bindings.workflows[WF]: name and class_name are required`,
		},
		{
			name: "service target",
			body: "    bindings:\n      services: [{ name: SVC }]\n",
			want: `serverless.cloudflare.bindings.services[SVC]: target service name is required`,
		},
		{
			name: "d1 binding id",
			body: "    bindings:\n      d1: [{ name: DB }]\n",
			want: `serverless.cloudflare.bindings.d1[DB]: id or ref is required`,
		},
		{
			name: "kv binding id",
			body: "    bindings:\n      kv: [{ name: KV }]\n",
			want: `serverless.cloudflare.bindings.kv[KV]: namespace_id or ref is required`,
		},
		{
			name: "hyperdrive binding id",
			body: "    bindings:\n      hyperdrive: [{ name: HD }]\n",
			want: `serverless.cloudflare.bindings.hyperdrive[HD]: id or ref is required`,
		},
		{
			name: "secrets store secret name",
			body: "    bindings:\n      secrets_store: [{ name: SS, store_id: s }]\n",
			want: `serverless.cloudflare.bindings.secrets_store[SS]: secret_name is required`,
		},
		{
			name: "secrets store id",
			body: "    bindings:\n      secrets_store: [{ name: SS, secret_name: k }]\n",
			want: `serverless.cloudflare.bindings.secrets_store[SS]: store_id or ref is required`,
		},
		{
			name: "dispatch namespace",
			body: "    bindings:\n      dispatch_namespaces: [{ name: DN }]\n",
			want: `serverless.cloudflare.bindings.dispatch_namespaces[DN]: namespace or ref is required`,
		},
		{
			name: "mtls certificate",
			body: "    bindings:\n      mtls_certificates: [{ name: M }]\n",
			want: `serverless.cloudflare.bindings.mtls_certificates[M]: certificate_id is required`,
		},
		{
			name: "rate limiter namespace",
			body: "    bindings:\n      ratelimit: [{ name: RL, limit: 5, period: 10 }]\n",
			want: `serverless.cloudflare.bindings.ratelimit[RL]: namespace_id is required`,
		},
		{
			name: "rate limiter limit",
			body: "    bindings:\n      ratelimit: [{ name: RL, namespace_id: ns, period: 10 }]\n",
			want: `serverless.cloudflare.bindings.ratelimit[RL]: limit must be 1 or more (got 0)`,
		},
		{
			name: "resource name",
			body: "    resources:\n      kv: [{ binding: KV }]\n",
			want: `serverless.cloudflare.resources.kv entry requires name`,
		},
		{
			name: "ai gateway slug",
			body: "    resources:\n      ai_gateway: [{ cache_ttl: 5 }]\n",
			want: `serverless.cloudflare.resources.ai_gateway entry requires slug`,
		},
		{
			name: "dns fields",
			body: "    resources:\n      dns: [{ name: www, type: A }]\n",
			want: `serverless.cloudflare.resources.dns[www]: zone, name and content are required`,
		},
		{
			name: "zone settings zone",
			body: "    resources:\n      zone_settings: { min_ttl: 60 }\n",
			want: `serverless.cloudflare.resources.zone_settings: zone is required`,
		},
		{
			name: "zone settings auto ttl",
			body: "    resources:\n      zone_settings: { zone: example.com, min_ttl: 1 }\n",
			want: `serverless.cloudflare.resources.zone_settings.min_ttl=1 (auto) is not a valid floor; ` +
				`pick an explicit number of seconds`,
		},
		{
			name: "analytics dataset",
			body: "    bindings:\n      analytics_engine: [{ name: AE }]\n",
			want: `serverless.cloudflare.bindings.analytics_engine[AE]: dataset is required`,
		},
		{
			name: "rate limiter period",
			body: "    bindings:\n      ratelimit: [{ name: RL, namespace_id: ns1, limit: 5, period: 30 }]\n",
			want: `serverless.cloudflare.bindings.ratelimit[RL]: period must be 10 or 60 seconds (got 30)`,
		},
		{
			name: "first failing check wins",
			body: "    engine: bogus\n    compatibility_date: nope\n",
			want: `serverless.cloudflare.engine "bogus" is invalid (must be auto, nextserver, or legacy)`,
		},
		{
			name: "per-item check runs before later duplicates",
			body: "    bindings:\n      durable_objects: [{ name: ROOM }, { name: ROOM, class: R }]\n",
			want: `serverless.cloudflare.bindings.durable_objects[ROOM]: class (or class_name) is required`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := ValidateCloudflareConfig(decodeCloudflare(t, test.body))
			if err == nil {
				t.Fatalf("want error %q, got nil", test.want)
			}

			if err.Error() != test.want {
				t.Fatalf("error text:\n got %q\nwant %q", err.Error(), test.want)
			}

			if !errors.Is(err, ErrInvalidCloudflareConfig) {
				t.Fatalf("error %v does not wrap ErrInvalidCloudflareConfig", err)
			}
		})
	}
}

// A config that uses every binding kind and every accepted enum spelling must
// validate cleanly.
func TestValidateCloudflareConfig_AcceptsEveryKind(t *testing.T) {
	cfg := decodeCloudflare(t, `    engine: " NextServer "
    compatibility_date: "2026-05-01"
    placement: { mode: smart }
    limits: { cpu_ms: 300000 }
    static_assets: { mode: workers_assets, binding: EDGE, not_found_handling: " None ", run_worker_first: ["/admin/*", "!/admin/public/*"] }
    cache_purge: { strategy: tags }
    resources:
      vectorize: [{ name: vec, dimensions: 3, metric: cosine, metadata_indexes: [{ property_name: p, type: number }] }]
      d1: [{ name: db, read_replication: disabled }, { name: db2 }]
      dns: [{ zone: example.com, name: www, type: cname, content: example.net }]
      ai_gateway: [{ slug: gw }]
      dispatch_namespaces: [{ name: tenants }]
      secrets_store: [{ name: store }]
      r2: [{ name: bucket }]
      kv: [{ name: kv }]
      zone_settings: { zone: example.com, min_ttl: 60 }
    bindings:
      r2: [{ name: R2 }]
      d1: [{ name: D1, ref: db }]
      kv: [{ name: KV, id: kv-id }]
      hyperdrive: [{ name: HD, id: hd-id }]
      queues: { producers: [{ name: Q, queue: q }] }
      vectorize: [{ name: VEC }]
      ai: [{ name: AI }]
      durable_objects: [{ name: DO, class: Room }]
      workflows: [{ binding: WF, name: wf, class_name: Flow }]
      secrets_store: [{ name: SS, store_id: store, secret_name: key }]
      images: [{ name: IMG }]
      services: [{ name: SVC, service: auth }]
      browser: [{ name: BR }]
      analytics_engine: [{ name: AE, dataset: ds }]
      dispatch_namespaces: [{ name: DN, namespace: tenants }]
      mtls_certificates: [{ name: MTLS, certificate_id: cert }]
      ratelimit: [{ name: RL, namespace_id: "1", limit: 5, period: 60 }, { name: RL10, namespace_id: "2", limit: 5, period: 10 }]
      plain_text: [{ name: PT, value: v }]
      version_metadata: { name: META }
`)

	err := ValidateCloudflareConfig(cfg)
	if err != nil {
		t.Fatalf("ValidateCloudflareConfig: %v", err)
	}
}

func TestValidateCloudflareConfig_NoCloudflareBlock(t *testing.T) {
	onlyServerless := new(NextDeployConfig)
	onlyServerless.Serverless = new(ServerlessConfig)

	for _, cfg := range []*NextDeployConfig{nil, new(NextDeployConfig), onlyServerless} {
		err := ValidateCloudflareConfig(cfg)
		if err != nil {
			t.Fatalf("ValidateCloudflareConfig(%+v) = %v, want nil", cfg, err)
		}
	}
}

func TestNormalizeCloudflareShortcuts(t *testing.T) {
	t.Run("explicit binding wins over shorthand", func(t *testing.T) {
		cfg := decodeCloudflare(t, `    bindings:
      r2: [{ name: MEDIA, bucket: explicit }]
    resources:
      r2: [{ name: from-resource, binding: MEDIA }, { name: other }]
      hyperdrive: [{ name: pg, binding: PG }]
      vectorize: [{ name: vec, binding: VEC }]
`)
		normalizeCloudflareShortcuts(cfg)

		bindings := cfg.Serverless.Cloudflare.Bindings
		if len(bindings.R2) != 1 || bindings.R2[0].Bucket != "explicit" {
			t.Fatalf("R2 bindings = %+v, want only the explicit one", bindings.R2)
		}

		if len(bindings.Hyperdrive) != 1 || bindings.Hyperdrive[0].Ref != "pg" {
			t.Fatalf("Hyperdrive bindings = %+v", bindings.Hyperdrive)
		}

		if len(bindings.Vectorize) != 1 || bindings.Vectorize[0].Index != "vec" {
			t.Fatalf("Vectorize bindings = %+v", bindings.Vectorize)
		}
	})

	t.Run("aliases fold into canonical fields", func(t *testing.T) {
		cfg := decodeCloudflare(t, `    bindings:
      durable_objects: [{ name: A, class_name: Alias, script_name: s1 }, { name: B, class: Real, class_name: Alias }]
`)
		normalizeCloudflareShortcuts(cfg)

		objects := cfg.Serverless.Cloudflare.Bindings.DurableObjects
		if objects[0].ClassName != "Alias" || objects[0].Script != "s1" || objects[0].ClassNameAlias != "" {
			t.Fatalf("alias not folded: %+v", objects[0])
		}

		if objects[1].ClassName != "Real" || objects[1].ClassNameAlias != "" {
			t.Fatalf("canonical value must win and alias be cleared: %+v", objects[1])
		}
	})

	t.Run("no cloudflare block is a no-op", func(_ *testing.T) {
		normalizeCloudflareShortcuts(nil)
		normalizeCloudflareShortcuts(new(NextDeployConfig))
	})
}
