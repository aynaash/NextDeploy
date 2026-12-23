package cloudflare

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/cloudflare/cloudflare-go/v6/workers"

	"github.com/aynaash/nextdeploy/v3/cli/internal/serverless/core"
	"github.com/aynaash/nextdeploy/v3/shared/config"
)

func providerDeployment(message string, versions ...string) workers.Deployment {
	var deployment workers.Deployment

	deployment.ID = "dep-" + strings.Join(versions, "-")
	deployment.Annotations.WorkersMessage = message

	for _, version := range versions {
		var entry workers.DeploymentVersion

		entry.VersionID = version
		entry.Percentage = providerFullTrafficPercent / float64(len(versions))
		deployment.Versions = append(deployment.Versions, entry)
	}

	return deployment
}

func TestProviderRollbackTargetVersion(t *testing.T) {
	history := []workers.Deployment{
		providerDeployment("commit:ccc333", "v3"),
		providerDeployment("commit:bbb222", "v2"),
		providerDeployment("commit:aaa111", "v1"),
		providerDeployment("commit:eee555"),
	}

	tests := []struct {
		name    string
		opts    core.RollbackOptions
		want    string
		wantErr error
	}{
		{name: "default one step", opts: core.RollbackOptions{Steps: 0, ToCommit: ""}, want: "v2", wantErr: nil},
		{name: "two steps", opts: core.RollbackOptions{Steps: 2, ToCommit: ""}, want: "v1", wantErr: nil},
		{name: "too many steps", opts: core.RollbackOptions{Steps: 5, ToCommit: ""}, want: "", wantErr: errCFNotEnoughHistory},
		{name: "by commit", opts: core.RollbackOptions{Steps: 0, ToCommit: "AAA1"}, want: "v1", wantErr: nil},
		{
			name: "unknown commit", opts: core.RollbackOptions{Steps: 0, ToCommit: "fff"},
			want: "", wantErr: errCFNoDeploymentForCommit,
		},
		{
			name: "commit without versions", opts: core.RollbackOptions{Steps: 0, ToCommit: "eee"},
			want: "", wantErr: errCFRollbackTargetEmpty,
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			got, err := rollbackTargetVersion(history, testCase.opts)
			if !errors.Is(err, testCase.wantErr) || got != testCase.want {
				t.Fatalf("got %q, %v; want %q, %v", got, err, testCase.want, testCase.wantErr)
			}
		})
	}
}

func TestProviderSelectRollbackVersionErrors(t *testing.T) {
	_, err := selectRollbackVersion(nil, 1)
	if !errors.Is(err, errCFNoActiveDeployment) {
		t.Fatalf("err = %v", err)
	}

	_, err = selectRollbackVersion([]workers.Deployment{providerDeployment("", "v1")}, 1)
	if !errors.Is(err, errCFNotEnoughHistory) ||
		err.Error() != "not enough deployment history to roll back 1 step(s): found 0 earlier version(s) "+
			"(versions already rolled back from are skipped)" {
		t.Fatalf("err = %v", err)
	}
}

func TestProviderRolledBackFromVersionsAndCandidates(t *testing.T) {
	history := []workers.Deployment{
		providerDeployment(rollbackDeploymentMessage+"v1", "v1"),
		providerDeployment("", "v2"),
		providerDeployment("", "v1"),
		providerDeployment(rollbackDeploymentMessage + "v0"),
	}

	excluded := rolledBackFromVersions(history)
	if !excluded["v2"] || len(excluded) != 1 {
		t.Fatalf("excluded = %v", excluded)
	}

	candidates := rollbackCandidates(history, "v1", excluded)
	if len(candidates) != 0 {
		t.Fatalf("candidates = %v, want none (v2 was rolled back from, v1 is current)", candidates)
	}
}

func TestProviderPickActiveVersionPrefersHighestShare(t *testing.T) {
	versions := providerDeployment("", "a", "b", "c").Versions
	versions[1].Percentage = 80

	if got := pickActiveVersion(versions); got != "b" {
		t.Fatalf("got %q", got)
	}

	versions[0].Percentage, versions[1].Percentage, versions[2].Percentage = 50, 50, 0
	if got := pickActiveVersion(versions); got != "a" {
		t.Fatalf("tie must keep the first version, got %q", got)
	}
}

