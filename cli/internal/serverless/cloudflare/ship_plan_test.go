package cloudflare

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v3/cli/internal/serverless/core"
	"github.com/aynaash/nextdeploy/v3/internal/packaging"
	"github.com/aynaash/nextdeploy/v3/shared/config"
	"github.com/aynaash/nextdeploy/v3/shared/nextcore"
)

const (
	shipPlanTestWorker = "app-production"
	shipPlanTestScript = "/accounts/acc123/workers/scripts/" + shipPlanTestWorker
)

// shipPlanList is a one-page list response: page 2 and later are empty,
// or the auto-pager asks for the next page forever.
func shipPlanList(items []any) providerFakeRoute {
	return func(req *http.Request, _ []byte) providerFakeReply {
		result := items
		if page := req.URL.Query().Get("page"); page != "" && page != "1" {
			result = []any{}
		}

		reply := providerCFOK(result)
		if envelope, isMap := reply.body.(map[string]any); isMap {
			envelope["result_info"] = map[string]int{
				"page": 1, "per_page": 100, "count": len(result), "total_count": len(items),
			}
		}

		return reply
	}
}

// shipPlanD1Query answers the read-only migration queries: both tracking
// tables exist, _nextdeploy_migrations records 0001_a.sql.
func shipPlanD1Query(_ *http.Request, body []byte) providerFakeReply {
	var query struct {
		SQL string `json:"sql"`
	}

	rows := []any{}

	err := json.Unmarshal(body, &query)

	switch {
	case err != nil:
	case strings.Contains(query.SQL, "sqlite_master") && strings.Contains(query.SQL, "_nextdeploy_migrations"):
		rows = []any{map[string]any{"1": 1}}
	case strings.HasPrefix(query.SQL, "SELECT name FROM _nextdeploy_migrations"):
		rows = []any{map[string]any{"name": "0001_a.sql"}}
	default:
	}

	return providerCFOK([]any{map[string]any{"results": rows, "success": true, "meta": map[string]any{}}})
}

// shipPlanRoutes is the live state the plan is diffed against.
func shipPlanRoutes(bucket string) map[string]providerFakeRoute {
	return map[string]providerFakeRoute{
		"GET " + shipPlanTestScript + "/secrets": shipPlanList([]any{
			map[string]any{"name": "KEEP", "type": "secret_text"},
			map[string]any{"name": "OLD", "type": "secret_text"},
		}),
		"GET " + shipPlanTestScript + "/settings": providerStatic(providerCFOK(map[string]any{
			"bindings": []any{
				map[string]any{"name": "ASSETS", "type": "r2_bucket"},
				map[string]any{"name": "GONE", "type": "kv_namespace"},
				map[string]any{"name": "KEEP", "type": "secret_text"},
			},
		})),
		"GET " + shipPlanTestScript + "/schedules": providerStatic(providerCFOK(map[string]any{
			"schedules": []any{map[string]any{"cron": "0 * * * *"}, map[string]any{"cron": "0 0 * * *"}},
		})),
		"GET " + shipPlanTestScript + "/script-settings": providerStatic(providerCFOK(map[string]any{
			"tags": []string{},
		})),
		"GET " + shipPlanTestScript + "/content/v2": providerStatic(providerFakeReply{
			status: http.StatusOK, body: strings.Repeat("x", 3000),
		}),
		"GET /accounts/acc123/workers/domains": shipPlanList([]any{
			map[string]any{"hostname": "old.example.com", "service": shipPlanTestWorker},
			map[string]any{"hostname": "other.example.com", "service": "other-worker"},
		}),
		"GET /accounts/acc123/r2/buckets/" + bucket: providerStatic(providerCFOK(map[string]any{"name": bucket})),
		"GET /accounts/acc123/d1/database": shipPlanList([]any{
			map[string]any{"uuid": "db-1", "name": "main"},
		}),
		"POST /accounts/acc123/d1/database/db-1/query": shipPlanD1Query,
	}
}

// writeShipPlanFile writes body to dir/name and returns the path.
func writeShipPlanFile(t *testing.T, dir, name, body string) string {
	t.Helper()

	path := filepath.Join(dir, name)

	err := os.WriteFile(path, []byte(body), 0o600)
	if err != nil {
		t.Fatalf("write %s: %v", name, err)
	}

	return path
}

