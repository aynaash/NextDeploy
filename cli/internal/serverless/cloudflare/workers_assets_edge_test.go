package cloudflare

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/workers"

	"github.com/aynaash/nextdeploy/v2/internal/packaging"
	"github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

// edgeTestBuild is a packaged build laid out like the packager's output:
// public/ files under <dir>/public, page output under <dir>/server/app,
// chunks under <dir>/static.
type edgeTestBuild struct {
	dir    string
	assets []packaging.S3Asset
	meta   *nextcore.NextCorePayload
}

func newEdgeTestBuild(t *testing.T) *edgeTestBuild {
	t.Helper()

	meta := new(nextcore.NextCorePayload)
	meta.OutputMode = nextcore.OutputModeStandalone
	meta.StaticAssets = new(nextcore.StaticAssets)
	meta.NextBuildMetadata.RoutesManifest = map[string]any{
		"headers":   []any{},
		"redirects": []any{map[string]any{"source": "/:path+/", "internal": true}},
		"rewrites":  map[string]any{"beforeFiles": []any{}, "afterFiles": []any{}, "fallback": []any{}},
	}

	// The `next build` output the policy reads: a rule-free routes manifest
	// and empty middleware manifests.
	meta.DistDir = filepath.Join(t.TempDir(), ".next")
	build := &edgeTestBuild{dir: t.TempDir(), assets: nil, meta: meta}
	build.distFile(t, "routes-manifest.json", meta.NextBuildMetadata.RoutesManifest)
	build.distFile(t, "server/middleware-manifest.json", map[string]any{"middleware": map[string]any{}})
	build.distFile(t, "server/functions-config-manifest.json", map[string]any{"functions": map[string]any{}})

	return build
}

