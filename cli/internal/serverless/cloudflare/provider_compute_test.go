package cloudflare

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cloudflare/cloudflare-go/v6/workers"

	"github.com/aynaash/nextdeploy/v3/internal/packaging"
	"github.com/aynaash/nextdeploy/v3/shared/config"
	"github.com/aynaash/nextdeploy/v3/shared/nextcore"
)

const providerTestWorker = "app-production"

func providerScriptPath(suffix string) string {
	return "/accounts/" + providerTestAccountID + "/workers/scripts/" + providerTestWorker + suffix
}

func providerDeploymentsReply(versions ...map[string]any) providerFakeReply {
	return providerCFOK(map[string]any{"deployments": []any{map[string]any{
		"id": "dep-1", "created_on": "2026-01-02T03:04:05Z", "versions": versions, "annotations": map[string]any{},
	}}})
}

// providerWriteBundle writes a fake worker bundle into a temp dir.
func providerWriteBundle(t *testing.T, body string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "worker.mjs")

	err := os.WriteFile(path, []byte(body), 0o600)
	if err != nil {
		t.Fatalf("write bundle: %v", err)
	}

	return path
}

func providerTestBundle(t *testing.T, body string) *workerBundleArtifact {
	t.Helper()

	path := providerWriteBundle(t, body)

	return &workerBundleArtifact{path: path, sum: sha256.Sum256([]byte(body)), size: int64(len(body)), wasmPaths: nil}
}

func TestProviderSkipComputeForStaticExport(t *testing.T) {
	provider, logs := newProviderTestProvider(t, nil)
	provider.pendingSecrets = map[string]string{"API_KEY": "x"}

	meta := new(nextcore.NextCorePayload)
	meta.OutputMode = nextcore.OutputModeExport

	err := provider.DeployCompute(t.Context(), nil, newProviderTestConfig(""), meta)
	if err != nil || provider.pendingSecrets != nil {
		t.Fatalf("err=%v pending=%v", err, provider.pendingSecrets)
	}

	if !strings.Contains(logs.String(), "1 staged secret(s) will NOT be deployed") ||
		!strings.Contains(logs.String(), "skipping Worker deploy") {
		t.Fatalf("logs:\n%s", logs.String())
	}
}