// shipPlanTestConfig declares crons, a custom domain and a D1 database
// with two migrations.
func shipPlanTestConfig(t *testing.T) *config.NextDeployConfig {
	t.Helper()

	migrations := t.TempDir()
	writeShipPlanFile(t, migrations, "0001_a.sql", "CREATE TABLE a (x);")
	writeShipPlanFile(t, migrations, "0002_b.sql", "CREATE TABLE b (x);")

	cfg := newProviderTestConfig("")
	cfBlock := newProviderTestCloudflareConfig(cfg)
	cfBlock.Triggers = &config.CFTriggers{Crons: []string{"0 * * * *", "*/5 * * * *"}}
	cfBlock.CustomDomains = []config.CFCustomDomain{{Hostname: "new.example.com", ZoneID: "zone1", ZoneName: ""}}
	cfBlock.Resources = new(config.CFResources)
	cfBlock.Resources.D1 = []config.CFD1Resource{{
		Name: "main", Binding: "", MigrationsDir: migrations, LocationHint: "",
		ReadReplication: "", Shared: false, Protect: false,
	}}

	return cfg
}

// shipPlanTestInput packages one unchanged chunk and one new page, plus
// the built Worker bundle.
func shipPlanTestInput(t *testing.T, fakeR2 *providerFakeR2, bucket string) (*ShipPlanInput, *workerBundleArtifact) {
	t.Helper()

	dir := t.TempDir()
	chunk := writeShipPlanFile(t, dir, "chunk.js", "console.log(1)")
	page := writeShipPlanFile(t, dir, "index.html", "<html></html>")

	fakeR2.put(bucket+"/_next/static/chunk.js", []byte("console.log(1)"))

	index, err := json.Marshal([]string{"r1", "r2", "r3", "r4", "r5"})
	if err != nil {
		t.Fatalf("encode release index: %v", err)
	}

	fakeR2.put(bucket+"/"+r2ReleasesIndexKey, index)

	pkg := new(packaging.PackageResult)
	pkg.S3Assets = []packaging.S3Asset{
		{LocalPath: chunk, S3Key: "_next/static/chunk.js", CacheControl: "", ContentType: ""},
		{LocalPath: page, S3Key: "index.html", CacheControl: "", ContentType: ""},
	}

	meta := new(nextcore.NextCorePayload)
	meta.OutputMode = nextcore.OutputModeStandalone

	provider := NewCloudflareProvider()

	bundle, err := provider.fingerprintWorkerBundle(writeShipPlanFile(t, dir, "worker.mjs", "export default {}"))
	if err != nil {
		t.Fatalf("fingerprint bundle: %v", err)
	}

	return &ShipPlanInput{
		Package: pkg, Meta: meta, Secrets: map[string]string{"KEEP": "v1", "NEW": "v2"}, Provision: true,
	}, &bundle
}

func assertNameDiff(
	t *testing.T, label string, got *core.NameDiff, added, removed, unchanged []string, action string,
) {
	t.Helper()

	if !got.Known {
		t.Errorf("%s: live state unknown: %s", label, got.Note)
	}

	if !slices.Equal(got.Added, added) || !slices.Equal(got.Removed, removed) ||
		!slices.Equal(got.Unchanged, unchanged) || got.RemovedAction != action {
		t.Errorf("%s = +%v -%v =%v (%s), want +%v -%v =%v (%s)", label,
			got.Added, got.Removed, got.Unchanged, got.RemovedAction, added, removed, unchanged, action)
	}
}