// distFile writes one JSON file of the build's dist dir.
func (b *edgeTestBuild) distFile(t *testing.T, name string, doc any) {
	t.Helper()

	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}

	full := filepath.Join(b.meta.DistDir, filepath.FromSlash(name))

	err = os.MkdirAll(filepath.Dir(full), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(full, raw, 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

func (b *edgeTestBuild) add(t *testing.T, sub, key, body string) {
	t.Helper()

	asset := providerWriteAsset(t, filepath.Join(b.dir, sub), key, body)
	asset.S3Key = key
	b.assets = append(b.assets, asset)
}

func (b *edgeTestBuild) chunk(t *testing.T, key string) {
	t.Helper()
	b.add(t, "build", key, "chunk "+key)
}

func (b *edgeTestBuild) page(t *testing.T, key string) {
	t.Helper()
	b.add(t, "server/app", key, "SECRET page output "+key)
}

func (b *edgeTestBuild) public(t *testing.T, key string) {
	t.Helper()
	b.add(t, "public", key, "public "+key)

	entry := new(nextcore.StaticAsset)
	entry.PublicPath = "/" + key
	b.meta.StaticAssets.PublicDir = append(b.meta.StaticAssets.PublicDir, *entry)
}

// typical is the reviewer's leak fixture: a prerendered protected /admin
// next to one chunk and one public file.
func (b *edgeTestBuild) typical(t *testing.T) *edgeTestBuild {
	t.Helper()
	b.chunk(t, "_next/static/chunks/app.js")
	b.page(t, "admin.html")
	b.page(t, "admin.rsc")
	b.page(t, "admin.segments/_tree.segment.rsc")
	b.page(t, "index.html")
	b.public(t, "robots.txt")
	b.public(t, "reports/q1.pdf")
	b.add(t, "nextdeploy", isrTagMapKey, `{"t":["/admin"]}`)

	return b
}

func edgeKeys(assets []packaging.S3Asset) []string {
	keys := make([]string, 0, len(assets))
	for _, asset := range assets {
		keys = append(keys, asset.S3Key)
	}

	slices.Sort(keys)

	return keys
}

func assertEdgeKeys(t *testing.T, got []packaging.S3Asset, want ...string) {
	t.Helper()

	slices.Sort(want)

	if keys := edgeKeys(got); !slices.Equal(keys, want) {
		t.Fatalf("edge keys = %v, want %v", keys, want)
	}
}

// TestDeployStatic_WorkersAssetsKeepsPagesBehindWorker is the reviewer's
// leak: in workers_assets mode every prerendered page went to Workers
// Static Assets (served before the guard) and nothing went to R2 (which
// the Worker reads).
func TestDeployStatic_WorkersAssetsKeepsPagesBehindWorker(t *testing.T) {
	build := newEdgeTestBuild(t).typical(t)

	cfg := newProviderTestConfig("")
	cfBlock := newProviderTestCloudflareConfig(cfg)
	cfBlock.StaticAssets = new(config.CFStaticAssets)
	cfBlock.StaticAssets.Mode = "workers_assets"

	probe, _ := newProviderTestProvider(t, nil)
	sessionKey := "POST /accounts/" + providerTestAccountID + "/workers/scripts/" +
		probe.getWorkerName(cfg) + "/assets-upload-session"

	fakeCF, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
		providerEnvBucketKey(t, cfg): providerStatic(providerCFOK(map[string]any{"name": "b"})),
		sessionKey:                   providerStatic(providerCFOK(map[string]any{"jwt": "completion-jwt", "buckets": []any{}})),
	})
	fakeR2, client := newProviderFakeR2(t)
	provider, _ := newProviderTestProvider(t, srv)
	provider.r2s3 = client

	pkg := new(packaging.PackageResult)
	pkg.S3Assets = build.assets

	err := provider.DeployStatic(t.Context(), pkg, cfg, build.meta)
	if err != nil {
		t.Fatalf("DeployStatic: %v", err)
	}

	var session struct {
		Manifest map[string]workersAssetEntry `json:"manifest"`
	}

	err = json.Unmarshal(fakeCF.bodyOf(sessionKey), &session)
	if err != nil {
		t.Fatalf("session body: %v", err)
	}

	uploaded := make([]string, 0, len(session.Manifest))
	for key := range session.Manifest {
		uploaded = append(uploaded, key)
	}

	slices.Sort(uploaded)

	want := []string{"/_next/static/chunks/app.js", "/reports/q1.pdf", "/robots.txt"}
	if !slices.Equal(uploaded, want) {
		t.Fatalf("Workers Static Assets manifest = %v, want only %v", uploaded, want)
	}

	bucket := provider.getBucketName(cfg)
	for _, key := range []string{
		"_next/static/chunks/app.js",
		mutableAssetPrefix + build.meta.AssetVersion + "/admin.html",
		mutableAssetPrefix + build.meta.AssetVersion + "/admin.rsc",
		mutableAssetPrefix + build.meta.AssetVersion + "/admin.segments/_tree.segment.rsc",
		mutableAssetPrefix + build.meta.AssetVersion + "/robots.txt",
	} {
		if _, ok := fakeR2.get(bucket + "/" + key); !ok {
			t.Errorf("R2 is missing %s (the Worker reads it from env.ASSETS); keys=%v", key, fakeR2.keys())
		}
	}

	if provider.assetsCompletionJWT != "completion-jwt" {
		t.Fatalf("jwt = %q", provider.assetsCompletionJWT)
	}
}

func TestDeployStatic_WorkersAssetsNeedsR2(t *testing.T) {
	build := newEdgeTestBuild(t).typical(t)

	cfg := newProviderTestConfig("")
	cfBlock := newProviderTestCloudflareConfig(cfg)
	cfBlock.StaticAssets = new(config.CFStaticAssets)
	cfBlock.StaticAssets.Mode = "workers_assets"

	fakeCF, srv := newProviderFakeCF(t, nil)
	provider, _ := newProviderTestProvider(t, srv)

	pkg := new(packaging.PackageResult)
	pkg.S3Assets = build.assets

	err := provider.DeployStatic(t.Context(), pkg, cfg, build.meta)
	if err == nil || !strings.Contains(err.Error(), "failed to ensure R2 bucket") {
		t.Fatalf("err = %v, want the R2 failure (the Worker cannot run without R2)", err)
	}

	for _, call := range fakeCF.calls {
		if strings.HasSuffix(call, "/assets-upload-session") {
			t.Fatalf("Workers Static Assets must not be touched when R2 failed: %v", fakeCF.calls)
		}
	}
}