func TestProviderDeployCompute_EarlyFailures(t *testing.T) {
	t.Run("standalone tarball cannot be extracted", func(t *testing.T) {
		t.Setenv("TMPDIR", t.TempDir())

		provider, _ := newProviderTestProvider(t, nil)
		pkg := new(packaging.PackageResult)
		pkg.StandaloneTarPath = filepath.Join(t.TempDir(), "missing.tar.gz")

		err := provider.DeployCompute(t.Context(), pkg, newProviderTestConfig(""), nil)
		if err == nil || !strings.Contains(err.Error(), "extract") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("bundle build failure", func(t *testing.T) {
		provider, _ := newProviderTestProvider(t, nil)

		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		err := provider.DeployCompute(ctx, nil, newProviderTestConfig(""), nil)
		if err == nil || !strings.Contains(err.Error(), "worker bundle build failed") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestProviderFingerprintWorkerBundle(t *testing.T) {
	provider, _ := newProviderTestProvider(t, nil)
	path := providerWriteBundle(t, "export default {}")

	bundle, err := provider.fingerprintWorkerBundle(path)
	if err != nil {
		t.Fatal(err)
	}

	if bundle.path != path || bundle.size != int64(len("export default {}")) ||
		bundle.sum != sha256.Sum256([]byte("export default {}")) || provider.bundleSizeKB != 1 {
		t.Fatalf("bundle = %+v, sizeKB = %d", bundle, provider.bundleSizeKB)
	}

	_, err = provider.fingerprintWorkerBundle(filepath.Join(t.TempDir(), "missing.mjs"))
	if err == nil || !strings.Contains(err.Error(), "failed to fingerprint worker bundle") {
		t.Fatalf("err = %v", err)
	}
}

func TestProviderCompanionWasmPaths(t *testing.T) {
	dir := t.TempDir()
	bundlePath := filepath.Join(dir, "worker.mjs")

	for _, name := range []string{"worker.mjs", "a.wasm", "B.WASM", "notes.txt"} {
		err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}

	if got := companionWasmPaths(nil, bundlePath); got != nil {
		t.Fatalf("no cloudflare block: got %v", got)
	}

	cfBlock := new(config.CloudflareConfig)
	if got := companionWasmPaths(cfBlock, bundlePath); got != nil {
		t.Fatalf("no bundle block: got %v", got)
	}

	cfBlock.Bundle = new(config.CFBundleConfig)
	cfBlock.Bundle.WasmModules = true

	got := companionWasmPaths(cfBlock, bundlePath)
	if len(got) != 2 || !slices.Contains(got, filepath.Join(dir, "a.wasm")) {
		t.Fatalf("got %v", got)
	}
}

func TestProviderGuardAgainstSecretWipe(t *testing.T) {
	secretsKey := "GET " + providerScriptPath("/secrets")
	liveSecrets := providerStatic(providerCFOK([]any{map[string]any{"name": "DB_URL", "type": "secret_text"}}))

	t.Run("allow_secret_wipe skips the lookup", func(t *testing.T) {
		fake, srv := newProviderFakeCF(t, nil)
		provider, _ := newProviderTestProvider(t, srv)
		cfBlock := new(config.CloudflareConfig)
		cfBlock.AllowSecretWipe = true

		err := provider.guardAgainstSecretWipe(t.Context(), "app", cfBlock)
		if err != nil || fake.called(secretsKey) {
			t.Fatalf("err=%v", err)
		}
	})

	t.Run("a Worker that does not exist yet proceeds", func(t *testing.T) {
		_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
			secretsKey: providerStatic(providerCFError(http.StatusNotFound, 10007, "workers.api.error.script_not_found")),
		})
		provider, _ := newProviderTestProvider(t, srv)

		err := provider.guardAgainstSecretWipe(t.Context(), "app", nil)
		if err != nil {
			t.Fatalf("err = %v", err)
		}
	})

	for _, status := range []int{http.StatusInternalServerError, http.StatusForbidden} {
		t.Run(fmt.Sprintf("list failure %d is refused", status), func(t *testing.T) {
			_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
				secretsKey: providerStatic(providerCFError(status, 10000, "boom")),
			})
			provider, _ := newProviderTestProvider(t, srv)
			provider.pendingSecrets = map[string]string{"DB_URL": "postgres://"}

			err := provider.guardAgainstSecretWipe(t.Context(), "app", nil)
			if !errors.Is(err, errCFSecretGuardUnavailable) {
				t.Fatalf("err = %v, want errCFSecretGuardUnavailable", err)
			}
		})
	}

	t.Run("dropping a live secret is refused", func(t *testing.T) {
		_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{secretsKey: liveSecrets})
		provider, _ := newProviderTestProvider(t, srv)

		err := provider.guardAgainstSecretWipe(t.Context(), "app", nil)
		if !errors.Is(err, errCFSecretWipeRefused) || !strings.Contains(err.Error(), "DB_URL: not in this deploy") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("keeping every live secret passes", func(t *testing.T) {
		_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{secretsKey: liveSecrets})
		provider, _ := newProviderTestProvider(t, srv)
		provider.pendingSecrets = map[string]string{"DB_URL": "postgres://"}

		err := provider.guardAgainstSecretWipe(t.Context(), "app", nil)
		if err != nil {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestProviderRefuseSecretWipeMessage(t *testing.T) {
	err := refuseSecretWipe(map[string]string{}, map[string]string{"B": "", "A": ""})
	if !errors.Is(err, errCFSecretWipeRefused) {
		t.Fatalf("err = %v", err)
	}

	msg := err.Error()
	for _, want := range []string{
		"2 live secret(s) are missing",
		"A, B: not in this deploy's secrets",
		"serverless.cloudflare.allow_secret_wipe: true",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("message lacks %q:\n%s", want, msg)
		}
	}

	if strings.Contains(msg, "include:") {
		t.Errorf("no key was held back by a default exclude, so no include line:\n%s", msg)
	}
}

// A live secret held back only by the default deploy-credential exclude gets
// the exact include line, before the wipe override.
func TestProviderRefuseSecretWipe_SuggestsIncludeFirst(t *testing.T) {
	err := refuseSecretWipe(map[string]string{"AUTH_SECRET": "x"}, map[string]string{
		"AUTH_SECRET": "", "CLOUDFLARE_API_TOKEN": "", "GITHUB_TOKEN": "", "OLD_FLAG": "",
	})
	if !errors.Is(err, errCFSecretWipeRefused) {
		t.Fatalf("err = %v", err)
	}

	msg := err.Error()

	include := strings.Index(msg, "include: [CLOUDFLARE_API_TOKEN, GITHUB_TOKEN]")
	wipe := strings.Index(msg, "allow_secret_wipe")

	if include < 0 || wipe < include {
		t.Errorf("want the include line, then the wipe override:\n%s", msg)
	}

	if !strings.Contains(msg, "OLD_FLAG: not in this deploy's secrets") || strings.Contains(msg, "AUTH_SECRET") {
		t.Errorf("want OLD_FLAG reported as gone and AUTH_SECRET not mentioned:\n%s", msg)
	}
}

func TestProviderPrepareScriptMetadata(t *testing.T) {
	provider, logs := newProviderTestProvider(t, nil)
	provider.assetsCompletionJWT = "jwt-1"
	provider.pendingSecrets = map[string]string{"TOKEN": "v"}

	sum := sha256.Sum256([]byte("bundle"))

	meta := new(nextcore.NextCorePayload)
	meta.GitCommit = "abc123"

	scriptMeta, hash, err := provider.prepareScriptMetadata(t.Context(), nil, "bucket", sum, meta)
	if err != nil {
		t.Fatal(err)
	}

	if provider.assetsCompletionJWT != "" || !scriptMeta.Assets.Present {
		t.Fatal("assets JWT must be folded into the metadata and consumed")
	}

	if scriptMeta.Annotations.Value.WorkersMessage.Value != "commit:abc123" {
		t.Fatalf("annotations = %+v", scriptMeta.Annotations.Value)
	}

	if !strings.Contains(logs.String(), "Folding 1 secret_text bindings") {
		t.Fatalf("logs:\n%s", logs.String())
	}

	// The commit annotation is added after hashing: the same build from a
	// different commit must produce the same deploy hash.
	provider.assetsCompletionJWT = "jwt-1"
	meta.GitCommit = "def456"

	_, hashOtherCommit, err := provider.prepareScriptMetadata(t.Context(), nil, "bucket", sum, meta)
	if err != nil || hashOtherCommit != hash {
		t.Fatalf("hash changed with commit: %q vs %q (%v)", hash, hashOtherCommit, err)
	}
}

func TestProviderAnnotateScriptCommitWithoutCommit(t *testing.T) {
	var scriptMeta workers.ScriptUpdateParamsMetadata

	annotateScriptCommit(&scriptMeta, nil)
	annotateScriptCommit(&scriptMeta, new(nextcore.NextCorePayload))

	if scriptMeta.Annotations.Present {
		t.Fatal("no commit: annotations must stay unset")
	}
}

func providerSettingsRoutes(tags []string) map[string]providerFakeRoute {
	return map[string]providerFakeRoute{
		"GET " + providerScriptPath("/script-settings"):   providerStatic(providerCFOK(map[string]any{"tags": tags})),
		"PATCH " + providerScriptPath("/script-settings"): providerStatic(providerCFOK(map[string]any{"tags": tags})),
	}
}

func TestProviderRolloutWorker_SkipsUnchangedHash(t *testing.T) {
	hash := "h1" + strings.Repeat("0", deployHashLogPrefixLen)
	routes := providerSettingsRoutes([]string{deployHashTagPrefix + hash})
	routes["GET "+providerScriptPath("/deployments")] = providerStatic(
		providerDeploymentsReply(map[string]any{"version_id": "v1", "percentage": 100}))

	fake, srv := newProviderFakeCF(t, routes)
	provider, _ := newProviderTestProvider(t, srv)
	provider.pendingSecrets = map[string]string{"A": "b"}

	var scriptMeta workers.ScriptUpdateParamsMetadata

	err := provider.rolloutWorker(t.Context(), providerTestWorker, providerTestBundle(t, "x"), &scriptMeta, hash)
	if err != nil || fake.called("PUT "+providerScriptPath("")) || provider.pendingSecrets != nil {
		t.Fatalf("err=%v uploaded=%v pending=%v", err, fake.called("PUT "+providerScriptPath("")), provider.pendingSecrets)
	}
}

func TestProviderRolloutWorker_FullUploadAndTag(t *testing.T) {
	routes := providerSettingsRoutes([]string{"user-tag"})
	routes["PUT "+providerScriptPath("")] = providerStatic(providerCFOK(map[string]any{"id": providerTestWorker}))

	fake, srv := newProviderFakeCF(t, routes)
	provider, logs := newProviderTestProvider(t, srv)
	provider.pendingSecrets = map[string]string{"A": "b"}

	var scriptMeta workers.ScriptUpdateParamsMetadata

	hash := strings.Repeat("a", 64)

	err := provider.rolloutWorker(t.Context(), providerTestWorker, providerTestBundle(t, "x"), &scriptMeta, hash)
	if err != nil {
		t.Fatal(err)
	}

	if !fake.called("PUT "+providerScriptPath("")) || provider.pendingSecrets != nil {
		t.Fatalf("upload not made or secrets kept; logs:\n%s", logs.String())
	}

	tagged := string(fake.bodyOf("PATCH " + providerScriptPath("/script-settings")))
	if !strings.Contains(tagged, "user-tag") || !strings.Contains(tagged, deployHashTagPrefix+hash) {
		t.Fatalf("tag body = %s", tagged)
	}
}

func TestProviderRolloutWorker_UploadFailures(t *testing.T) {
	t.Run("upload rejected", func(t *testing.T) {
		_, srv := newProviderFakeCF(t, nil)
		provider, _ := newProviderTestProvider(t, srv)

		var scriptMeta workers.ScriptUpdateParamsMetadata

		err := provider.rolloutWorker(t.Context(), providerTestWorker, providerTestBundle(t, "x"), &scriptMeta, "h")
		if err == nil || !strings.Contains(err.Error(), "worker upload failed") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("tag failure is non-fatal", func(t *testing.T) {
		_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
			"PUT " + providerScriptPath(""): providerStatic(providerCFOK(map[string]any{"id": providerTestWorker})),
		})
		provider, logs := newProviderTestProvider(t, srv)

		var scriptMeta workers.ScriptUpdateParamsMetadata

		err := provider.rolloutWorker(t.Context(), providerTestWorker, providerTestBundle(t, "x"), &scriptMeta, "h")
		if err != nil || !strings.Contains(logs.String(), "Failed to stamp deploy-hash tag") {
			t.Fatalf("err=%v logs:\n%s", err, logs.String())
		}
	})

	t.Run("missing bundle", func(t *testing.T) {
		_, srv := newProviderFakeCF(t, nil)
		provider, _ := newProviderTestProvider(t, srv)
		bundle := providerTestBundle(t, "x")
		bundle.path = filepath.Join(t.TempDir(), "gone.mjs")

		var scriptMeta workers.ScriptUpdateParamsMetadata

		err := provider.rolloutWorker(t.Context(), providerTestWorker, bundle, &scriptMeta, "h")
		if err == nil || !strings.Contains(err.Error(), "failed to open worker bundle") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestProviderRolloutWorker_Canary(t *testing.T) {
	t.Run("no live deployment falls back to a full upload", func(t *testing.T) {
		routes := providerSettingsRoutes(nil)
		routes["PUT "+providerScriptPath("")] = providerStatic(providerCFOK(map[string]any{"id": providerTestWorker}))

		fake, srv := newProviderFakeCF(t, routes)
		provider, _ := newProviderTestProvider(t, srv)
		provider.canaryPercent = 10

		var scriptMeta workers.ScriptUpdateParamsMetadata

		err := provider.rolloutWorker(t.Context(), providerTestWorker, providerTestBundle(t, "x"), &scriptMeta, "h")
		if err != nil || !fake.called("PUT "+providerScriptPath("")) {
			t.Fatalf("err=%v", err)
		}
	})

	t.Run("deployment lookup failure aborts", func(t *testing.T) {
		fake, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
			"GET " + providerScriptPath("/deployments"): providerStatic(
				providerCFError(http.StatusInternalServerError, 10000, "boom")),
		})
		provider, _ := newProviderTestProvider(t, srv)
		provider.canaryPercent = 10

		var scriptMeta workers.ScriptUpdateParamsMetadata

		err := provider.rolloutWorker(t.Context(), providerTestWorker, providerTestBundle(t, "x"), &scriptMeta, "h")
		if err == nil || fake.called("PUT "+providerScriptPath("")) {
			t.Fatalf("err=%v", err)
		}
	})
}

func TestProviderUploadWorkerScript_WithWasm(t *testing.T) {
	_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
		"PUT " + providerScriptPath(""): providerStatic(providerCFOK(map[string]any{"id": providerTestWorker})),
	})
	provider, _ := newProviderTestProvider(t, srv)

	bundle := providerTestBundle(t, "export default {}")
	wasmPath := filepath.Join(filepath.Dir(bundle.path), "mod.wasm")

	err := os.WriteFile(wasmPath, []byte("\x00asm"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	bundle.wasmPaths = []string{wasmPath}

	var scriptMeta workers.ScriptUpdateParamsMetadata

	err = provider.uploadWorkerScript(t.Context(), providerTestWorker, bundle, &scriptMeta)
	if err != nil {
		t.Fatal(err)
	}

	bundle.wasmPaths = []string{wasmPath, filepath.Join(t.TempDir(), "missing.wasm")}

	err = provider.uploadWorkerScript(t.Context(), providerTestWorker, bundle, &scriptMeta)
	if err == nil || !strings.Contains(err.Error(), "open companion wasm module") {
		t.Fatalf("err = %v", err)
	}
}

func TestProviderCloseCompanionWasmFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.wasm")

	err := os.WriteFile(path, []byte("x"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	files, err := openCompanionWasmFiles([]string{path})
	if err != nil {
		t.Fatal(err)
	}

	err = closeCompanionWasmFiles(files)
	if err != nil {
		t.Fatalf("first close: %v", err)
	}

	err = closeCompanionWasmFiles(files)
	if err == nil || !strings.Contains(err.Error(), "close "+path) {
		t.Fatalf("second close must report the failure, got %v", err)
	}
}

func TestProviderFinishComputeDeploy(t *testing.T) {
	t.Run("nothing configured only enables workers.dev", func(t *testing.T) {
		subdomainKey := "POST " + providerScriptPath("/subdomain")
		fake, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
			subdomainKey: providerStatic(providerCFOK(map[string]any{"enabled": true})),
		})
		provider, _ := newProviderTestProvider(t, srv)

		err := provider.finishComputeDeploy(t.Context(), providerTestWorker, newProviderTestConfig(""), nil)
		if err != nil || !provider.consumersWired || len(fake.calls) != 1 || fake.calls[0] != subdomainKey {
			t.Fatalf("err=%v wired=%v calls=%v", err, provider.consumersWired, fake.calls)
		}
	})

	t.Run("trigger failure stops the deploy", func(t *testing.T) {
		_, srv := newProviderFakeCF(t, nil)
		provider, _ := newProviderTestProvider(t, srv)
		cfBlock := new(config.CloudflareConfig)
		cfBlock.Triggers = &config.CFTriggers{Crons: []string{"*/5 * * * *"}}

		err := provider.finishComputeDeploy(t.Context(), providerTestWorker, newProviderTestConfig(""), cfBlock)
		if err == nil || !strings.Contains(err.Error(), "apply cron triggers") || provider.consumersWired {
			t.Fatalf("err=%v wired=%v", err, provider.consumersWired)
		}
	})

	t.Run("queue consumer failure stops the deploy", func(t *testing.T) {
		_, srv := newProviderFakeCF(t, nil)
		provider, _ := newProviderTestProvider(t, srv)
		cfBlock := new(config.CloudflareConfig)
		cfBlock.Bindings = new(config.CFBindings)
		cfBlock.Bindings.Queues = &config.CFQueueBindings{
			Producers: nil,
			Consumers: []config.CFQueueConsumer{{
				Queue: "jobs", MaxRetries: 0, MaxBatchSize: 0, MaxBatchTimeout: 0,
				MaxConcurrency: 0, RetryDelay: 0, DeadLetterQueue: "",
			}},
		}

		err := provider.finishComputeDeploy(t.Context(), providerTestWorker, newProviderTestConfig(""), cfBlock)
		if err == nil || !strings.Contains(err.Error(), `wire queue consumer for "jobs"`) {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestProviderApplyCronTriggers(t *testing.T) {
	schedulesKey := "PUT " + providerScriptPath("/schedules")

	tests := []struct {
		name    string
		crons   []string
		reply   providerFakeReply
		wantLog string
		wantErr string
	}{
		{
			name: "applies crons", crons: []string{"0 * * * *"},
			reply: providerCFOK(map[string]any{"schedules": []any{}}), wantLog: "Applied 1 cron trigger(s)", wantErr: "",
		},
		{
			name: "empty list clears", crons: nil,
			reply: providerCFOK(map[string]any{"schedules": []any{}}), wantLog: "Cleared cron triggers", wantErr: "",
		},
		{
			name: "api failure", crons: []string{"bad"},
			reply: providerCFError(http.StatusBadRequest, 10100, "invalid cron"), wantLog: "", wantErr: "update schedules",
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{schedulesKey: providerStatic(testCase.reply)})
			provider, logs := newProviderTestProvider(t, srv)

			cfBlock := new(config.CloudflareConfig)
			cfBlock.Triggers = &config.CFTriggers{Crons: testCase.crons}

			err := provider.applyWorkerTriggers(t.Context(), providerTestWorker, cfBlock)
			if testCase.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), testCase.wantErr) {
					t.Fatalf("err = %v", err)
				}

				return
			}

			if err != nil || !strings.Contains(logs.String(), testCase.wantLog) {
				t.Fatalf("err=%v logs:\n%s", err, logs.String())
			}
		})
	}
}

func TestProviderFindDeploymentByCommitErrors(t *testing.T) {
	_, err := findDeploymentByCommit(nil, "  ")
	if !errors.Is(err, errCFCommitPrefixRequired) {
		t.Fatalf("err = %v", err)
	}

	_, err = findDeploymentByCommit(nil, "abc")
	if !errors.Is(err, errCFNoDeploymentForCommit) || err.Error() != `no Cloudflare Worker deployment found for commit "abc"` {
		t.Fatalf("err = %v", err)
	}
}

func TestProviderSetAndUnsetSecret(t *testing.T) {
	putKey := "PUT " + providerScriptPath("/secrets")
	deleteKey := "DELETE " + providerScriptPath("/secrets/API_KEY")

	_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
		putKey:    providerStatic(providerCFOK(map[string]any{"name": "API_KEY", "type": "secret_text"})),
		deleteKey: providerStatic(providerCFOK(map[string]any{})),
	})
	provider, _ := newProviderTestProvider(t, srv)

	err := provider.SetSecret(t.Context(), "app", "API_KEY", "v")
	if err != nil {
		t.Fatalf("SetSecret: %v", err)
	}

	err = provider.UnsetSecret(t.Context(), "app", "API_KEY")
	if err != nil {
		t.Fatalf("UnsetSecret: %v", err)
	}

	_, failing := newProviderFakeCF(t, nil)
	provider, _ = newProviderTestProvider(t, failing)

	err = provider.SetSecret(t.Context(), "app", "API_KEY", "v")
	if err == nil || !strings.Contains(err.Error(), "put secret API_KEY") {
		t.Fatalf("SetSecret err = %v", err)
	}

	err = provider.UnsetSecret(t.Context(), "app", "API_KEY")
	if err == nil || !strings.Contains(err.Error(), "delete secret API_KEY") {
		t.Fatalf("UnsetSecret err = %v", err)
	}
}

func TestProviderReconcileWorkerSubdomain(t *testing.T) {
	subdomainKey := "POST " + providerScriptPath("/subdomain")
	disabled, previews := false, true

	// Regression: a Worker created through the API starts with workers.dev
	// off, so leaving workers_dev unset must still switch the route on.
	t.Run("unset flags enable workers.dev", func(t *testing.T) {
		for name, cfBlock := range map[string]*config.CloudflareConfig{
			"nil block":   nil,
			"empty block": new(config.CloudflareConfig),
		} {
			t.Run(name, func(t *testing.T) {
				fake, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
					subdomainKey: providerStatic(providerCFOK(map[string]any{"enabled": true})),
				})
				provider, logs := newProviderTestProvider(t, srv)

				provider.reconcileWorkerSubdomain(t.Context(), providerTestWorker, cfBlock)

				body := string(fake.bodyOf(subdomainKey))
				if !strings.Contains(body, `"enabled":true`) || strings.Contains(body, "previews_enabled") ||
					!strings.Contains(logs.String(), "workers_dev=true") {
					t.Fatalf("body=%s logs:\n%s", body, logs.String())
				}
			})
		}
	})

	t.Run("explicit flags are sent", func(t *testing.T) {
		fake, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
			subdomainKey: providerStatic(providerCFOK(map[string]any{"enabled": false, "previews_enabled": true})),
		})
		provider, logs := newProviderTestProvider(t, srv)
		cfBlock := new(config.CloudflareConfig)
		cfBlock.WorkersDev = &disabled
		cfBlock.PreviewURLs = &previews

		provider.reconcileWorkerSubdomain(t.Context(), providerTestWorker, cfBlock)

		body := string(fake.bodyOf(subdomainKey))
		if !strings.Contains(body, `"enabled":false`) || !strings.Contains(body, `"previews_enabled":true`) ||
			!strings.Contains(logs.String(), "workers_dev=false") {
			t.Fatalf("body=%s logs:\n%s", body, logs.String())
		}
	})

	t.Run("failure is a warning", func(t *testing.T) {
		_, srv := newProviderFakeCF(t, nil)
		provider, logs := newProviderTestProvider(t, srv)
		cfBlock := new(config.CloudflareConfig)
		cfBlock.PreviewURLs = &previews

		provider.reconcileWorkerSubdomain(t.Context(), providerTestWorker, cfBlock)

		if !strings.Contains(logs.String(), "Failed to update workers.dev/preview_urls") {
			t.Fatalf("logs:\n%s", logs.String())
		}
	})
}