// TestPlanShipDiffsAgainstLiveState plans a ship against a fake account
// and checks each part of the diff, and that only reads were sent.
func TestPlanShipDiffsAgainstLiveState(t *testing.T) {
	t.Parallel()

	cfg := shipPlanTestConfig(t)
	bucket := CloudflareAssetBucketName("app", "")
	fake, srv := newProviderFakeCF(t, shipPlanRoutes(bucket))
	fakeR2, client := newProviderFakeR2(t)
	provider, _ := newDryRunTestProvider(t, srv)
	provider.r2s3 = provider.guardR2(client)

	input, bundle := shipPlanTestInput(t, fakeR2, bucket)
	plan := provider.planShipWith(t.Context(), cfg, input, bundle)

	assertNameDiff(t, "secrets", &plan.Secrets, []string{"NEW"}, []string{"OLD"}, []string{"KEEP"}, core.RemovedKeep)
	assertNameDiff(t, "crons", &plan.Crons,
		[]string{"*/5 * * * *"}, []string{"0 0 * * *"}, []string{"0 * * * *"}, core.RemovedDelete)
	assertNameDiff(t, "domains", &plan.Domains,
		[]string{"new.example.com"}, []string{"old.example.com"}, []string{}, core.RemovedKeep)

	if !slices.Contains(plan.Bindings.Removed, "GONE (kv_namespace)") ||
		!slices.Contains(plan.Bindings.Unchanged, "ASSETS (r2_bucket)") {
		t.Errorf("bindings = %+v, want GONE removed and ASSETS unchanged", plan.Bindings)
	}

	for _, name := range slices.Concat(plan.Bindings.Added, plan.Bindings.Removed, plan.Bindings.Unchanged) {
		if strings.Contains(name, "secret") {
			t.Errorf("a secret is in the binding diff: %s", name)
		}
	}

	if len(plan.D1) != 1 || !slices.Equal(plan.D1[0].Pending, []string{"0002_b.sql"}) {
		t.Errorf("d1 = %+v, want main with 0002_b.sql pending", plan.D1)
	}

	assets := plan.Assets
	if !assets.Known || assets.Total != 2 || assets.UploadCount != 1 || assets.Unchanged != 1 ||
		len(assets.PruneReleases) != 1 || assets.PruneReleases[0] != "r5" {
		t.Errorf("assets = %+v, want 1 upload, 1 unchanged, r5 pruned", assets)
	}

	bundlePlan := plan.Bundle
	if !bundlePlan.Built || !bundlePlan.LiveKnown || bundlePlan.LiveSizeKB == 0 || bundlePlan.Unchanged ||
		bundlePlan.DeployHash == "" {
		t.Errorf("bundle = %+v, want built, live size known, upload needed", bundlePlan)
	}

	if len(plan.RefusedWrites) > 0 {
		t.Errorf("refused writes: %v", plan.RefusedWrites)
	}

	for _, call := range fake.writeCalls() {
		if call != "POST /accounts/acc123/d1/database/db-1/query" {
			t.Errorf("the plan sent a write: %s", call)
		}
	}

	if fakeR2.putCount() != 0 {
		t.Errorf("the plan sent %d PUT(s) to R2", fakeR2.putCount())
	}
}

// TestPlanShipStaleSecretsDeleted checks delete_stale_secrets turns the
// stale secrets into deletions.
func TestPlanShipStaleSecretsDeleted(t *testing.T) {
	t.Parallel()

	cfg := newProviderTestConfig("")
	newProviderTestCloudflareConfig(cfg).DeleteStaleSecrets = true

	_, srv := newProviderFakeCF(t, shipPlanRoutes("bucket"))
	provider, _ := newDryRunTestProvider(t, srv)

	diff := provider.planSecrets(t.Context(), cfg, map[string]string{"KEEP": "v"})
	assertNameDiff(t, "secrets", &diff, []string{}, []string{"OLD"}, []string{"KEEP"}, core.RemovedDelete)

	if !diff.Changes() {
		t.Fatal("a secret ship deletes is not a change")
	}
}

// TestPlanShipNewWorker checks a Worker that doesn't exist yet: every
// secret, binding and cron is added, nothing is unknown.
func TestPlanShipNewWorker(t *testing.T) {
	t.Parallel()

	cfg := newProviderTestConfig("")
	newProviderTestCloudflareConfig(cfg).Triggers = &config.CFTriggers{Crons: []string{"0 * * * *"}}

	_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{})
	provider, _ := newDryRunTestProvider(t, srv)
	ctx := t.Context()

	secrets := provider.planSecrets(ctx, cfg, map[string]string{"A": "1"})
	assertNameDiff(t, "secrets", &secrets, []string{"A"}, []string{}, []string{}, core.RemovedKeep)

	crons := provider.planCrons(ctx, shipPlanTestWorker, providerCloudflareBlock(cfg))
	assertNameDiff(t, "crons", &crons, []string{"0 * * * *"}, []string{}, []string{}, core.RemovedDelete)

	bindings := provider.planBindings(ctx, shipPlanTestWorker, []liveBinding{{Name: "ASSETS", Type: "r2_bucket"}})
	assertNameDiff(t, "bindings", &bindings, []string{"ASSETS (r2_bucket)"}, []string{}, []string{}, core.RemovedDelete)

	if size, ok := provider.liveScriptSizeKB(ctx, shipPlanTestWorker); ok || size != 0 {
		t.Errorf("live size of a missing Worker = %d, %v", size, ok)
	}
}

