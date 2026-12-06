package cloudflare

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	awsv2 "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless/cloudflare/cfstate"
	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/secrets"
)

var (
	errStateSyncTestPlain        = errors.New("boom")
	errStateSyncTestPrecondition = errors.New("precondition failed")
	errStateSyncTestDecrypt      = errors.New("decrypt failed")
)

const (
	stateSyncTestBucket    = "shop-production-assets"
	stateSyncTestObjectKey = "_nextdeploy/state/shop/cf-state.json.enc"
)

// stateSyncFakeR2 is an in-memory S3 endpoint holding a single object, with
// conditional-write semantics and injectable failures.
type stateSyncFakeR2 struct {
	t          *testing.T
	mu         sync.Mutex
	object     []byte
	etag       string
	version    int
	omitETag   bool
	getStatus  int
	putFails   int
	onPut      func()
	putHeaders []http.Header
}

func newStateSyncFakeR2(t *testing.T) *stateSyncFakeR2 {
	t.Helper()

	return &stateSyncFakeR2{
		t: t, mu: sync.Mutex{}, object: nil, etag: "", version: 0, omitETag: false,
		getStatus: 0, putFails: 0, onPut: nil, putHeaders: nil,
	}
}

func (f *stateSyncFakeR2) ServeHTTP(writer http.ResponseWriter, req *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	switch req.Method {
	case http.MethodGet:
		f.serveGet(writer)
	case http.MethodPut:
		f.servePut(writer, req)
	default:
		writer.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (f *stateSyncFakeR2) store(data []byte) {
	f.version++
	f.object = data
	f.etag = `"v` + strconv.Itoa(f.version) + `"`
}

func (f *stateSyncFakeR2) serveGet(writer http.ResponseWriter) {
	if f.getStatus != 0 {
		f.writeError(writer, f.getStatus, "InternalError")

		return
	}

	if f.object == nil {
		f.writeError(writer, http.StatusNotFound, "NoSuchKey")

		return
	}

	if !f.omitETag {
		writer.Header().Set("ETag", f.etag)
	}

	_, err := writer.Write(f.object)
	if err != nil {
		f.t.Errorf("write object: %v", err)
	}
}

func (f *stateSyncFakeR2) servePut(writer http.ResponseWriter, req *http.Request) {
	f.putHeaders = append(f.putHeaders, req.Header.Clone())

	if f.onPut != nil {
		f.onPut()
	}

	body, err := io.ReadAll(req.Body)
	if err != nil {
		writer.WriteHeader(http.StatusBadRequest)

		return
	}

	if f.putFails > 0 {
		f.putFails--

		f.writeError(writer, http.StatusPreconditionFailed, "PreconditionFailed")

		return
	}

	f.store(body)
	writer.Header().Set("ETag", f.etag)
}

func (f *stateSyncFakeR2) writeError(writer http.ResponseWriter, status int, code string) {
	writer.Header().Set("Content-Type", "application/xml")
	writer.WriteHeader(status)

	_, err := io.WriteString(writer, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>`+code+
		`</Code><Message>fake</Message></Error>`)
	if err != nil {
		f.t.Errorf("write error body: %v", err)
	}
}

// newStateSyncTestProvider returns a provider whose R2 client talks to fake,
// running in a fresh working directory so the relative state path is isolated.
func newStateSyncTestProvider(t *testing.T, fake *stateSyncFakeR2) *CloudflareProvider {
	t.Helper()
	t.Chdir(t.TempDir())

	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	provider := new(CloudflareProvider)
	provider.log = shared.PackageLogger("test", "")
	provider.apiToken = "state-sync-test-token"
	provider.r2s3 = s3.New(s3.Options{
		BaseEndpoint: awsv2.String(srv.URL),
		UsePathStyle: true,
		Region:       "auto",
		Credentials:  credentials.NewStaticCredentialsProvider("key", "secret", ""),
		Retryer:      awsv2.NopRetryer{},
	})

	return provider
}

func stateSyncTestKey(t *testing.T) []byte {
	t.Helper()

	key, err := secrets.DeriveKey(strings.Repeat("k", cfStateKeyMinBytes))
	if err != nil {
		t.Fatal(err)
	}

	return key
}

func stateSyncTestManifest(t *testing.T, key []byte, records map[string]string) []byte {
	t.Helper()

	manifest := cfstate.New()
	for name, recID := range records {
		manifest.Set("d1", name, recID, "2026-11-06T10:00:00Z")
	}

	data, err := cfstate.Encode(manifest, key)
	if err != nil {
		t.Fatal(err)
	}

	return data
}

func saveStateSyncLocal(t *testing.T, provider *CloudflareProvider, key []byte, records map[string]string) {
	t.Helper()

	manifest := cfstate.New()
	for name, recID := range records {
		manifest.Set("d1", name, recID, "2026-11-06T10:00:00Z")
	}

	err := cfstate.Save(provider.cfStatePath(), manifest, key)
	if err != nil {
		t.Fatal(err)
	}
}

func decodeStateSyncObject(t *testing.T, data, key []byte) *cfstate.Manifest {
	t.Helper()

	manifest, err := cfstate.Decode(data, key)
	if err != nil {
		t.Fatalf("decode remote object: %v", err)
	}

	return manifest
}

func TestSyncRemoteState_FirstWriteUsesIfNoneMatch(t *testing.T) {
	fake := newStateSyncFakeR2(t)
	provider := newStateSyncTestProvider(t, fake)
	key := stateSyncTestKey(t)
	saveStateSyncLocal(t, provider, key, map[string]string{"shop-db": "uuid-1"})

	err := provider.syncRemoteState(t.Context(), stateSyncTestBucket, stateSyncTestObjectKey, key)
	if err != nil {
		t.Fatalf("syncRemoteState: %v", err)
	}

	if len(fake.putHeaders) != 1 || fake.putHeaders[0].Get("If-None-Match") != "*" {
		t.Fatalf("want one PUT with If-None-Match: *, got %v", fake.putHeaders)
	}

	if rec, ok := decodeStateSyncObject(t, fake.object, key).Get("d1", "shop-db"); !ok || rec.ID != "uuid-1" {
		t.Errorf("remote object lost the local record: %+v", rec)
	}
}

func TestSyncRemoteState_MergesRemoteIntoLocalAndWritesWithIfMatch(t *testing.T) {
	fake := newStateSyncFakeR2(t)
	provider := newStateSyncTestProvider(t, fake)
	key := stateSyncTestKey(t)
	fake.store(stateSyncTestManifest(t, key, map[string]string{"remote-db": "uuid-r"}))
	saveStateSyncLocal(t, provider, key, map[string]string{"local-db": "uuid-l"})

	err := provider.syncRemoteState(t.Context(), stateSyncTestBucket, stateSyncTestObjectKey, key)
	if err != nil {
		t.Fatalf("syncRemoteState: %v", err)
	}

	if len(fake.putHeaders) != 1 || fake.putHeaders[0].Get("If-Match") != `"v1"` {
		t.Fatalf("want one PUT with If-Match \"v1\", got %v", fake.putHeaders)
	}

	local, err := cfstate.Load(provider.cfStatePath(), key)
	if err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"local-db", "remote-db"} {
		if _, ok := local.Get("d1", name); !ok {
			t.Errorf("local state missing %s after merge", name)
		}

		if _, ok := decodeStateSyncObject(t, fake.object, key).Get("d1", name); !ok {
			t.Errorf("remote state missing %s after merge", name)
		}
	}
}

func TestSyncRemoteState_InSyncSkipsWrite(t *testing.T) {
	fake := newStateSyncFakeR2(t)
	provider := newStateSyncTestProvider(t, fake)
	key := stateSyncTestKey(t)
	records := map[string]string{"shop-db": "uuid-1"}
	fake.store(stateSyncTestManifest(t, key, records))
	saveStateSyncLocal(t, provider, key, records)

	err := provider.syncRemoteState(t.Context(), stateSyncTestBucket, stateSyncTestObjectKey, key)
	if err != nil {
		t.Fatalf("syncRemoteState: %v", err)
	}

	if len(fake.putHeaders) != 0 {
		t.Errorf("in-sync state must not be rewritten, got %d PUTs", len(fake.putHeaders))
	}
}

func TestSyncRemoteState_RetriesAfterConflict(t *testing.T) {
	fake := newStateSyncFakeR2(t)
	fake.putFails = 1
	provider := newStateSyncTestProvider(t, fake)
	key := stateSyncTestKey(t)
	saveStateSyncLocal(t, provider, key, map[string]string{"shop-db": "uuid-1"})

	err := provider.syncRemoteState(t.Context(), stateSyncTestBucket, stateSyncTestObjectKey, key)
	if err != nil {
		t.Fatalf("syncRemoteState: %v", err)
	}

	if len(fake.putHeaders) != 2 || fake.object == nil {
		t.Errorf("want a retried PUT that lands, got %d PUTs (stored=%v)", len(fake.putHeaders), fake.object != nil)
	}
}

func TestSyncRemoteState_CanceledDuringBackoff(t *testing.T) {
	fake := newStateSyncFakeR2(t)
	fake.putFails = 1
	provider := newStateSyncTestProvider(t, fake)
	key := stateSyncTestKey(t)
	saveStateSyncLocal(t, provider, key, map[string]string{"shop-db": "uuid-1"})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	fake.onPut = cancel

	err := provider.syncRemoteState(ctx, stateSyncTestBucket, stateSyncTestObjectKey, key)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
}

func TestSyncRemoteState_ReadFailures(t *testing.T) {
	key := stateSyncTestKey(t)

	cases := []struct {
		name  string
		setup func(fake *stateSyncFakeR2)
		want  string
		is    error
	}{
		{
			name:  "get fails",
			setup: func(fake *stateSyncFakeR2) { fake.getStatus = http.StatusInternalServerError },
			want:  "read R2 state object",
			is:    nil,
		},
		{
			name:  "undecodable object",
			setup: func(fake *stateSyncFakeR2) { fake.store([]byte("not-a-manifest")) },
			want:  "decode R2 state object",
			is:    nil,
		},
		{
			name: "missing etag",
			setup: func(fake *stateSyncFakeR2) {
				fake.store(stateSyncTestManifest(t, key, map[string]string{"a": "b"}))
				fake.omitETag = true
			},
			want: "",
			is:   errRemoteStateNoETag,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			fake := newStateSyncFakeR2(t)
			testCase.setup(fake)
			provider := newStateSyncTestProvider(t, fake)

			err := provider.syncRemoteState(t.Context(), stateSyncTestBucket, stateSyncTestObjectKey, key)
			if err == nil {
				t.Fatal("want error")
			}

			if testCase.want != "" && !strings.Contains(err.Error(), testCase.want) {
				t.Errorf("got %v, want it to contain %q", err, testCase.want)
			}

			if testCase.is != nil && !errors.Is(err, testCase.is) {
				t.Errorf("got %v, want errors.Is %v", err, testCase.is)
			}
		})
	}
}

func TestSyncResourceState_EndToEnd(t *testing.T) {
	t.Setenv(cfStateKeyEnv, strings.Repeat("k", cfStateKeyMinBytes))

	fake := newStateSyncFakeR2(t)
	provider := newStateSyncTestProvider(t, fake)
	saveStateSyncLocal(t, provider, stateSyncTestKey(t), map[string]string{"shop-db": "uuid-1"})

	err := provider.SyncResourceState(t.Context(), newPlanTestConfig("shop", nil))
	if err != nil {
		t.Fatalf("SyncResourceState: %v", err)
	}

	if fake.object == nil {
		t.Fatal("state was not pushed to R2")
	}
}

func TestSyncResourceState_WrapsSyncFailure(t *testing.T) {
	t.Setenv(cfStateKeyEnv, strings.Repeat("k", cfStateKeyMinBytes))

	fake := newStateSyncFakeR2(t)
	fake.getStatus = http.StatusInternalServerError
	provider := newStateSyncTestProvider(t, fake)

	err := provider.SyncResourceState(t.Context(), newPlanTestConfig("shop", nil))
	if err == nil || !strings.HasPrefix(err.Error(), "sync encrypted resource state: ") {
		t.Fatalf("got %v", err)
	}
}

func TestSyncResourceState_DisabledIsNoOp(t *testing.T) {
	t.Setenv(cfStateKeyEnv, "")

	// A nil R2 client proves nothing is touched.
	err := new(CloudflareProvider).SyncResourceState(t.Context(), newPlanTestConfig("shop", nil))
	if err != nil {
		t.Fatalf("SyncResourceState: %v", err)
	}
}

func TestWaitStateSyncBackoff(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	err := waitStateSyncBackoff(ctx, stateSyncBackoffMaxShift)
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "retry backoff") {
		t.Errorf("canceled wait: got %v", err)
	}

	err = waitStateSyncBackoff(t.Context(), 0)
	if err != nil {
		t.Errorf("first-attempt wait: got %v", err)
	}
}

func TestIsMissingRemoteState(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"typed no such key", &s3types.NoSuchKey{Message: nil, ErrorCodeOverride: nil}, true},
		{"typed no such bucket", &s3types.NoSuchBucket{Message: nil, ErrorCodeOverride: nil}, true},
		{"generic no such bucket", &smithy.GenericAPIError{Code: "NoSuchBucket", Message: "", Fault: 0}, true},
		{"generic no such key", &smithy.GenericAPIError{Code: "NoSuchKey", Message: "", Fault: 0}, true},
		{"access denied", &smithy.GenericAPIError{Code: "AccessDenied", Message: "", Fault: 0}, false},
		{"plain error", errStateSyncTestPlain, false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			if got := isMissingRemoteState(testCase.err); got != testCase.want {
				t.Errorf("got %v, want %v", got, testCase.want)
			}
		})
	}
}

func TestRemoteStatePutInput(t *testing.T) {
	t.Parallel()

	etag := `"v3"`

	withETag := remoteStatePutInput("b", "k", []byte("x"), &etag)
	if withETag.IfMatch == nil || *withETag.IfMatch != etag || withETag.IfNoneMatch != nil {
		t.Errorf("with etag: IfMatch=%v IfNoneMatch=%v", withETag.IfMatch, withETag.IfNoneMatch)
	}

	fresh := remoteStatePutInput("b", "k", []byte("x"), nil)
	if fresh.IfMatch != nil || fresh.IfNoneMatch == nil || *fresh.IfNoneMatch != "*" {
		t.Errorf("without etag: IfMatch=%v IfNoneMatch=%v", fresh.IfMatch, fresh.IfNoneMatch)
	}

	if *fresh.Bucket != "b" || *fresh.Key != "k" || *fresh.ContentType != "application/octet-stream" {
		t.Errorf("unexpected input: %+v", fresh)
	}
}

func TestStateSyncPutError(t *testing.T) {
	t.Parallel()

	err := error(&stateSyncPutError{err: errStateSyncTestPrecondition})

	if !errors.Is(err, errStateSyncTestPrecondition) || err.Error() != "write remote state: precondition failed" {
		t.Errorf("got %q", err.Error())
	}
}

func TestLoadResourceManifest_MigratesLegacyTokenState(t *testing.T) {
	t.Setenv(cfStateKeyEnv, strings.Repeat("k", cfStateKeyMinBytes))

	provider := new(CloudflareProvider)
	provider.log = shared.PackageLogger("test", "")
	provider.apiToken = "legacy-token"

	legacyKey, err := secrets.DeriveKey(provider.apiToken)
	if err != nil {
		t.Fatal(err)
	}

	statePath := filepath.Join(t.TempDir(), "cf-state.json.enc")

	legacy := cfstate.New()
	legacy.Set("kv", "cache", "ns-1", "2026-11-06T10:00:00Z")

	err = cfstate.Save(statePath, legacy, legacyKey)
	if err != nil {
		t.Fatal(err)
	}

	sharedKey := stateSyncTestKey(t)

	got, err := provider.loadResourceManifest(statePath, sharedKey)
	if err != nil {
		t.Fatalf("loadResourceManifest: %v", err)
	}

	if rec, ok := got.Get("kv", "cache"); !ok || rec.ID != "ns-1" {
		t.Fatalf("legacy record lost: %+v", rec)
	}

	reloaded, err := cfstate.Load(statePath, sharedKey)
	if err != nil {
		t.Fatalf("state was not re-encrypted under the shared key: %v", err)
	}

	if _, ok := reloaded.Get("kv", "cache"); !ok {
		t.Error("re-encrypted state lost the record")
	}
}

func TestLoadResourceManifest_SharedKeyFailures(t *testing.T) {
	t.Setenv(cfStateKeyEnv, strings.Repeat("k", cfStateKeyMinBytes))

	statePath := filepath.Join(t.TempDir(), "cf-state.json.enc")

	err := os.WriteFile(statePath, []byte("garbage"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	provider := new(CloudflareProvider)
	provider.log = shared.PackageLogger("test", "")

	_, err = provider.loadResourceManifest(statePath, stateSyncTestKey(t))
	if err == nil || !strings.HasPrefix(err.Error(), "load state ") {
		t.Errorf("no api token: got %v", err)
	}

	provider.apiToken = strings.Repeat("k", cfStateKeyMinBytes)

	_, err = provider.loadResourceManifest(statePath, stateSyncTestKey(t))
	if err == nil || !strings.HasPrefix(err.Error(), "load state ") {
		t.Errorf("shared key equals token key: got %v", err)
	}

	provider.apiToken = "other-token"

	_, err = provider.loadResourceManifest(statePath, stateSyncTestKey(t))
	if err == nil || !strings.Contains(err.Error(), "load legacy token-encrypted state") {
		t.Errorf("legacy key also fails: got %v", err)
	}
}

func TestRecoverUnreadableState_RenameFailure(t *testing.T) {
	t.Parallel()

	provider := new(CloudflareProvider)
	provider.log = shared.PackageLogger("test", "")

	_, err := provider.recoverUnreadableState(filepath.Join(t.TempDir(), "missing.enc"), errStateSyncTestDecrypt)
	if !errors.Is(err, errStateSyncTestDecrypt) || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("want joined load + rename errors, got %v", err)
	}
}

func TestResourceRecordNewerOrEqual(t *testing.T) {
	t.Parallel()

	record := func(updated string) *cfstate.Record {
		rec := new(cfstate.Record)
		rec.UpdatedAt = updated

		return rec
	}

	cases := []struct {
		name               string
		candidate, current string
		want               bool
	}{
		{"newer", "2026-11-06T10:00:01Z", "2026-11-06T10:00:00Z", true},
		{"equal", "2026-11-06T10:00:00Z", "2026-11-06T10:00:00Z", true},
		{"older", "2026-11-06T09:59:59Z", "2026-11-06T10:00:00Z", false},
		{"fractional beats whole", "2026-11-06T10:00:00.5Z", "2026-11-06T10:00:00Z", true},
		{"unparsable falls back to string compare", "b", "a", true},
		{"unparsable older string", "a", "b", false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			if got := resourceRecordNewerOrEqual(record(testCase.candidate), record(testCase.current)); got != testCase.want {
				t.Errorf("got %v, want %v", got, testCase.want)
			}
		})
	}
}

func TestSameResourceManifest(t *testing.T) {
	t.Parallel()

	build := func(records map[string]string) *cfstate.Manifest {
		manifest := cfstate.New()
		for name, recID := range records {
			manifest.Set("d1", name, recID, "2026-11-06T10:00:00Z")
		}

		return manifest
	}

	base := build(map[string]string{"a": "1"})

	if !sameResourceManifest(base, build(map[string]string{"a": "1"})) {
		t.Error("identical manifests reported different")
	}

	if sameResourceManifest(base, build(map[string]string{"a": "2"})) {
		t.Error("different record ID reported same")
	}

	if sameResourceManifest(base, build(map[string]string{"b": "1"})) {
		t.Error("different key reported same")
	}

	if sameResourceManifest(base, build(nil)) {
		t.Error("different length reported same")
	}

	bumped := build(map[string]string{"a": "1"})
	bumped.Version++

	if sameResourceManifest(base, bumped) {
		t.Error("different version reported same")
	}
}