func TestProviderRollback(t *testing.T) {
	deploymentsKey := "GET " + providerScriptPath("/deployments")
	newDeploymentKey := "POST " + providerScriptPath("/deployments")
	history := providerStatic(providerCFOK(map[string]any{"deployments": []any{
		map[string]any{"id": "d2", "versions": []any{map[string]any{"version_id": "v2", "percentage": 100}}},
		map[string]any{"id": "d1", "versions": []any{map[string]any{"version_id": "v1", "percentage": 100}}},
	}}))

	t.Run("activates the previous version", func(t *testing.T) {
		routes := providerSettingsRoutes(nil)
		routes[deploymentsKey] = history
		routes[newDeploymentKey] = providerStatic(providerCFOK(map[string]any{"id": "d3"}))

		fake, srv := newProviderFakeCF(t, routes)
		provider, logs := newProviderTestProvider(t, srv)

		err := provider.Rollback(t.Context(), newProviderTestConfig(""), core.RollbackOptions{Steps: 1, ToCommit: ""})
		if err != nil {
			t.Fatal(err)
		}

		body := string(fake.bodyOf(newDeploymentKey))
		if !strings.Contains(body, `"version_id":"v1"`) || !strings.Contains(body, rollbackDeploymentMessage+"v1") ||
			!strings.Contains(body, `"percentage":100`) {
			t.Fatalf("deployment body = %s", body)
		}

		if !strings.Contains(logs.String(), "Rollback complete") {
			t.Fatalf("logs:\n%s", logs.String())
		}
	})

	t.Run("cache purge failure is non-fatal", func(t *testing.T) {
		routes := providerSettingsRoutes(nil)
		routes[deploymentsKey] = history
		routes[newDeploymentKey] = providerStatic(providerCFOK(map[string]any{"id": "d3"}))

		_, srv := newProviderFakeCF(t, routes)
		provider, logs := newProviderTestProvider(t, srv)

		cfg := newProviderTestConfig("")
		cfg.App.Domain.Name = "example.com"

		err := provider.Rollback(t.Context(), cfg, core.RollbackOptions{Steps: 1, ToCommit: ""})
		if err != nil || !strings.Contains(logs.String(), "cache invalidation failed") {
			t.Fatalf("err=%v logs:\n%s", err, logs.String())
		}
	})

	t.Run("activation failure", func(t *testing.T) {
		_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{deploymentsKey: history})
		provider, _ := newProviderTestProvider(t, srv)

		err := provider.Rollback(t.Context(), newProviderTestConfig(""), core.RollbackOptions{Steps: 1, ToCommit: ""})
		if err == nil || !strings.Contains(err.Error(), "failed to activate previous deployment") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("history lookup failure", func(t *testing.T) {
		_, srv := newProviderFakeCF(t, nil)
		provider, _ := newProviderTestProvider(t, srv)

		err := provider.Rollback(t.Context(), newProviderTestConfig(""), core.RollbackOptions{Steps: 1, ToCommit: ""})
		if err == nil || !strings.Contains(err.Error(), "failed to list deployments") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("no target", func(t *testing.T) {
		_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{deploymentsKey: history})
		provider, _ := newProviderTestProvider(t, srv)

		err := provider.Rollback(t.Context(), newProviderTestConfig(""), core.RollbackOptions{Steps: 3, ToCommit: ""})
		if !errors.Is(err, errCFNotEnoughHistory) {
			t.Fatalf("err = %v", err)
		}
	})
}

func providerDestroyRoutes(cfg *config.NextDeployConfig, scriptReply, bucketReply providerFakeReply) map[string]providerFakeRoute {
	probe := NewCloudflareProvider()
	probe.environment = cfg.App.Environment

	return map[string]providerFakeRoute{
		"DELETE /accounts/" + providerTestAccountID + "/workers/scripts/" + probe.getWorkerName(cfg): providerStatic(
			scriptReply),
		"DELETE /accounts/" + providerTestAccountID + "/r2/buckets/" + probe.getBucketName(cfg): providerStatic(
			bucketReply),
	}
}

func TestProviderDestroy(t *testing.T) {
	t.Setenv(cfStateKeyEnv, "")

	okReply := providerCFOK(map[string]any{})
	notFound := providerCFError(http.StatusNotFound, 10007, "not found")
	denied := providerCFError(http.StatusForbidden, 10000, "denied")

	tests := []struct {
		name        string
		environment string
		script      providerFakeReply
		bucket      providerFakeReply
		wantErr     string
		wantLog     string
	}{
		{name: "everything removed", environment: "", script: okReply, bucket: okReply, wantErr: "", wantLog: "resources destroyed"},
		{name: "already gone", environment: "", script: notFound, bucket: notFound, wantErr: "", wantLog: "destroyed"},
		{
			name: "preview skips shared resources", environment: "pr-3", script: okReply, bucket: okReply,
			wantErr: "", wantLog: "Skipping provisioned resource teardown",
		},
		{
			name: "worker delete failure keeps the bucket", environment: "", script: denied, bucket: okReply,
			wantErr: "destroy incomplete", wantLog: "Keeping R2 bucket",
		},
		{
			name: "bucket delete failure", environment: "", script: okReply, bucket: denied,
			wantErr: "r2 bucket nextdeploy-app-production-assets", wantLog: "R2 bucket delete failed",
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			cfg := newProviderTestConfig(testCase.environment)
			_, srv := newProviderFakeCF(t, providerDestroyRoutes(cfg, testCase.script, testCase.bucket))
			_, client := newProviderFakeR2(t)
			provider, logs := newProviderTestProvider(t, srv)
			provider.environment = testCase.environment
			provider.r2s3 = client

			err := provider.Destroy(t.Context(), cfg)

			if testCase.wantErr == "" && err != nil {
				t.Fatalf("err = %v", err)
			}

			if testCase.wantErr != "" && (!errors.Is(err, errCFDestroyIncompleteRun) ||
				!strings.Contains(err.Error(), testCase.wantErr)) {
				t.Fatalf("err = %v, want %q", err, testCase.wantErr)
			}

			if !strings.Contains(logs.String(), testCase.wantLog) {
				t.Fatalf("logs:\n%s", logs.String())
			}
		})
	}
}

func TestProviderDeleteAssetBucket_SweepFailure(t *testing.T) {
	provider, logs := newProviderTestProvider(t, nil) // no R2 credentials: the sweep cannot start.

	problems := provider.deleteAssetBucket(t.Context(), "bucket-x")
	if len(problems) != 1 || problems[0] != "r2 bucket bucket-x (objects remain)" {
		t.Fatalf("problems = %v", problems)
	}

	if !strings.Contains(logs.String(), "R2 sweep failed") {
		t.Fatalf("logs:\n%s", logs.String())
	}
}

func TestProviderApplyDeploymentStatus(t *testing.T) {
	deploymentsKey := "GET " + providerScriptPath("/deployments")

	tests := []struct {
		name        string
		reply       providerFakeReply
		wantStatus  string
		wantVersion string
	}{
		{
			name:        "online",
			reply:       providerDeploymentsReply(map[string]any{"version_id": "v9", "percentage": 100}),
			wantStatus:  resourceStatusOnline,
			wantVersion: "v9",
		},
		{
			name:        "no deployments",
			reply:       providerCFOK(map[string]any{"deployments": []any{}}),
			wantStatus:  resourceStatusUnknown,
			wantVersion: "",
		},
		{
			name:        "script missing",
			reply:       providerCFError(http.StatusNotFound, 10007, "workers.api.error.script_not_found"),
			wantStatus:  resourceStatusNotDeployed,
			wantVersion: "",
		},
		{
			name:        "other error",
			reply:       providerCFError(http.StatusForbidden, 10000, "denied"),
			wantStatus:  resourceStatusUnknown,
			wantVersion: "",
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{deploymentsKey: providerStatic(testCase.reply)})
			provider, _ := newProviderTestProvider(t, srv)
			res := provider.newCloudflareResourceMap(newProviderTestConfig(""), providerTestWorker)

			provider.applyDeploymentStatus(t.Context(), providerTestWorker, &res)

			if res.Status != testCase.wantStatus || res.ActiveVersion != testCase.wantVersion {
				t.Fatalf("status=%q version=%q", res.Status, res.ActiveVersion)
			}
		})
	}
}