func TestDeployStatic_WorkersAssetsStaticExportSkipsEdge(t *testing.T) {
	build := newEdgeTestBuild(t).typical(t)
	build.meta.OutputMode = nextcore.OutputModeExport

	cfg := newProviderTestConfig("")
	cfBlock := newProviderTestCloudflareConfig(cfg)
	cfBlock.StaticAssets = new(config.CFStaticAssets)
	cfBlock.StaticAssets.Mode = "workers_assets"

	fakeCF, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
		providerEnvBucketKey(t, cfg): providerStatic(providerCFOK(map[string]any{"name": "b"})),
	})
	_, client := newProviderFakeR2(t)
	provider, logs := newProviderTestProvider(t, srv)
	provider.r2s3 = client

	pkg := new(packaging.PackageResult)
	pkg.S3Assets = build.assets

	err := provider.DeployStatic(t.Context(), pkg, cfg, build.meta)
	if err != nil {
		t.Fatalf("DeployStatic: %v", err)
	}

	if provider.assetsCompletionJWT != "" || len(fakeCF.calls) != 1 || !strings.Contains(logs.String(), "Static export") {
		t.Fatalf("calls = %v, jwt = %q, logs:\n%s", fakeCF.calls, provider.assetsCompletionJWT, logs.String())
	}
}

func TestDeployStatic_WorkersAssetsBadProtection(t *testing.T) {
	cfg := newProviderTestConfig("")
	cfBlock := newProviderTestCloudflareConfig(cfg)
	cfBlock.StaticAssets = new(config.CFStaticAssets)
	cfBlock.StaticAssets.Mode = "workers_assets"
	cfBlock.Protection = new(config.CFProtection)
	cfBlock.Protection.Enabled = true // no rules: BuildRuntime refuses it.

	provider, _ := newProviderTestProvider(t, nil)

	err := provider.deployStaticViaWorkersAssets(t.Context(), new(packaging.PackageResult), cfg, nil)
	if err == nil || !strings.Contains(err.Error(), "workers static assets") {
		t.Fatalf("err = %v", err)
	}
}

func TestDeployStatic_WorkersAssetsNothingSafe(t *testing.T) {
	cfg := newProviderTestConfig("")
	cfBlock := newProviderTestCloudflareConfig(cfg)
	cfBlock.StaticAssets = new(config.CFStaticAssets)
	cfBlock.StaticAssets.Mode = "workers_assets"

	build := newEdgeTestBuild(t)
	build.page(t, "admin.html")

	provider, logs := newProviderTestProvider(t, nil)
	pkg := new(packaging.PackageResult)
	pkg.S3Assets = build.assets

	err := provider.deployStaticViaWorkersAssets(t.Context(), pkg, cfg, build.meta)
	if err != nil || provider.assetsCompletionJWT != "" || !strings.Contains(logs.String(), "nothing is safe") {
		t.Fatalf("err = %v, jwt = %q, logs:\n%s", err, provider.assetsCompletionJWT, logs.String())
	}
}

func TestEdgeAssets_NoGuardNoMiddleware(t *testing.T) {
	build := newEdgeTestBuild(t).typical(t)
	policy := newEdgeAssetPolicy(build.meta, nil, false)

	assertEdgeKeys(t, policy.edgeAssets(build.assets),
		"_next/static/chunks/app.js", "reports/q1.pdf", "robots.txt")
}