func TestProviderDeployHashTags(t *testing.T) {
	t.Run("set replaces only our tag", func(t *testing.T) {
		fake, srv := newProviderFakeCF(t, providerSettingsRoutes([]string{"keep", deployHashTagPrefix + "old"}))
		provider, _ := newProviderTestProvider(t, srv)

		err := provider.setDeployHashTag(t.Context(), providerTestWorker, "new")
		if err != nil {
			t.Fatal(err)
		}

		body := string(fake.bodyOf("PATCH " + providerScriptPath("/script-settings")))
		if !strings.Contains(body, `"keep"`) || strings.Contains(body, "old") || !strings.Contains(body, "new") {
			t.Fatalf("body = %s", body)
		}
	})

	t.Run("write failure", func(t *testing.T) {
		_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
			"GET " + providerScriptPath("/script-settings"): providerStatic(providerCFOK(map[string]any{"tags": []any{}})),
		})
		provider, logs := newProviderTestProvider(t, srv)

		err := provider.setDeployHashTag(t.Context(), providerTestWorker, "new")
		if err == nil || !strings.Contains(err.Error(), "write script settings") {
			t.Fatalf("err = %v", err)
		}

		provider.invalidateDeployHash(t.Context(), providerTestWorker, "rollback")

		if !strings.Contains(logs.String(), "rollback: could not clear the deploy-hash tag") {
			t.Fatalf("logs:\n%s", logs.String())
		}
	})

	t.Run("split traffic is not at hash", func(t *testing.T) {
		routes := providerSettingsRoutes([]string{deployHashTagPrefix + "h"})
		routes["GET "+providerScriptPath("/deployments")] = providerStatic(providerDeploymentsReply(
			map[string]any{"version_id": "v1", "percentage": 90},
			map[string]any{"version_id": "v2", "percentage": 10},
		))
		_, srv := newProviderFakeCF(t, routes)
		provider, _ := newProviderTestProvider(t, srv)

		if provider.workerAlreadyAtHash(t.Context(), providerTestWorker, "h") {
			t.Fatal("a canary split must force an upload")
		}

		if provider.workerAlreadyAtHash(t.Context(), providerTestWorker, "other") {
			t.Fatal("a different hash must force an upload")
		}
	})
}

