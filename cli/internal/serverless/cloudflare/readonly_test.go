package cloudflare

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	awsv2 "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/option"
	"github.com/cloudflare/cloudflare-go/v6/workers"

	"github.com/aynaash/nextdeploy/v3/shared/config"
)

// errTestMutationFailed reports a provider write that failed without an error value.
var errTestMutationFailed = errors.New("mutation failed")

// newDryRunTestProvider returns a dry-run provider whose SDK clients are
// built the way Initialize builds them, pointed at srv.
func newDryRunTestProvider(t *testing.T, srv *httptest.Server) (*CloudflareProvider, *bytes.Buffer) {
	t.Helper()

	provider, logs := newProviderTestProvider(t, nil)
	provider.EnableDryRun()
	provider.apiToken = "test-token"
	provider.cf, provider.cfUpload = provider.newCloudflareClients("test-token",
		option.WithBaseURL(srv.URL+"/"), option.WithMaxRetries(0))

	return provider, logs
}

// writeCalls returns the calls the fake API received that aren't reads.
func (fake *providerFakeCF) writeCalls() []string {
	fake.mu.Lock()
	defer fake.mu.Unlock()

	var writes []string

	for _, call := range fake.calls {
		if !strings.HasPrefix(call, http.MethodGet+" ") && !strings.HasPrefix(call, http.MethodHead+" ") {
			writes = append(writes, call)
		}
	}

	return writes
}

// providerMutation is one way the provider can change Cloudflare.
type providerMutation struct {
	name string
	run  func(ctx context.Context, provider *CloudflareProvider) error
}

// providerMutations lists every way the Cloudflare provider writes to
// the API: each provider method that sends a write, and the SDK client's
// generic write verbs (which every typed SDK call goes through).
func providerMutations(t *testing.T, srvURL string) []providerMutation {
	t.Helper()

	bundlePath := filepath.Join(t.TempDir(), "worker.mjs")

	err := os.WriteFile(bundlePath, []byte("export default {}"), 0o600)
	if err != nil {
		t.Fatalf("write bundle: %v", err)
	}

	return slices.Concat(providerMethodMutations(bundlePath, srvURL), providerVerbMutations())
}

func providerMethodMutations(bundlePath, srvURL string) []providerMutation {
	return []providerMutation{
		{"SetSecret", func(ctx context.Context, p *CloudflareProvider) error { return p.SetSecret(ctx, "app", "K", "v") }},
		{"UnsetSecret", func(ctx context.Context, p *CloudflareProvider) error { return p.UnsetSecret(ctx, "app", "K") }},
		{"applyCronTriggers", func(ctx context.Context, p *CloudflareProvider) error {
			return p.applyCronTriggers(ctx, "app", []string{"* * * * *"})
		}},
		{"ensureCustomDomain", func(ctx context.Context, p *CloudflareProvider) error {
			return p.ensureCustomDomain(ctx, "app", config.CFCustomDomain{
				Hostname: "a.example.com", ZoneID: "zone1", ZoneName: "",
			}, true)
		}},
		{"setDeployHashTag", func(ctx context.Context, p *CloudflareProvider) error {
			return p.setDeployHashTag(ctx, "app", "hash")
		}},
		{"activateRollbackVersion", func(ctx context.Context, p *CloudflareProvider) error {
			return p.activateRollbackVersion(ctx, "app", "v1")
		}},
		{"ensureR2BucketExists", func(ctx context.Context, p *CloudflareProvider) error {
			return p.ensureR2BucketExists(ctx, "bucket")
		}},
		{"createD1Database", func(ctx context.Context, p *CloudflareProvider) error {
			_, err := p.createD1Database(ctx, &config.CFD1Resource{
				Name: "db", Binding: "", MigrationsDir: "", LocationHint: "",
				ReadReplication: "", Shared: false, Protect: false,
			})

			return err
		}},
		{"d1Exec", func(ctx context.Context, p *CloudflareProvider) error {
			return p.d1Exec(ctx, "db-1", "CREATE TABLE t (a TEXT);")
		}},
		{"mintR2TempCreds", func(ctx context.Context, p *CloudflareProvider) error {
			p.r2ParentKeyID = "parent"
			_, err := p.mintR2TempCreds(ctx, "bucket")

			return err
		}},
		{"deleteWorkerScript", func(ctx context.Context, p *CloudflareProvider) error {
			if failed := p.deleteWorkerScript(ctx, "app"); len(failed) > 0 {
				return errTestMutationFailed
			}

			return nil
		}},
		{"uploadWorkerScript", func(ctx context.Context, p *CloudflareProvider) error {
			bundle := workerBundleArtifact{path: bundlePath, sum: [32]byte{}, size: 17, wasmPaths: nil}
			meta := workers.ScriptUpdateParamsMetadata{MainModule: cloudflare.F("worker.mjs")}

			return p.uploadWorkerScript(ctx, "app", &bundle, &meta)
		}},
		{"postWorkerVersion (raw HTTP client)", func(ctx context.Context, p *CloudflareProvider) error {
			_, err := p.postWorkerVersion(ctx, srvURL+"/accounts/acc123/workers/scripts/app/versions",
				strings.NewReader("{}"), "application/json")

			return err
		}},
		{"createWorkersAssetsUploadSession", func(ctx context.Context, p *CloudflareProvider) error {
			_, err := p.createWorkersAssetsUploadSession(ctx, "app", map[string]workersAssetEntry{})

			return err
		}},
	}
}