func TestProviderApplyCloudflareBlockSummary(t *testing.T) {
	provider, _ := newProviderTestProvider(t, nil)
	res := provider.newCloudflareResourceMap(newProviderTestConfig(""), providerTestWorker)

	applyCloudflareBlockSummary(&res, nil)

	if res.Bindings != nil || res.CustomDomain != "" {
		t.Fatalf("nil block changed the map: %+v", res)
	}

	cfBlock := new(config.CloudflareConfig)
	cfBlock.CustomDomains = []config.CFCustomDomain{{Hostname: "app.example.com", ZoneID: "", ZoneName: ""}}
	cfBlock.Placement = &config.CFPlacement{Mode: "smart"}

	applyCloudflareBlockSummary(&res, cfBlock)

	if res.CustomDomain != "app.example.com" || res.PlacementMode != "smart" || len(res.Bindings) != 1 {
		t.Fatalf("summary = %+v", res)
	}
}

func TestProviderGetResourceMap(t *testing.T) {
	_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
		"GET " + providerScriptPath("/deployments"): providerStatic(
			providerDeploymentsReply(map[string]any{"version_id": "v1", "percentage": 100})),
	})
	provider, _ := newProviderTestProvider(t, srv)
	provider.workersSubdomain = "team"
	provider.bundleSizeKB = 42

	cfg := newProviderTestConfig("")
	cfg.App.Domain.Name = "example.com"

	res, err := provider.GetResourceMap(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}

	if res.Provider != "cloudflare" || res.WorkerName != providerTestWorker || res.Status != resourceStatusOnline ||
		res.WorkerURL != "https://app-production.team.workers.dev" || res.BundleSizeKB != 42 ||
		res.CustomDomain != "example.com" || res.S3BucketName != "nextdeploy-app-production-assets" ||
		res.ProvisionedResources != nil {
		t.Fatalf("resource map = %+v", res)
	}
}