// TestPlanShipUnreadableLiveState checks a failed read is reported as
// unknown with the reason, never as "nothing changes".
func TestPlanShipUnreadableLiveState(t *testing.T) {
	t.Parallel()

	denied := providerStatic(providerCFError(http.StatusForbidden, 10000, "Authentication error"))
	_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
		"GET " + shipPlanTestScript + "/secrets":   denied,
		"GET " + shipPlanTestScript + "/settings":  denied,
		"GET " + shipPlanTestScript + "/schedules": denied,
		"GET /accounts/acc123/workers/domains":     denied,
	})
	provider, _ := newDryRunTestProvider(t, srv)
	ctx := t.Context()

	cfg := newProviderTestConfig("")
	cfBlock := newProviderTestCloudflareConfig(cfg)
	cfBlock.Triggers = &config.CFTriggers{Crons: []string{"0 * * * *"}}
	cfBlock.CustomDomains = []config.CFCustomDomain{{Hostname: "a.example.com", ZoneID: "z", ZoneName: ""}}

	diffs := map[string]core.NameDiff{
		"secrets":  provider.planSecrets(ctx, cfg, map[string]string{"A": "1"}),
		"bindings": provider.planBindings(ctx, shipPlanTestWorker, []liveBinding{{Name: "X", Type: "kv_namespace"}}),
		"crons":    provider.planCrons(ctx, shipPlanTestWorker, cfBlock),
		"domains":  provider.planDomains(ctx, shipPlanTestWorker, cfg, cfBlock),
	}

	for name, diff := range diffs {
		if diff.Known || diff.Note == "" || len(diff.Added) != 1 {
			t.Errorf("%s = %+v, want unknown with a note and the desired names added", name, diff)
		}
	}

	if missing := provider.planBindings(ctx, shipPlanTestWorker, nil); missing.Known {
		t.Errorf("bindings without upload metadata = %+v, want unknown", missing)
	}
}

// TestPlanShipRoutes checks declared routes against the zone's routes:
// only this Worker's routes count, and each zone is listed once.
func TestPlanShipRoutes(t *testing.T) {
	t.Parallel()

	fake, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
		"GET /zones": shipPlanList([]any{map[string]any{"id": "zone1", "name": "example.com"}}),
		"GET /zones/zone1/workers/routes": shipPlanList([]any{
			map[string]any{"id": "r1", "pattern": "example.com/api/*", "script": shipPlanTestWorker},
			map[string]any{"id": "r2", "pattern": "example.com/old/*", "script": shipPlanTestWorker},
			map[string]any{"id": "r3", "pattern": "example.com/x/*", "script": "other"},
		}),
	})
	provider, _ := newDryRunTestProvider(t, srv)

	cfBlock := new(config.CloudflareConfig)
	cfBlock.Routes = []config.CFRoute{
		{Pattern: "example.com/api/*", Zone: "example.com"},
		{Pattern: "example.com/new/*", Zone: "example.com"},
	}

	diff := provider.planRoutes(t.Context(), shipPlanTestWorker, cfBlock)
	assertNameDiff(t, "routes", &diff,
		[]string{"example.com/new/*"}, []string{"example.com/old/*"}, []string{"example.com/api/*"}, core.RemovedKeep)

	listed := 0

	for _, call := range fake.calls {
		if call == "GET /zones/zone1/workers/routes" {
			listed++
		}
	}

	if listed != 1 {
		t.Errorf("listed zone1's routes %d times, want 1", listed)
	}

	none := provider.planRoutes(t.Context(), shipPlanTestWorker, nil)
	assertNameDiff(t, "no routes", &none, []string{}, []string{}, []string{}, core.RemovedKeep)

	failing := new(config.CloudflareConfig)
	failing.Routes = []config.CFRoute{{Pattern: "missing.test/*", Zone: "missing.test"}}

	_, emptySrv := newProviderFakeCF(t, map[string]providerFakeRoute{})
	noZones, _ := newDryRunTestProvider(t, emptySrv)

	if unknown := noZones.planRoutes(t.Context(), shipPlanTestWorker, failing); unknown.Known {
		t.Errorf("routes in an unknown zone = %+v, want unknown", unknown)
	}
}

