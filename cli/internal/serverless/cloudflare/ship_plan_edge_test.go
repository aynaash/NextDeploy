package cloudflare

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudflare/cloudflare-go/v6/workers"

	"github.com/aynaash/nextdeploy/v3/internal/packaging"
	"github.com/aynaash/nextdeploy/v3/shared/config"
	"github.com/aynaash/nextdeploy/v3/shared/nextcore"
)

// errReader fails every read.
type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

// TestPlanShipBundleBuildFails checks a bundle that can't be built fails
// the plan (the bundle is built from the live standalone dir here, which
// doesn't exist).
func TestPlanShipBundleBuildFails(t *testing.T) {
	t.Chdir(t.TempDir())

	_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{})
	provider, _ := newDryRunTestProvider(t, srv)

	meta := new(nextcore.NextCorePayload)
	meta.OutputMode = nextcore.OutputModeStandalone

	_, err := provider.PlanShip(t.Context(), newProviderTestConfig(""), &ShipPlanInput{
		Package: nil, Meta: meta, Secrets: nil, Provision: false,
	})
	if err == nil {
		t.Fatal("PlanShip without a standalone build succeeded")
	}

	broken := new(packaging.PackageResult)
	broken.StandaloneTarPath = filepath.Join(t.TempDir(), "missing.tar.gz")

	_, err = provider.buildPlanBundle(t.Context(), newProviderTestConfig(""), &ShipPlanInput{
		Package: broken, Meta: meta, Secrets: nil, Provision: false,
	})
	if err == nil {
		t.Fatal("a missing standalone tarball was not an error")
	}
}

// TestCompareBundleEdgeCases covers bad upload metadata and the
// workers_assets mode, which always uploads.
func TestCompareBundleEdgeCases(t *testing.T) {
	t.Parallel()

	_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{})
	provider, _ := newDryRunTestProvider(t, srv)
	bundle := &workerBundleArtifact{path: "", sum: [32]byte{}, size: 2048, wasmPaths: nil}

	cfg := newProviderTestConfig("")
	cfBlock := newProviderTestCloudflareConfig(cfg)
	cfBlock.CompatibilityDate = "not-a-date"

	out := newShipPlan("w", "b").Bundle
	if bindings := provider.compareBundle(t.Context(), cfg, bundle, nil, &out); bindings != nil ||
		!strings.Contains(out.Note, "could not build") || out.SizeKB != 2 {
		t.Errorf("bad metadata: bindings %v, bundle %+v", bindings, out)
	}

	cfBlock.CompatibilityDate = ""
	cfBlock.StaticAssets = &config.CFStaticAssets{
		Mode: workersAssetsModeNative, Binding: "", RunWorkerFirst: nil, NotFoundHandling: "",
	}

	out = newShipPlan("w", "b").Bundle
	if bindings := provider.compareBundle(t.Context(), cfg, bundle, nil, &out); bindings == nil ||
		out.Unchanged || !strings.Contains(out.Note, "workers_assets") {
		t.Errorf("workers_assets: bindings %v, bundle %+v", bindings, out)
	}

	if got := scriptBindings(new(workers.ScriptUpdateParamsMetadata)); got == nil || len(got) != 0 {
		t.Errorf("bindings of empty metadata = %v, want empty", got)
	}
}

// TestDryRunRefResolverResolved checks a ref already provisioned resolves
// to its id, not the placeholder.
func TestDryRunRefResolverResolved(t *testing.T) {
	t.Parallel()

	provider, _ := newProviderTestProvider(t, nil)
	provider.provisioned = newResourceMap()
	provider.provisioned.set("kv", "cache", "kv-id")

	id, ok := provider.dryRunRefResolver(t.Context())("kv", "cache")
	if !ok || id != "kv-id" {
		t.Errorf("resolved ref = %q, %v", id, ok)
	}
}