func TestEdgeAssets_MiddlewareKeepsPublicFilesInWorker(t *testing.T) {
	for name, mutate := range map[string]func(meta *nextcore.NextCorePayload){
		"middleware":     func(meta *nextcore.NextCorePayload) { meta.Middleware = new(nextcore.MiddlewareConfig) },
		"proxy":          func(meta *nextcore.NextCorePayload) { meta.Proxy = new(nextcore.MiddlewareConfig) },
		"i18n":           func(meta *nextcore.NextCorePayload) { meta.I18n = new(nextcore.I18nConfig) },
		"trailing slash": func(meta *nextcore.NextCorePayload) { meta.TrailingSlash = true },
		"no routes manifest": func(meta *nextcore.NextCorePayload) {
			meta.NextBuildMetadata.RoutesManifest = nil
		},
		"unmarshalable routes manifest": func(meta *nextcore.NextCorePayload) {
			meta.NextBuildMetadata.RoutesManifest = func() {}
		},
		"headers": func(meta *nextcore.NextCorePayload) {
			meta.NextBuildMetadata.RoutesManifest = map[string]any{"headers": []any{map[string]any{"source": "/(.*)"}}}
		},
		"own redirect": func(meta *nextcore.NextCorePayload) {
			meta.NextBuildMetadata.RoutesManifest = map[string]any{"redirects": []any{map[string]any{"source": "/old"}}}
		},
		"flat rewrites": func(meta *nextcore.NextCorePayload) {
			meta.NextBuildMetadata.RoutesManifest = map[string]any{"rewrites": []any{map[string]any{"source": "/a"}}}
		},
		"beforeFiles rewrite": func(meta *nextcore.NextCorePayload) {
			meta.NextBuildMetadata.RoutesManifest = map[string]any{
				"rewrites": map[string]any{"beforeFiles": []any{map[string]any{"source": "/a"}}},
			}
		},
		"odd rewrites": func(meta *nextcore.NextCorePayload) {
			meta.NextBuildMetadata.RoutesManifest = map[string]any{"rewrites": "nope"}
		},
		"manifest i18n": func(meta *nextcore.NextCorePayload) {
			meta.NextBuildMetadata.RoutesManifest = map[string]any{"i18n": map[string]any{"locales": []any{"en"}}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			build := newEdgeTestBuild(t).typical(t)
			mutate(build.meta)

			policy := newEdgeAssetPolicy(build.meta, nil, false)
			assertEdgeKeys(t, policy.edgeAssets(build.assets), "_next/static/chunks/app.js")
		})
	}
}

func TestEdgeAssets_FlatEmptyRewritesAreRuleFree(t *testing.T) {
	build := newEdgeTestBuild(t).typical(t)
	build.meta.NextBuildMetadata.RoutesManifest = map[string]any{"rewrites": []any{}, "i18n": nil}

	policy := newEdgeAssetPolicy(build.meta, nil, false)
	assertEdgeKeys(t, policy.edgeAssets(build.assets),
		"_next/static/chunks/app.js", "reports/q1.pdf", "robots.txt")
}

func TestEdgeAssets_NilMetaKeepsOnlyChunks(t *testing.T) {
	build := newEdgeTestBuild(t).typical(t)

	policy := newEdgeAssetPolicy(nil, nil, false)
	assertEdgeKeys(t, policy.edgeAssets(build.assets), "_next/static/chunks/app.js")
}

// TestEdgeAssets_GuardedPublicFiles: under cloudflare.protection a public
// file goes to the edge only when the guard would wave it through.
func TestEdgeAssets_GuardedPublicFiles(t *testing.T) {
	cases := []struct {
		name   string
		public []string
		want   []string
	}{
		{"always-public only", []string{"/_next/*", "/favicon.ico", "/robots.txt"}, []string{"robots.txt"}},
		{"user glob", []string{"/_next/*", "/reports/*"}, []string{"reports/q1.pdf"}},
		{"directory form", []string{"/reports/q1.pdf/*"}, []string{"reports/q1.pdf"}},
		{"star suffix", []string{"/rob*"}, []string{"robots.txt"}},
		{"middle star", []string{"/re*/q1.pdf"}, []string{"reports/q1.pdf"}},
		{"nothing public", nil, nil},
		{"near miss", []string{"/reports", "/robots.tx", "/robots.txt?"}, nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			build := newEdgeTestBuild(t).typical(t)

			policy := newEdgeAssetPolicy(build.meta, tc.public, true)
			assertEdgeKeys(t, policy.edgeAssets(build.assets), append([]string{"_next/static/chunks/app.js"}, tc.want...)...)
		})
	}
}