// providerWriteTarGz writes a gzipped tarball of name→body files.
func providerWriteTarGz(t *testing.T, files map[string]string) string {
	t.Helper()

	var buf bytes.Buffer

	gzWriter := gzip.NewWriter(&buf)
	tarWriter := tar.NewWriter(gzWriter)

	for _, name := range slices.Sorted(func(yield func(string) bool) {
		for name := range files {
			if !yield(name) {
				return
			}
		}
	}) {
		body := files[name]

		err := tarWriter.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(body)), Typeflag: tar.TypeReg})
		if err != nil {
			t.Fatal(err)
		}

		_, err = io.WriteString(tarWriter, body)
		if err != nil {
			t.Fatal(err)
		}
	}

	closeErr := errors.Join(tarWriter.Close(), gzWriter.Close())
	if closeErr != nil {
		t.Fatal(closeErr)
	}

	path := filepath.Join(t.TempDir(), "standalone.tar.gz")

	err := os.WriteFile(path, buf.Bytes(), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	return path
}

func TestProviderResolveStandaloneDir_Tarball(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())

	pkg := new(packaging.PackageResult)
	pkg.StandaloneTarPath = providerWriteTarGz(t, map[string]string{
		"server.js":           "require('next')",
		"._server.js":         "apple double",
		"nested/.DS_Store":    "finder",
		"nested/page.js":      "page",
		"nested/._page.js":    "apple double",
		"public/robots.txt":   "User-agent: *",
		"public/.hidden.json": "{}",
	})

	provider, _ := newProviderTestProvider(t, nil)

	dir, cleanup, err := resolveStandaloneDir(pkg, nil, provider.log)
	if err != nil {
		t.Fatal(err)
	}

	for _, kept := range []string{"server.js", "nested/page.js", "public/robots.txt", "public/.hidden.json"} {
		_, statErr := os.Stat(filepath.Join(dir, kept))
		if statErr != nil {
			t.Fatalf("%s must survive: %v", kept, statErr)
		}
	}

	for _, gone := range []string{"._server.js", "nested/.DS_Store", "nested/._page.js"} {
		_, statErr := os.Stat(filepath.Join(dir, gone))
		if !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("%s must be removed, stat err = %v", gone, statErr)
		}
	}

	cleanup()

	_, statErr := os.Stat(dir)
	if !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("cleanup must remove %s: %v", dir, statErr)
	}
}