// TestPlanD1DatabaseFailures checks each failed read is a note, not a plan.
func TestPlanD1DatabaseFailures(t *testing.T) {
	t.Parallel()

	denied := providerStatic(providerCFError(http.StatusForbidden, 10000, "Authentication error"))
	migrations := t.TempDir()
	writeShipPlanFile(t, migrations, "0001_a.sql", "SELECT 1;")

	decl := func(dir string) *config.CFD1Resource {
		return &config.CFD1Resource{
			Name: "main", Binding: "", MigrationsDir: dir, LocationHint: "",
			ReadReplication: "", Shared: false, Protect: false,
		}
	}

	_, listDenied := newProviderFakeCF(t, map[string]providerFakeRoute{"GET /accounts/acc123/d1/database": denied})
	_, queryDenied := newProviderFakeCF(t, map[string]providerFakeRoute{
		"GET /accounts/acc123/d1/database":             shipPlanList([]any{map[string]any{"uuid": "db-1", "name": "main"}}),
		"POST /accounts/acc123/d1/database/db-1/query": denied,
	})

	cases := map[string]struct {
		srv  *httptest.Server
		dir  string
		note string
	}{
		"missing dir":  {listDenied, filepath.Join(migrations, "nope"), ""},
		"list denied":  {listDenied, migrations, "could not look the database up"},
		"query denied": {queryDenied, migrations, "could not read the applied migrations"},
	}

	for name, testCase := range cases {
		provider, _ := newDryRunTestProvider(t, testCase.srv)

		entry := provider.planD1Database(t.Context(), decl(testCase.dir))
		if entry.Known || entry.Note == "" || !strings.Contains(entry.Note, testCase.note) {
			t.Errorf("%s: %+v", name, entry)
		}
	}
}

// TestPlanShipReadFailures covers the reads that fail after the ones the
// main tests make: the cron list, a zone's routes, the declared-resource
// plan, the bucket and the R2 client.
func TestPlanShipReadFailures(t *testing.T) {
	t.Parallel()

	denied := providerStatic(providerCFError(http.StatusForbidden, 10000, "Authentication error"))
	_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
		"GET " + shipPlanTestScript + "/schedules": denied,
		"GET /zones":                         shipPlanList([]any{map[string]any{"id": "zone1", "name": "example.com"}}),
		"GET /zones/zone1/workers/routes":    denied,
		"GET /accounts/acc123/r2/buckets/b1": denied,
		"GET /accounts/acc123/r2/buckets/b2": providerStatic(providerCFOK(map[string]any{"name": "b2"})),
	})
	provider, _ := newDryRunTestProvider(t, srv)
	ctx := t.Context()

	cfBlock := new(config.CloudflareConfig)
	cfBlock.Triggers = &config.CFTriggers{Crons: []string{"0 * * * *"}}
	cfBlock.Routes = []config.CFRoute{{Pattern: "example.com/*", Zone: "example.com"}}

	if diff := provider.planCrons(ctx, shipPlanTestWorker, nil); diff.Known || diff.Note != noteNoTriggers {
		t.Errorf("crons without a block = %+v", diff)
	}

	if diff := provider.planCrons(ctx, shipPlanTestWorker, cfBlock); diff.Known {
		t.Errorf("crons = %+v, want unknown", diff)
	}

	if diff := provider.planRoutes(ctx, shipPlanTestWorker, cfBlock); diff.Known {
		t.Errorf("routes = %+v, want unknown", diff)
	}

	cfg := newProviderTestConfig("")
	newProviderTestCloudflareConfig(cfg).Resources = &config.CFResources{
		R2: nil, D1: []config.CFD1Resource{{
			Name: "", Binding: "", MigrationsDir: "", LocationHint: "", ReadReplication: "", Shared: false, Protect: false,
		}},
		KV: nil, Hyperdrive: nil, Queues: nil, Vectorize: nil, AIGateway: nil, SecretsStore: nil,
		DispatchNamespaces: nil, DNS: nil, ZoneSettings: nil,
	}

	provisionInput := &ShipPlanInput{Package: nil, Meta: nil, Secrets: nil, Provision: true}

	if plans := provider.planD1Migrations(ctx, cfg, provisionInput); len(plans) != 0 {
		t.Errorf("a database without a migrations dir was planned: %+v", plans)
	}

	changes, warnings := provider.planShipResources(ctx, cfg, provisionInput)
	if len(changes) != 0 || len(warnings) != 1 || !strings.Contains(warnings[0], "could not plan") {
		t.Errorf("resources = %v, warnings = %v", changes, warnings)
	}

	if note := provider.assetBucketUnreadable(ctx, "b1"); !strings.Contains(note, "could not read the bucket") {
		t.Errorf("bucket denied: %q", note)
	}

	if note := provider.assetBucketUnreadable(ctx, "b2"); note == "" {
		t.Error("a bucket with no R2 credentials was readable")
	}
}