func TestEdgeAssets_BasePath(t *testing.T) {
	build := newEdgeTestBuild(t).typical(t)
	build.meta.BasePath = "/docs/"

	policy := newEdgeAssetPolicy(build.meta, nil, false)
	assertEdgeKeys(t, policy.edgeAssets(build.assets),
		"docs/_next/static/chunks/app.js", "docs/reports/q1.pdf", "docs/robots.txt")

	// A publicPaths rule may name the basePath form.
	guarded := newEdgeAssetPolicy(build.meta, []string{"/docs/robots.txt"}, true)
	assertEdgeKeys(t, guarded.edgeAssets(build.assets), "docs/_next/static/chunks/app.js", "docs/robots.txt")
}

func TestEdgeAssets_PublicFilesThatStayInWorker(t *testing.T) {
	build := newEdgeTestBuild(t)
	build.public(t, "google123.html")
	build.public(t, "manifest.json")
	build.public(t, "my file.pdf")
	build.public(t, "_nextdeploy/x.txt")
	build.public(t, "_next/data/x.json")
	build.public(t, "x.segments/a.txt")
	build.public(t, "ok-file_1~v@2+.txt")
	// A public file sharing a key with page output never goes out.
	build.public(t, "about.txt")
	build.page(t, "about.txt")
	// Page output the build wrongly lists as public is still not public:
	// its file is not under public/.
	build.page(t, "listed.txt")

	entry := new(nextcore.StaticAsset)
	entry.PublicPath = "/listed.txt"
	build.meta.StaticAssets.PublicDir = append(build.meta.StaticAssets.PublicDir, *entry)

	// A file that cannot be stat'd stays out (R2 reports the error).
	missing := providerWriteAsset(t, filepath.Join(build.dir, "public"), "gone.txt", "x")
	build.assets = append(build.assets, missing)

	err := os.Remove(missing.LocalPath)
	if err != nil {
		t.Fatal(err)
	}

	gone := new(nextcore.StaticAsset)
	gone.PublicPath = "/gone.txt"
	build.meta.StaticAssets.PublicDir = append(build.meta.StaticAssets.PublicDir, *gone)

	policy := newEdgeAssetPolicy(build.meta, nil, false)
	assertEdgeKeys(t, policy.edgeAssets(build.assets), "ok-file_1~v@2+.txt")
}

func TestEdgeAssets_TooLargeStaysOnR2(t *testing.T) {
	build := newEdgeTestBuild(t)
	build.chunk(t, "_next/static/media/huge.bin")

	err := os.Truncate(build.assets[0].LocalPath, workersAssetsMaxFileBytes+1)
	if err != nil {
		t.Fatal(err)
	}

	policy := newEdgeAssetPolicy(build.meta, nil, false)
	assertEdgeKeys(t, policy.edgeAssets(build.assets))
}

func TestEdgeSafeKey(t *testing.T) {
	for key, want := range map[string]bool{
		"":                      false,
		"a//b.txt":              false,
		"a/./b.txt":             false,
		"a/../b.txt":            false,
		"isr-tag-map.json":      false,
		"_next/static/a%20b.js": false,
		"_next/image":           false,
		"_next/static/a.js":     true,
		"a/b-c.txt":             true,
	} {
		if got := edgeSafeKey(key); got != want {
			t.Errorf("edgeSafeKey(%q) = %v, want %v", key, got, want)
		}
	}
}

// TestGuardPathPublic mirrors guard.mjs pathMatches cases.
func TestGuardPathPublic(t *testing.T) {
	cases := []struct {
		route   string
		pattern string
		want    bool
	}{
		{"/robots.txt", "/robots.txt", true},
		{"/app", "/app/*", true},
		{"/app/x/y.png", "/app/*", true},
		{"/apple", "/app/*", false},
		{"/a/b/c.txt", "/*.txt", true},
		{"/a.txt", "/**", true},
		{"/abc", "/a*c", true},
		{"/abd", "/a*c", false},
		{"/a", "", false},
		{"/abcbc", "/a*bc", true},
	}

	for _, tc := range cases {
		if got := guardPathPublic(tc.route, []string{tc.pattern}); got != tc.want {
			t.Errorf("guardPathPublic(%q, %q) = %v, want %v", tc.route, tc.pattern, got, tc.want)
		}
	}
}