func TestProviderResolveStandaloneDir_LiveDir(t *testing.T) {
	project := t.TempDir()
	t.Chdir(project)

	provider, _ := newProviderTestProvider(t, nil)
	meta := new(nextcore.NextCorePayload)
	meta.DistDir = "build"

	dir, cleanup, err := resolveStandaloneDir(nil, meta, provider.log)
	if err != nil {
		t.Fatal(err)
	}

	cleanup()

	want, err := filepath.EvalSymlinks(project)
	if err != nil {
		t.Fatal(err)
	}

	gotParent, err := filepath.EvalSymlinks(filepath.Dir(filepath.Dir(dir)))
	if err != nil {
		t.Fatal(err)
	}

	if gotParent != want || filepath.Base(dir) != "standalone" || filepath.Base(filepath.Dir(dir)) != "build" {
		t.Fatalf("dir = %s, want %s/build/standalone", dir, want)
	}

	dir, _, err = resolveStandaloneDir(new(packaging.PackageResult), nil, provider.log)
	if err != nil || filepath.Base(filepath.Dir(dir)) != ".next" {
		t.Fatalf("default dist dir: %s, %v", dir, err)
	}
}

func TestProviderRemoveAppleMetadataFiles_MissingDirIsLogged(t *testing.T) {
	provider, logs := newProviderTestProvider(t, nil)

	removeAppleMetadataFiles(filepath.Join(t.TempDir(), "missing"), provider.log)
	removeStandaloneTemp(filepath.Join(t.TempDir(), "missing"), provider.log)

	if !strings.Contains(logs.String(), "strip macOS metadata files") {
		t.Fatalf("logs:\n%s", logs.String())
	}
}