// TestPlanAssetsLocalFailures checks an unreadable local asset makes the
// asset diff unknown, in the versioning step and in the comparison.
func TestPlanAssetsLocalFailures(t *testing.T) {
	t.Parallel()

	_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
		"GET /accounts/acc123/r2/buckets/bucket": providerStatic(providerCFOK(map[string]any{"name": "bucket"})),
	})
	provider, _ := newDryRunTestProvider(t, srv)

	_, client := newProviderFakeR2(t)
	provider.r2s3 = provider.guardR2(client)

	missing := filepath.Join(t.TempDir(), "gone")
	meta := new(nextcore.NextCorePayload)
	meta.OutputMode = nextcore.OutputModeStandalone

	page := new(packaging.PackageResult)
	page.S3Assets = []packaging.S3Asset{{LocalPath: missing, S3Key: "index.html", CacheControl: "", ContentType: ""}}

	if plan := provider.planAssets(t.Context(), "bucket", page, meta); plan.Known || plan.Note == "" {
		t.Errorf("mutable asset missing: %+v", plan)
	}

	chunk := new(packaging.PackageResult)
	chunk.S3Assets = []packaging.S3Asset{{
		LocalPath: missing, S3Key: "_next/static/a.js", CacheControl: "", ContentType: "",
	}}

	if plan := provider.planAssets(t.Context(), "bucket", chunk, nil); plan.Known || plan.Note == "" {
		t.Errorf("immutable asset missing: %+v", plan)
	}
}

// TestReadOnlyTransportEdgeCases covers a failed read, a D1 POST without a
// body and a body that can't be read.
func TestReadOnlyTransportEdgeCases(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusOK)
	}))
	srv.Close()

	guard := newReadOnlyTransport()

	get, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/x", http.NoBody)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}

	if roundTripFails(guard, get) == nil {
		t.Fatal("a read to a closed server succeeded")
	}

	d1URL := srv.URL + "/accounts/a/d1/database/d/query"

	empty, err := http.NewRequestWithContext(t.Context(), http.MethodPost, d1URL, http.NoBody)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}

	empty.Body = nil

	allowed, _, err := readOnlyRequest(empty)
	if allowed || err != nil {
		t.Errorf("D1 POST without a body: allowed=%v err=%v", allowed, err)
	}

	broken, err := http.NewRequestWithContext(t.Context(), http.MethodPost, d1URL, errReader{})
	if err != nil {
		t.Fatalf("build request: %v", err)
	}

	if roundTripFails(guard, broken) == nil {
		t.Error("an unreadable body was not an error")
	}
}

// roundTripFails sends req through guard and returns its error, closing
// the body of any response.
func roundTripFails(guard *readOnlyTransport, req *http.Request) error {
	resp, err := guard.RoundTrip(req)
	if err != nil {
		return err
	}

	err = resp.Body.Close()
	if err != nil {
		return fmt.Errorf("close body: %w", err)
	}

	return nil
}