func TestBuildWorkersAssetsMetadata_HTMLHandlingNone(t *testing.T) {
	raw, err := json.Marshal(buildWorkersAssetsMetadata("tok", nil, "/docs"))
	if err != nil {
		t.Fatal(err)
	}

	got := string(raw)
	for _, frag := range []string{
		`"html_handling":"none"`,
		`"_headers":"/docs/_next/static/*\n  Cache-Control: public, max-age=31536000, immutable\n"`,
	} {
		if !strings.Contains(got, frag) {
			t.Errorf("metadata missing %s\ngot: %s", frag, got)
		}
	}

	if strings.Contains(got, "not_found_handling") || strings.Contains(got, "run_worker_first") {
		t.Errorf("unset options must stay unset: %s", got)
	}
}

func TestAttachPendingAssets(t *testing.T) {
	t.Run("no upload leaves metadata alone", func(t *testing.T) {
		provider, _ := newProviderTestProvider(t, nil)
		scriptMeta := new(workers.ScriptUpdateParamsMetadata)

		err := provider.attachPendingAssets(scriptMeta, nil)
		if err != nil || scriptMeta.Assets.Present || scriptMeta.Bindings.Present {
			t.Fatalf("err = %v, meta = %+v", err, scriptMeta)
		}
	})

	t.Run("adds the assets binding", func(t *testing.T) {
		provider, _ := newProviderTestProvider(t, nil)
		provider.assetsCompletionJWT = "jwt"
		provider.assetsBasePath = ""

		scriptMeta := new(workers.ScriptUpdateParamsMetadata)
		scriptMeta.Bindings = cloudflare.F(autoAssetsBinding(nil, "bucket"))

		err := provider.attachPendingAssets(scriptMeta, nil)
		if err != nil {
			t.Fatal(err)
		}

		raw, err := json.Marshal(scriptMeta)
		if err != nil {
			t.Fatal(err)
		}

		for _, frag := range []string{
			`{"bucket_name":"bucket","name":"ASSETS","type":"r2_bucket"}`,
			`{"name":"STATIC_ASSETS","type":"assets"}`,
			`"html_handling":"none"`,
			`"jwt":"jwt"`,
		} {
			if !strings.Contains(string(raw), frag) {
				t.Errorf("metadata missing %s\ngot: %s", frag, raw)
			}
		}

		if provider.assetsCompletionJWT != "" {
			t.Fatal("the completion token must be consumed")
		}
	})

	t.Run("custom binding name", func(t *testing.T) {
		provider, _ := newProviderTestProvider(t, nil)
		provider.assetsCompletionJWT = "jwt"

		cfBlock := new(config.CloudflareConfig)
		cfBlock.StaticAssets = new(config.CFStaticAssets)
		cfBlock.StaticAssets.Binding = " EDGE "

		scriptMeta := new(workers.ScriptUpdateParamsMetadata)

		err := provider.attachPendingAssets(scriptMeta, cfBlock)
		if err != nil || len(scriptMeta.Bindings.Value) != 1 || bindingName(scriptMeta.Bindings.Value[0]) != "EDGE" {
			t.Fatalf("err = %v, bindings = %+v", err, scriptMeta.Bindings.Value)
		}
	})

	t.Run("binding name clash", func(t *testing.T) {
		provider, _ := newProviderTestProvider(t, nil)
		provider.assetsCompletionJWT = "jwt"

		cfBlock := new(config.CloudflareConfig)
		cfBlock.StaticAssets = new(config.CFStaticAssets)
		cfBlock.StaticAssets.Binding = "ASSETS"

		scriptMeta := new(workers.ScriptUpdateParamsMetadata)
		scriptMeta.Bindings = cloudflare.F(autoAssetsBinding(nil, "bucket"))

		err := provider.attachPendingAssets(scriptMeta, cfBlock)
		if err == nil || !strings.Contains(err.Error(), "static_assets.binding") {
			t.Fatalf("err = %v", err)
		}
	})
}