// A switched-off workers.dev address answers nothing, so reports must not
// print it.
func TestProviderGetResourceMap_OmitsDisabledWorkersDevURL(t *testing.T) {
	const url = "https://app-production.team.workers.dev"

	for enabled, want := range map[bool]string{true: url, false: ""} {
		_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
			"GET " + providerScriptPath("/subdomain"): providerStatic(providerCFOK(map[string]any{"enabled": enabled})),
		})
		provider, _ := newProviderTestProvider(t, srv)
		provider.workersSubdomain = "team"

		res, err := provider.GetResourceMap(t.Context(), newProviderTestConfig(""))
		if err != nil {
			t.Fatal(err)
		}

		if res.WorkerURL != want {
			t.Errorf("workers.dev enabled=%v: WorkerURL = %q, want %q", enabled, res.WorkerURL, want)
		}
	}
}

// R2 keeps only the latest r2ReleasesRetained builds, so a rollback to a
// version whose build was pruned would serve pages from deleted objects.
func TestProviderRollback_RefusesPrunedAssets(t *testing.T) {
	deploymentsKey := "GET " + providerScriptPath("/deployments")
	newDeploymentKey := "POST " + providerScriptPath("/deployments")
	history := providerStatic(providerCFOK(map[string]any{"deployments": []any{
		map[string]any{
			"id": "d2", "versions": []any{map[string]any{"version_id": "v2", "percentage": 100}},
			"annotations": map[string]any{"workers/message": "commit:bbb222 assets:2222222222222222"},
		},
		map[string]any{
			"id": "d1", "versions": []any{map[string]any{"version_id": "v1", "percentage": 100}},
			"annotations": map[string]any{"workers/message": "commit:aaa111 assets:1111111111111111"},
		},
	}}))

	routes := providerSettingsRoutes(nil)
	routes[deploymentsKey] = history
	routes[newDeploymentKey] = providerStatic(providerCFOK(map[string]any{"id": "d3"}))

	fakeCF, srv := newProviderFakeCF(t, routes)
	provider, _ := newProviderTestProvider(t, srv)

	fakeR2, client := newProviderFakeR2(t)
	provider.r2s3 = client

	cfg := newProviderTestConfig("")
	bucket := provider.getBucketName(cfg)
	fakeR2.put(bucket+"/"+r2ReleasesIndexKey, []byte(`["`+strings.Repeat("2", 64)+`"]`))

	err := provider.Rollback(t.Context(), cfg, core.RollbackOptions{Steps: 1, ToCommit: ""})
	if !errors.Is(err, errCFRollbackAssetsPruned) {
		t.Fatalf("err = %v, want errCFRollbackAssetsPruned", err)
	}

	if body := fakeCF.bodyOf(newDeploymentKey); len(body) != 0 {
		t.Fatalf("a pruned version must not be activated; deployment body = %s", body)
	}

	fakeR2.put(bucket+"/"+r2ReleasesIndexKey,
		[]byte(`["`+strings.Repeat("2", 64)+`","`+strings.Repeat("1", 64)+`"]`))

	err = provider.Rollback(t.Context(), cfg, core.RollbackOptions{Steps: 1, ToCommit: ""})
	if err != nil {
		t.Fatalf("retained assets: %v", err)
	}
}

func TestParseDeployMessage(t *testing.T) {
	cases := []struct{ msg, commit, assets string }{
		{"commit:ABC123", "abc123", ""},
		{"commit:abc123 assets:0123456789abcdef", "abc123", "0123456789abcdef"},
		{"assets:0123456789abcdef", "", "0123456789abcdef"},
		{rollbackDeploymentMessage + "v1", "", ""},
		{"", "", ""},
	}
	for _, testCase := range cases {
		commit, assets := parseDeployMessage(testCase.msg)
		if commit != testCase.commit || assets != testCase.assets {
			t.Errorf("parseDeployMessage(%q) = %q, %q; want %q, %q",
				testCase.msg, commit, assets, testCase.commit, testCase.assets)
		}
	}
}