func providerVerbMutations() []providerMutation {
	verbs := []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete}
	mutations := make([]providerMutation, 0, len(verbs))

	for _, verb := range verbs {
		mutations = append(mutations, providerMutation{
			name: "SDK " + verb,
			run: func(ctx context.Context, p *CloudflareProvider) error {
				return p.cf.Execute(ctx, verb, "accounts/acc123/anything", map[string]any{}, nil)
			},
		})
	}

	return mutations
}

// TestDryRunProviderRefusesEveryMutatingCall runs every write the provider
// can send on a dry-run provider. Each must fail with the dry-run refusal,
// the fake API must see none of them, and the guard must list them all.
func TestDryRunProviderRefusesEveryMutatingCall(t *testing.T) {
	t.Parallel()

	fake, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
		"GET /accounts/acc123/workers/scripts/app/script-settings": providerStatic(providerCFOK(
			map[string]any{"tags": []string{}})),
	})

	for _, mutation := range providerMutations(t, srv.URL) {
		provider, _ := newDryRunTestProvider(t, srv)

		err := mutation.run(t.Context(), provider)
		if err == nil {
			t.Errorf("%s: a dry-run provider sent a write without an error", mutation.name)

			continue
		}

		if !strings.Contains(err.Error(), "dry run") && len(provider.RefusedWrites()) == 0 {
			t.Errorf("%s: error %q is not the dry-run refusal", mutation.name, err)
		}

		if len(provider.RefusedWrites()) == 0 {
			t.Errorf("%s: the guard recorded no refused write", mutation.name)
		}
	}

	if writes := fake.writeCalls(); len(writes) > 0 {
		t.Fatalf("the fake Cloudflare API received writes during a dry run: %v", writes)
	}
}

// TestProviderWithoutDryRunSendsWrites is the control: the same calls on a
// normal provider reach the API, so it is the guard that stops them above.
func TestProviderWithoutDryRunSendsWrites(t *testing.T) {
	t.Parallel()

	fake, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
		"PUT /accounts/acc123/workers/scripts/app-production/secrets": providerStatic(providerCFOK(map[string]any{})),
	})

	provider, _ := newProviderTestProvider(t, nil)
	provider.cf, provider.cfUpload = provider.newCloudflareClients("test-token",
		option.WithBaseURL(srv.URL+"/"), option.WithMaxRetries(0))

	err := provider.SetSecret(t.Context(), "app", "K", "v")
	if err != nil {
		t.Fatalf("SetSecret: %v", err)
	}

	if !fake.called("PUT /accounts/acc123/workers/scripts/app-production/secrets") {
		t.Fatalf("a normal provider did not send the secret PUT; calls: %v", fake.writeCalls())
	}
}

// TestDryRunR2ClientRefusesWrites checks the R2 S3 client of a dry run:
// reads go out, every object write is refused and the bucket is untouched.
func TestDryRunR2ClientRefusesWrites(t *testing.T) {
	t.Parallel()

	fakeR2, client := newProviderFakeR2(t)
	fakeR2.put("bucket/keep.txt", []byte("keep"))

	provider, _ := newProviderTestProvider(t, nil)
	provider.EnableDryRun()
	provider.r2s3 = provider.guardR2(client)
	ctx := t.Context()

	if etag, ok := provider.headR2ETag(ctx, "bucket", "keep.txt"); !ok || etag == "" {
		t.Fatalf("HEAD on a dry-run R2 client failed: %q %v", etag, ok)
	}

	writes := map[string]func() error{
		"PutObject": func() error {
			_, err := provider.r2s3.PutObject(ctx, &s3.PutObjectInput{
				Bucket: awsv2.String("bucket"), Key: awsv2.String("new.txt"), Body: strings.NewReader("x"),
			})

			return err //nolint:wrapcheck // the test compares the SDK error itself.
		},
		"DeleteObject": func() error {
			_, err := provider.r2s3.DeleteObject(ctx, &s3.DeleteObjectInput{
				Bucket: awsv2.String("bucket"), Key: awsv2.String("keep.txt"),
			})

			return err //nolint:wrapcheck // the test compares the SDK error itself.
		},
		"DeleteObjects": func() error {
			_, err := provider.r2s3.DeleteObjects(ctx, &s3.DeleteObjectsInput{
				Bucket: awsv2.String("bucket"),
				Delete: &s3types.Delete{Objects: []s3types.ObjectIdentifier{{Key: awsv2.String("keep.txt")}}},
			})

			return err //nolint:wrapcheck // the test compares the SDK error itself.
		},
	}

	for name, write := range writes {
		if write() == nil {
			t.Errorf("%s on a dry-run R2 client succeeded", name)
		}
	}

	provider.writeR2ReleaseIndex(ctx, "bucket", []string{"v1"})

	if keys := fakeR2.keys(); !slices.Equal(keys, []string{"bucket/keep.txt"}) {
		t.Fatalf("a dry run changed the bucket: %v", keys)
	}

	if fakeR2.putCount() != 0 {
		t.Fatalf("a dry run sent %d PUT(s) to R2", fakeR2.putCount())
	}

	if refused := provider.RefusedWrites(); len(refused) != len(writes)+1 {
		t.Fatalf("refused writes = %v, want %d", refused, len(writes)+1)
	}
}