// TestPlanShipPreviewEdge checks a preview environment without an edge
// block attaches nothing, and production derives app.domain.name.
func TestPlanShipPreviewEdge(t *testing.T) {
	t.Parallel()

	provider, _ := newProviderTestProvider(t, nil)
	provider.environment = "pr-1"

	cfg := newProviderTestConfig("pr-1")
	cfg.App.Domain.Name = "example.com"

	diff := provider.planDomains(t.Context(), "app-pr-1", cfg, nil)
	if !diff.Known || len(diff.Added) != 0 || diff.Note != noteEdgePreview {
		t.Errorf("preview domains = %+v", diff)
	}

	provider.environment = ""

	hosts := provider.shipCustomDomains(cfg, nil)
	if !slices.Equal(hosts, []string{"example.com", "www.example.com"}) {
		t.Errorf("production hosts = %v", hosts)
	}
}

// TestPlanShipStaticExport checks a static export plans no Worker.
func TestPlanShipStaticExport(t *testing.T) {
	t.Parallel()

	_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{})
	provider, _ := newDryRunTestProvider(t, srv)

	meta := new(nextcore.NextCorePayload)
	meta.OutputMode = nextcore.OutputModeExport

	plan, err := provider.PlanShip(t.Context(), newProviderTestConfig(""), &ShipPlanInput{
		Package: nil, Meta: meta, Secrets: nil, Provision: false,
	})
	if err != nil {
		t.Fatalf("PlanShip: %v", err)
	}

	if plan.Bundle.Built || plan.Bundle.Note != noteStaticExport || plan.Secrets.Note != noteStaticExport {
		t.Errorf("static export plan = %+v", plan)
	}

	if plan.Assets.Known || plan.Assets.Note == "" {
		t.Errorf("assets without a package = %+v", plan.Assets)
	}

	if len(plan.Warnings) != 1 || !strings.Contains(plan.Warnings[0], noteNoProvision) {
		t.Errorf("warnings = %v, want the --no-provision note", plan.Warnings)
	}
}

// TestPlanShipNeedsDryRun checks PlanShip refuses a provider that can write.
func TestPlanShipNeedsDryRun(t *testing.T) {
	t.Parallel()

	provider, _ := newProviderTestProvider(t, nil)

	_, err := provider.PlanShip(t.Context(), newProviderTestConfig(""), &ShipPlanInput{
		Package: nil, Meta: nil, Secrets: nil, Provision: false,
	})
	if err == nil || !strings.Contains(err.Error(), "dry-run provider") {
		t.Fatalf("PlanShip on a writable provider: %v", err)
	}

	if provider.DryRun() || provider.RefusedWrites() != nil {
		t.Fatal("a provider without EnableDryRun reports a dry run")
	}
}

// TestPlanAssetsBucketMissing checks a bucket that doesn't exist yet: every
// asset uploads, and nothing is listed.
func TestPlanAssetsBucketMissing(t *testing.T) {
	t.Parallel()

	_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{})
	provider, _ := newDryRunTestProvider(t, srv)

	fakeR2, _ := newProviderFakeR2(t)
	input, _ := shipPlanTestInput(t, fakeR2, "bucket")

	plan := provider.planAssets(t.Context(), "bucket", input.Package, input.Meta)
	if !plan.Known || plan.UploadCount != 2 || plan.Note != noteBucketCreated {
		t.Errorf("assets = %+v, want every asset uploaded to a new bucket", plan)
	}
}

// TestPlanAssetsParentKeyNotMinted checks a dry run never mints R2
// credentials: the asset diff is unknown, and no write is refused.
func TestPlanAssetsParentKeyNotMinted(t *testing.T) {
	t.Parallel()

	_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
		"GET /accounts/acc123/r2/buckets/bucket": providerStatic(providerCFOK(map[string]any{"name": "bucket"})),
	})
	provider, _ := newDryRunTestProvider(t, srv)
	provider.r2ParentKeyID = "parent"

	fakeR2, _ := newProviderFakeR2(t)
	input, _ := shipPlanTestInput(t, fakeR2, "bucket")

	plan := provider.planAssets(t.Context(), "bucket", input.Package, input.Meta)
	if plan.Known || !strings.Contains(plan.Note, "R2_PARENT_ACCESS_KEY_ID") {
		t.Errorf("assets = %+v, want unknown with the parent-key note", plan)
	}

	if refused := provider.RefusedWrites(); len(refused) > 0 {
		t.Errorf("the plan tried to mint credentials: %v", refused)
	}
}