// TestLiveScriptSizeTruncated checks a script download cut short gives no
// live size rather than a wrong one.
func TestLiveScriptSizeTruncated(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Length", "4096")
		writer.WriteHeader(http.StatusOK)

		_, err := writer.Write([]byte("partial"))
		if err != nil {
			t.Errorf("write: %v", err)
		}
	}))
	t.Cleanup(srv.Close)

	provider, _ := newDryRunTestProvider(t, srv)

	if size, ok := provider.liveScriptSizeKB(t.Context(), shipPlanTestWorker); ok || size != 0 {
		t.Errorf("truncated script = %d KB, %v", size, ok)
	}
}

// TestBuildPlanBundle builds a minimal standalone app into a bundle and
// checks its fingerprint is kept.
func TestBuildPlanBundle(t *testing.T) {
	t.Chdir(t.TempDir())

	writeStandaloneFixture(t, filepath.Join(".next", "standalone"))

	meta := new(nextcore.NextCorePayload)
	meta.AppName = "app"
	meta.DistDir = ".next"
	meta.OutputMode = nextcore.OutputModeStandalone
	meta.NextBuildMetadata.BuildID = "build-1"
	meta.NextBuildMetadata.HasAppRouter = true

	_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{})
	provider, _ := newDryRunTestProvider(t, srv)

	bundle, err := provider.buildPlanBundle(t.Context(), newProviderTestConfig(""), &ShipPlanInput{
		Package: nil, Meta: meta, Secrets: nil, Provision: false,
	})
	if err != nil {
		t.Fatalf("buildPlanBundle: %v", err)
	}

	if bundle.size == 0 || bundle.sum == [32]byte{} {
		t.Errorf("bundle = %+v, want a fingerprint", bundle)
	}
}

// writeStandaloneFixture writes the smallest standalone app the Worker
// bundler accepts: an App Router page and production React packages.
func writeStandaloneFixture(t *testing.T, dir string) {
	t.Helper()

	files := map[string]string{
		"package.json": `{"name":"app","dependencies":{"next":"16.4.6","react":"19.2.0"}}`,
		".next/server/app/page.js": `const React = require("react"); const ReactDOM = require("react-dom");
export default function Page(){ return [React, ReactDOM]; }`,
		"node_modules/react/package.json": `{"name":"react","version":"19.2.0","main":"index.js"}`,
		"node_modules/react/index.js":     `module.exports = require('./cjs/react.production.js');`,
		"node_modules/react/cjs/react.production.js": `'use strict'; exports.use = function(){};
exports.createElement = function(){};`,
		"node_modules/react-dom/package.json":                `{"name":"react-dom","version":"19.2.0","main":"index.js"}`,
		"node_modules/react-dom/index.js":                    `module.exports = require('./cjs/react-dom.production.js');`,
		"node_modules/react-dom/cjs/react-dom.production.js": `'use strict'; exports.version = '19.2.0';`,
		"node_modules/react-dom/cjs/react-dom-server.edge.production.js": `'use strict'; const React = require('react');
exports.renderToReadableStream = function(){ return React; };`,
		"node_modules/react-server-dom-webpack/package.json": `{"name":"react-server-dom-webpack","version":"19.2.9"}`,
		"node_modules/react-server-dom-webpack/cjs/react-server-dom-webpack-server.edge.production.js": `'use strict';
const React = require('react'); exports.renderToReadableStream = function(){ return React; };`,
		"node_modules/react-server-dom-webpack/cjs/react-server-dom-webpack-client.edge.production.js": `'use strict';
const React = require('react'); exports.createFromReadableStream = function(){ return React; };`,
	}

	for name, body := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))

		err := os.MkdirAll(filepath.Dir(path), 0o750)
		if err != nil {
			t.Fatalf("mkdir %s: %v", name, err)
		}

		err = os.WriteFile(path, []byte(body), 0o600)
		if err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
}