// TestReadOnlyTransportD1SelectOnly checks the one POST a dry run sends: a
// single SELECT to the D1 query endpoint. Anything else is refused.
func TestReadOnlyTransportD1SelectOnly(t *testing.T) {
	t.Parallel()

	var sent atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		sent.Add(1)
		writer.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	d1Path := srv.URL + "/client/v4/accounts/acc/d1/database/db/query"
	cases := []struct {
		name, url, body string
		allowed         bool
	}{
		{"select", d1Path, `{"sql":"SELECT name FROM _nextdeploy_migrations;"}`, true},
		{"lowercase select", d1Path, `{"sql":"  select 1 from sqlite_master where name='x' limit 1"}`, true},
		{"select then drop", d1Path, `{"sql":"SELECT 1; DROP TABLE users"}`, false},
		{"insert", d1Path, `{"sql":"INSERT INTO t VALUES (1)"}`, false},
		{"create", d1Path, `{"sql":"CREATE TABLE t (a)"}`, false},
		{"batch", d1Path, `{"batch":[{"sql":"SELECT 1"}]}`, false},
		{"not json", d1Path, `SELECT 1`, false},
		{"select elsewhere", srv.URL + "/client/v4/accounts/acc/d1/database/db/raw", `{"sql":"SELECT 1"}`, false},
	}

	for _, testCase := range cases {
		guard := newReadOnlyTransport()
		before := sent.Load()

		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, testCase.url, strings.NewReader(testCase.body))
		if err != nil {
			t.Fatalf("%s: build request: %v", testCase.name, err)
		}

		resp, err := guard.RoundTrip(req)
		if err != nil {
			t.Fatalf("%s: round trip: %v", testCase.name, err)
		}

		closeErr := resp.Body.Close()
		if closeErr != nil {
			t.Fatalf("%s: close: %v", testCase.name, closeErr)
		}

		gotSent := sent.Load() > before
		if gotSent != testCase.allowed {
			t.Errorf("%s: sent=%v, want %v (status %d)", testCase.name, gotSent, testCase.allowed, resp.StatusCode)
		}

		if !testCase.allowed && resp.StatusCode != dryRunRefusedStatus {
			t.Errorf("%s: refused with status %d, want %d", testCase.name, resp.StatusCode, dryRunRefusedStatus)
		}
	}
}

// TestReadOnlyTransportMethods checks every HTTP method: reads go out,
// the rest are refused without reaching the server.
func TestReadOnlyTransportMethods(t *testing.T) {
	t.Parallel()

	var sent atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		sent.Add(1)
		writer.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	methods := map[string]bool{
		http.MethodGet: true, http.MethodHead: true,
		http.MethodPost: false, http.MethodPut: false, http.MethodPatch: false, http.MethodDelete: false,
		http.MethodOptions: false, http.MethodConnect: false, http.MethodTrace: false,
	}

	guard := newReadOnlyTransport()
	client := &http.Client{Transport: guard}

	for method, allowed := range methods {
		before := sent.Load()

		req, err := http.NewRequestWithContext(t.Context(), method, srv.URL+"/x", http.NoBody)
		if err != nil {
			t.Fatalf("%s: build request: %v", method, err)
		}

		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}

		closeErr := resp.Body.Close()
		if closeErr != nil {
			t.Fatalf("%s: close: %v", method, closeErr)
		}

		if got := sent.Load() > before; got != allowed {
			t.Errorf("%s: sent=%v, want %v", method, got, allowed)
		}
	}

	if got, want := len(guard.Refused()), 7; got != want {
		t.Fatalf("refused %d request(s), want %d: %v", got, want, guard.Refused())
	}
}

// TestDryRunSkipsRemoteStateSync checks a dry run neither reads nor writes
// the remote state (the sync writes the merged manifest to R2).
func TestDryRunSkipsRemoteStateSync(t *testing.T) {
	t.Setenv(cfStateKeyEnv, "a-state-key-that-is-long-enough-to-use-0123456789")

	fakeR2, client := newProviderFakeR2(t)

	provider, logs := newProviderTestProvider(t, nil)
	provider.EnableDryRun()
	provider.r2s3 = provider.guardR2(client)

	err := provider.SyncResourceState(t.Context(), newProviderTestConfig(""))
	if err != nil {
		t.Fatalf("SyncResourceState: %v", err)
	}

	if fakeR2.putCount() != 0 || len(fakeR2.keys()) != 0 {
		t.Fatalf("a dry run synced state to R2: %v", fakeR2.keys())
	}

	if !strings.Contains(logs.String(), "Dry run: not syncing") {
		t.Fatalf("no dry-run note in the log:\n%s", logs.String())
	}
}