// TestPlanD1WithoutProvision checks pending migrations of a new database
// and the --no-provision note.
func TestPlanD1WithoutProvision(t *testing.T) {
	t.Parallel()

	_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
		"GET /accounts/acc123/d1/database": shipPlanList([]any{}),
	})
	provider, _ := newDryRunTestProvider(t, srv)

	cfg := shipPlanTestConfig(t)
	plans := provider.planD1Migrations(t.Context(), cfg, &ShipPlanInput{
		Package: nil, Meta: nil, Secrets: nil, Provision: false,
	})

	if len(plans) != 1 || len(plans[0].Pending) != 2 || !strings.Contains(plans[0].Note, noteNoProvision) {
		t.Errorf("d1 = %+v, want both migrations pending with the --no-provision note", plans)
	}

	got := provider.planD1Migrations(t.Context(), newProviderTestConfig(""), &ShipPlanInput{
		Package: nil, Meta: nil, Secrets: nil, Provision: true,
	})
	if len(got) != 0 {
		t.Errorf("d1 without resources = %+v", got)
	}
}

// TestPlanShipResourcesKeepsDeclaredRows checks the resource rows leave out
// cron and custom-domain rows, which the plan diffs itself.
func TestPlanShipResourcesKeepsDeclaredRows(t *testing.T) {
	t.Parallel()

	_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{})
	provider, _ := newDryRunTestProvider(t, srv)

	cfg := newProviderTestConfig("")
	cfBlock := newProviderTestCloudflareConfig(cfg)
	cfBlock.Triggers = &config.CFTriggers{Crons: []string{"0 * * * *"}}
	cfBlock.CustomDomains = []config.CFCustomDomain{{Hostname: "a.example.com", ZoneID: "", ZoneName: ""}}

	changes, _ := provider.planShipResources(t.Context(), cfg, &ShipPlanInput{
		Package: nil, Meta: nil, Secrets: nil, Provision: true,
	})

	for _, change := range changes {
		if change.Kind == planItemKindCron || change.Kind == planItemKindCustomDomain {
			t.Errorf("resource rows include %s %s", change.Kind, change.Name)
		}
	}
}

// TestUnchangedAssetsHashError checks an unreadable local asset fails the
// asset diff instead of counting as unchanged.
func TestUnchangedAssetsHashError(t *testing.T) {
	t.Parallel()

	provider, _ := newProviderTestProvider(t, nil)
	_, client := newProviderFakeR2(t)
	provider.r2s3 = client

	missing := []packaging.S3Asset{{
		LocalPath: filepath.Join(t.TempDir(), "gone.js"), S3Key: "gone.js", CacheControl: "", ContentType: "",
	}}

	_, err := provider.liveAssets().unchangedAssets(t.Context(), "bucket", missing)
	if err == nil {
		t.Fatal("a missing local asset was not an error")
	}
}

// TestScriptBindingsAndRefResolver checks the binding list read from
// upload metadata and the placeholder for a resource ship creates.
func TestScriptBindingsAndRefResolver(t *testing.T) {
	t.Parallel()

	provider, _ := newProviderTestProvider(t, nil)

	id, ok := provider.dryRunRefResolver(t.Context())("kv", "cache")
	if !ok || id != shipPlanPendingRef {
		t.Errorf("unresolved ref = %q, %v", id, ok)
	}

	cfBlock := new(config.CloudflareConfig)

	meta, err := buildScriptMetadata(cfBlock, "bucket", noResolver, map[string]string{"S": "v"})
	if err != nil {
		t.Fatalf("buildScriptMetadata: %v", err)
	}

	bindings := scriptBindings(&meta)
	if !slices.Contains(bindings, liveBinding{Name: "ASSETS", Type: "r2_bucket"}) ||
		!slices.Contains(bindings, liveBinding{Name: "S", Type: "secret_text"}) {
		t.Errorf("bindings = %+v", bindings)
	}

	if labels := nonSecretBindingLabels(bindings); slices.Contains(labels, "S (secret_text)") {
		t.Errorf("secret in non-secret labels: %v", labels)
	}
}