func TestProviderIsAppleMetadataFile(t *testing.T) {
	tests := map[string]bool{"._index.js": true, ".DS_Store": true, "index.js": false, ".env": false, "a._b": false}
	for name, want := range tests {
		if got := isAppleMetadataFile(name); got != want {
			t.Fatalf("isAppleMetadataFile(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestProviderBytesToKBRoundedUp(t *testing.T) {
	tests := map[int64]int64{0: 0, 1: 1, 1024: 1, 1025: 2, 4096: 4}
	for in, want := range tests {
		if got := bytesToKBRoundedUp(in); got != want {
			t.Fatalf("bytesToKBRoundedUp(%d) = %d, want %d", in, got, want)
		}
	}
}

func TestProviderProgressReaderAndNamedFile(t *testing.T) {
	provider, logs := newProviderTestProvider(t, nil)
	payload := strings.Repeat("x", 2048)

	reader := newProgressReader(strings.NewReader(payload), int64(len(payload)), provider.log, "upload")

	got, err := io.ReadAll(reader)
	if err != nil || len(got) != len(payload) {
		t.Fatalf("read %d bytes, err %v", len(got), err)
	}

	if !strings.Contains(logs.String(), "upload: 2/2 KB (100%)") {
		t.Fatalf("logs:\n%s", logs.String())
	}

	zeroTotal := newProgressReader(strings.NewReader(""), 0, provider.log, "empty")

	_, err = io.ReadAll(zeroTotal)
	if err != nil || !strings.Contains(logs.String(), "empty: 0/0 KB (0%)") {
		t.Fatalf("err=%v logs:\n%s", err, logs.String())
	}

	named := newNamedFile(strings.NewReader("x"), "worker.mjs", "application/javascript+module")
	if named.Filename() != "worker.mjs" || named.ContentType() != "application/javascript+module" {
		t.Fatalf("named = %+v", named)
	}
}

func TestProviderAnnotateScriptCommitRecordsAssetVersion(t *testing.T) {
	var scriptMeta workers.ScriptUpdateParamsMetadata

	meta := new(nextcore.NextCorePayload)
	meta.GitCommit = "abc123"
	meta.AssetVersion = strings.Repeat("f", 64)

	annotateScriptCommit(&scriptMeta, meta)

	msg := scriptMeta.Annotations.Value.WorkersMessage.Value
	if msg != "commit:abc123 assets:ffffffffffffffff" || len(msg) > 100 {
		t.Fatalf("message = %q", msg)
	}

	if commit, assets := parseDeployMessage(msg); commit != "abc123" || assets != "ffffffffffffffff" {
		t.Fatalf("parsed %q, %q", commit, assets)
	}
}

// providerStubbingStandalone writes a minimal Turbopack standalone app whose
// /admin page loads a chunk that requires child_process, a built-in the
// Worker stubs.
func providerStubbingStandalone(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()
	files := map[string]string{
		"package.json":                         `{"name":"stub-app","dependencies":{"next":"16.4.6","react":"19.2.9"}}`,
		".next/BUILD_ID":                       "stub-build-1",
		".next/routes-manifest.json":           `{"version":3,"basePath":""}`,
		".next/required-server-files.json":     `{"config":{"poweredByHeader":false}}`,
		".next/server/app-paths-manifest.json": `{"/admin/page":"app/admin/page.js"}`,
		".next/server/app/admin/page.js": `require("../../chunks/ssr/admin._.js");
R.c("server/chunks/ssr/admin._.js");`,
		".next/server/chunks/ssr/admin._.js": `module.exports = require("child_process");`,

		// The smallest React 19 edge builds the RSC/SSR compile accepts.
		"node_modules/react/package.json":                                                              `{"name":"react","version":"19.2.9","main":"index.js"}`,
		"node_modules/react/index.js":                                                                  `exports.createElement = function(){};`,
		"node_modules/react-dom/package.json":                                                          `{"name":"react-dom","version":"19.2.9","main":"index.js"}`,
		"node_modules/react-dom/index.js":                                                              `exports.version = "19.2.9";`,
		"node_modules/react-dom/cjs/react-dom-server.edge.production.js":                               `exports.renderToReadableStream = function(){};`,
		"node_modules/react-server-dom-webpack/package.json":                                           `{"name":"react-server-dom-webpack","version":"19.2.9"}`,
		"node_modules/react-server-dom-webpack/cjs/react-server-dom-webpack-server.edge.production.js": `exports.renderToReadableStream = function(){};`,
		"node_modules/react-server-dom-webpack/cjs/react-server-dom-webpack-client.edge.production.js": `exports.createFromReadableStream = function(){};`,
	}

	for name, body := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))

		err := os.MkdirAll(filepath.Dir(path), 0o750)
		if err == nil {
			err = os.WriteFile(path, []byte(body), 0o600)
		}

		if err != nil {
			t.Fatal(err)
		}
	}

	return dir
}

// TestProviderBuildWorkerBundleArtifact_RecordsStubSmokePaths: a real bundle
// build leaves the pages that load a stubbed built-in for the post-deploy
// smoke check.
func TestProviderBuildWorkerBundleArtifact_RecordsStubSmokePaths(t *testing.T) {
	provider, _ := newProviderTestProvider(t, nil)

	meta := new(nextcore.NextCorePayload)
	meta.AppName = "stub-app"
	meta.DistDir = ".next"
	meta.OutputMode = nextcore.OutputModeStandalone
	meta.NextBuildMetadata.BuildID = "stub-build-1"
	meta.NextBuildMetadata.HasAppRouter = true

	bundle, err := provider.buildWorkerBundleArtifact(t.Context(), providerStubbingStandalone(t), newProviderTestConfig(""), meta)
	if err != nil {
		t.Fatal(err)
	}

	if bundle.size == 0 || !slices.Equal(provider.SmokePaths(), []string{"/admin"}) {
		t.Fatalf("bundle size %d, smoke paths %v", bundle.size, provider.SmokePaths())
	}
}