// Reviewer repro (round 8, B): middleware.tsx (or proxy.jsx, a custom
// pageExtension) was missed by the source scan, so public files went to
// the edge ahead of the middleware. The build output names it either way.
func TestEdgePolicyKeepsPublicFilesBehindMiddlewareTheBuildRecords(t *testing.T) {
	t.Parallel()

	for name, manifest := range map[string]struct {
		file string
		doc  any
	}{
		"edge middleware.tsx": {
			file: "server/middleware-manifest.json",
			doc:  map[string]any{"middleware": map[string]any{"/": map[string]any{"name": "middleware"}}},
		},
		"node proxy.tsx": {
			file: "server/functions-config-manifest.json",
			doc:  map[string]any{"functions": map[string]any{"/_middleware": map[string]any{}}},
		},
		"unreadable": {file: "server/middleware-manifest.json", doc: "not an object"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			build := newEdgeTestBuild(t)
			build.public(t, "secret-report.pdf")
			build.distFile(t, manifest.file, manifest.doc)

			policy := newEdgeAssetPolicy(build.meta, nil, false)
			if policy.publicAtEdge || len(policy.edgeAssets(build.assets)) != 0 {
				t.Fatal("public file at the edge although the build lists a middleware / proxy")
			}
		})
	}
}

func TestEdgePolicyNeedsTheBuildsRoutesManifest(t *testing.T) {
	t.Parallel()

	build := newEdgeTestBuild(t)
	build.public(t, "robots.txt")

	err := os.Remove(filepath.Join(build.meta.DistDir, "routes-manifest.json"))
	if err != nil {
		t.Fatal(err)
	}

	if newEdgeAssetPolicy(build.meta, nil, false).publicAtEdge {
		t.Fatal("public files at the edge without the build's routes manifest")
	}
}

func TestParseMiddlewareFollowsNextsFileNameRule(t *testing.T) {
	t.Parallel()

	for _, interceptor := range []struct {
		file  string
		exts  []string
		proxy bool
	}{
		{file: "middleware.tsx", exts: nil, proxy: false},
		{file: "middleware.jsx", exts: nil, proxy: false},
		{file: "src/proxy.tsx", exts: nil, proxy: true},
		{file: "middleware.page.ts", exts: []string{"page.ts"}, proxy: false},
	} {
		dir := t.TempDir()
		full := filepath.Join(dir, filepath.FromSlash(interceptor.file))

		err := os.MkdirAll(filepath.Dir(full), 0o750)
		if err != nil {
			t.Fatal(err)
		}

		err = os.WriteFile(full, []byte("export function middleware() {}"), 0o600)
		if err != nil {
			t.Fatal(err)
		}

		mw, err := nextcore.ParseMiddleware(dir, interceptor.exts...)
		if err != nil || mw == nil {
			t.Fatalf("%s: middleware not detected (err %v)", interceptor.file, err)
		}

		px, err := nextcore.ParseProxy(dir, interceptor.exts...)
		if err != nil || (px != nil) != interceptor.proxy {
			t.Fatalf("%s: proxy detected = %v, want %v (err %v)", interceptor.file, px != nil, interceptor.proxy, err)
		}
	}
}

// Reviewer repro (round 8, C): public/.env and dir/.htaccess were uploaded
// to the edge. Next's send hides a dotfile; a file under a dot directory
// (.well-known) is served.
func TestEdgePolicyNeverUploadsDotfiles(t *testing.T) {
	t.Parallel()

	build := newEdgeTestBuild(t)
	build.public(t, ".env")
	build.public(t, "dir/.htaccess")
	build.public(t, ".well-known/.hidden")
	build.public(t, ".well-known/apple-app-site-association")

	edge := newEdgeAssetPolicy(build.meta, nil, false).edgeAssets(build.assets)

	got := make([]string, 0, len(edge))
	for _, asset := range edge {
		got = append(got, asset.S3Key)
	}

	if !slices.Equal(got, []string{".well-known/apple-app-site-association"}) {
		t.Fatalf("edge assets = %v, want only the .well-known file", got)
	}
}
