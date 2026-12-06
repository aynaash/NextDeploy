package cloudflare

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/option"
	"github.com/cloudflare/cloudflare-go/v6/workers"

	"github.com/aynaash/nextdeploy/cli/internal/serverless/core"
	"github.com/aynaash/nextdeploy/shared"
	"github.com/aynaash/nextdeploy/shared/config"
)

// workerAPIMockMaxBody bounds request bodies the mock parses.
const workerAPIMockMaxBody = 1 << 20

// workerAPIMock fakes the Workers deployments / versions / script-settings
// endpoints closely enough for canary, promote and deploy-hash logic.
type workerAPIMock struct {
	mu             sync.Mutex
	listStatus     int                // non-zero: deployments list fails with this status
	deployments    []map[string]any   // GET .../deployments result (newest first).
	versionNumbers map[string]float64 // GET .../versions/<id> → number.
	tags           []string           // script-settings tags.
	created        []map[string]any   // POST .../deployments bodies.
	requests       []string
}

func newWorkerAPIMock() *workerAPIMock {
	return &workerAPIMock{
		mu:             sync.Mutex{},
		listStatus:     0,
		deployments:    nil,
		versionNumbers: nil,
		tags:           nil,
		created:        nil,
		requests:       nil,
	}
}

// workerAPIReply writes CF-envelope responses for the mock and reports write
// failures to the test.
type workerAPIReply struct {
	t      *testing.T
	writer http.ResponseWriter
}

func (reply workerAPIReply) ok(result any) {
	body, err := json.Marshal(map[string]any{"success": true, "errors": []any{}, "messages": []any{}, "result": result})
	if err != nil {
		reply.t.Errorf("mock: marshal result: %v", err)

		return
	}

	_, err = reply.writer.Write(body)
	if err != nil {
		reply.t.Errorf("mock: write: %v", err)
	}
}

func (reply workerAPIReply) fail(status int) {
	reply.writer.WriteHeader(status)

	_, err := fmt.Fprintf(reply.writer,
		`{"success":false,"errors":[{"code":%d,"message":"mock failure"}],"messages":[],"result":null}`, status)
	if err != nil {
		reply.t.Errorf("mock: write failure: %v", err)
	}
}

func (m *workerAPIMock) handler(t *testing.T) http.Handler {
	t.Helper()

	return http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()

		m.requests = append(m.requests, req.Method+" "+req.URL.Path)

		writer.Header().Set("Content-Type", "application/json")

		reply := workerAPIReply{t: t, writer: writer}
		path := req.URL.Path

		switch {
		case strings.HasSuffix(path, "/deployments") && req.Method == http.MethodGet:
			m.serveDeploymentList(reply)
		case strings.HasSuffix(path, "/deployments") && req.Method == http.MethodPost:
			m.serveDeploymentCreate(t, reply, req)
		case strings.Contains(path, "/versions/") && req.Method == http.MethodGet:
			m.serveVersion(reply, path[strings.LastIndex(path, "/")+1:])
		case strings.HasSuffix(path, "/script-settings") && req.Method == http.MethodGet:
			reply.ok(map[string]any{"tags": m.tags})
		case strings.HasSuffix(path, "/script-settings") && req.Method == http.MethodPatch:
			m.tags = workerAPISettingsTags(t, writer, req)
			reply.ok(map[string]any{"tags": m.tags})
		default:
			t.Errorf("unexpected request %s %s", req.Method, path)
			reply.fail(http.StatusNotImplemented)
		}
	})
}

func (m *workerAPIMock) serveDeploymentList(reply workerAPIReply) {
	if m.listStatus != 0 {
		reply.fail(m.listStatus)

		return
	}

	reply.ok(map[string]any{"deployments": m.deployments})
}

func (m *workerAPIMock) serveDeploymentCreate(t *testing.T, reply workerAPIReply, req *http.Request) {
	t.Helper()

	var body map[string]any

	err := json.NewDecoder(req.Body).Decode(&body)
	if err != nil {
		t.Errorf("mock: decode deployment body: %v", err)
	}

	m.created = append(m.created, body)

	reply.ok(map[string]any{"id": "dep-new"})
}

func (m *workerAPIMock) serveVersion(reply workerAPIReply, versionID string) {
	number, found := m.versionNumbers[versionID]
	if !found {
		reply.fail(http.StatusNotFound)

		return
	}

	reply.ok(map[string]any{"id": versionID, "number": number})
}

// workerAPISettingsTags extracts the tags from a script-settings PATCH.
// Settings.Edit sends multipart; the tags live in the "settings" part. A
// plain JSON body is accepted too. Bodies are read through a size limit.
func workerAPISettingsTags(t *testing.T, writer http.ResponseWriter, req *http.Request) []string {
	t.Helper()

	req.Body = http.MaxBytesReader(writer, req.Body, workerAPIMockMaxBody)

	var settings struct {
		Tags []string `json:"tags"`
	}

	reader, err := req.MultipartReader()
	if err != nil {
		decodeErr := json.NewDecoder(req.Body).Decode(&settings)
		if decodeErr != nil {
			t.Errorf("mock: decode settings body: %v", decodeErr)
		}

		return settings.Tags
	}

	for {
		part, partErr := reader.NextPart()
		if errors.Is(partErr, io.EOF) {
			return nil
		}

		if partErr != nil {
			t.Errorf("mock: read multipart: %v", partErr)

			return nil
		}

		if part.FormName() != "settings" {
			continue
		}

		decodeErr := json.NewDecoder(part).Decode(&settings)
		if decodeErr != nil {
			t.Errorf("mock: decode settings part: %v", decodeErr)
		}

		return settings.Tags
	}
}

func (m *workerAPIMock) hit(substr string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()

	for _, req := range m.requests {
		if strings.Contains(req, substr) {
			return true
		}
	}

	return false
}

func newWorkerAPITestProvider(t *testing.T, m *workerAPIMock) *CloudflareProvider {
	t.Helper()

	srv := httptest.NewServer(m.handler(t))
	t.Cleanup(srv.Close)

	provider := new(CloudflareProvider)
	provider.log = shared.PackageLogger("test", "")
	provider.cf = cloudflare.NewClient(
		option.WithBaseURL(srv.URL+"/"), option.WithAPIToken("test-token"), option.WithMaxRetries(0))
	provider.accountID = "acc123"

	return provider
}

// canaryDeploymentSplit builds a single deployment whose versions are the
// given (version_id, percentage) pairs.
func canaryDeploymentSplit(pairs ...any) []map[string]any {
	var versions []map[string]any
	for i := 0; i+1 < len(pairs); i += 2 {
		versions = append(versions, map[string]any{"version_id": pairs[i], "percentage": pairs[i+1]})
	}

	return []map[string]any{{"id": "dep-1", "versions": versions}}
}

// canaryCreatedVersions returns the versions of the idx-th created deployment.
func canaryCreatedVersions(t *testing.T, m *workerAPIMock, idx int) []map[string]any {
	t.Helper()

	rawVersions, ok := m.created[idx]["versions"].([]any)
	if !ok {
		t.Fatalf("created deployment %d has no versions list: %v", idx, m.created[idx])
	}

	versions := make([]map[string]any, 0, len(rawVersions))
	for _, raw := range rawVersions {
		version, isMap := raw.(map[string]any)
		if !isMap {
			t.Fatalf("version entry is not an object: %v", raw)
		}

		versions = append(versions, version)
	}

	return versions
}

func canaryTestConfig() *config.NextDeployConfig {
	cfg := new(config.NextDeployConfig)
	cfg.App.Name = "myapp"

	return cfg
}

func TestDeployCanaryVersion_ListErrorAborts(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusInternalServerError} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			mock := newWorkerAPIMock()
			mock.listStatus = status
			provider := newWorkerAPITestProvider(t, mock)

			fallback, err := provider.deployCanaryVersion(context.Background(), "app", "unused.mjs", nil, "worker.mjs",
				workers.ScriptUpdateParamsMetadata{}, 5)
			if err == nil || fallback {
				t.Fatalf("status %d must abort the canary, got fallback=%v err=%v", status, fallback, err)
			}

			if mock.hit("/versions") || len(mock.created) != 0 {
				t.Fatalf("nothing may be uploaded or deployed after a failed list; requests=%v", mock.requests)
			}
		})
	}
}

func TestDeployCanaryVersion_NoDeploymentFallsBackToFull(t *testing.T) {
	notFound := newWorkerAPIMock()
	notFound.listStatus = http.StatusNotFound

	empty := newWorkerAPIMock()
	empty.deployments = []map[string]any{}

	for name, mock := range map[string]*workerAPIMock{"404": notFound, "empty": empty} {
		t.Run(name, func(t *testing.T) {
			provider := newWorkerAPITestProvider(t, mock)

			fallback, err := provider.deployCanaryVersion(context.Background(), "app", "unused.mjs", nil, "worker.mjs",
				workers.ScriptUpdateParamsMetadata{}, 5)
			if err != nil || !fallback {
				t.Fatalf("a Worker with no deployment should fall back to a full upload, got fallback=%v err=%v",
					fallback, err)
			}
		})
	}
}

func TestPromote_AdvancesNewestVersionNotLowestPercentage(t *testing.T) {
	mock := newWorkerAPIMock()
	mock.deployments = canaryDeploymentSplit("v-old", 40.0, "v-new", 60.0)
	mock.versionNumbers = map[string]float64{"v-old": 3, "v-new": 4}
	mock.tags = []string{"team:web", deployHashTagPrefix + "abc"}
	provider := newWorkerAPITestProvider(t, mock)

	got, err := provider.Promote(context.Background(), canaryTestConfig())
	if err != nil {
		t.Fatal(err)
	}

	if got != "v-new" {
		t.Fatalf("promoted %q, want v-new", got)
	}

	if len(mock.created) != 1 {
		t.Fatalf("expected one deployment, got %v", mock.created)
	}

	versions := canaryCreatedVersions(t, mock, 0)
	if len(versions) != 1 || versions[0]["version_id"] != "v-new" || versions[0]["percentage"] != 100.0 {
		t.Fatalf("expected v-new at 100%%, got %v", versions)
	}

	for _, tag := range mock.tags {
		if strings.HasPrefix(tag, deployHashTagPrefix) {
			t.Fatalf("promote must clear the deploy-hash tag, tags=%v", mock.tags)
		}
	}

	if len(mock.tags) != 1 || mock.tags[0] != "team:web" {
		t.Fatalf("user tags must be preserved, tags=%v", mock.tags)
	}
}

func TestWorkerAlreadyAtHash_RequiresSingleLiveVersion(t *testing.T) {
	tags := []string{deployHashTagPrefix + "h1"}

	cases := map[string]struct {
		deployments []map[string]any
		hash        string
		want        bool
	}{
		"matching hash, 100% live":   {canaryDeploymentSplit("v1", 100.0), "h1", true},
		"matching hash, canary live": {canaryDeploymentSplit("v1", 90.0, "v2", 10.0), "h1", false},
		"different hash":             {canaryDeploymentSplit("v1", 100.0), "h2", false},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			mock := newWorkerAPIMock()
			mock.deployments = testCase.deployments
			mock.tags = tags

			provider := newWorkerAPITestProvider(t, mock)
			if got := provider.workerAlreadyAtHash(context.Background(), "app", testCase.hash); got != testCase.want {
				t.Fatalf("workerAlreadyAtHash = %v, want %v", got, testCase.want)
			}
		})
	}
}

func TestCommitPendingRelease_OnlyOnce(t *testing.T) {
	provider := new(CloudflareProvider)
	provider.log = shared.PackageLogger("test", "")
	provider.pendingRelease = &pendingR2Release{bucket: "b", version: "v1"}
	provider.commitPendingRelease(context.Background()) // r2s3 nil: prune is a no-op.

	if provider.pendingRelease != nil {
		t.Fatal("pending release must be consumed after commit")
	}
}

func TestRollback_ClearsDeployHashTag(t *testing.T) {
	mock := newWorkerAPIMock()
	mock.deployments = []map[string]any{
		{"id": "dep-2", "versions": []map[string]any{{"version_id": "v2", "percentage": 100.0}}},
		{"id": "dep-1", "versions": []map[string]any{{"version_id": "v1", "percentage": 100.0}}},
	}
	mock.tags = []string{deployHashTagPrefix + "hash-of-v2"}

	provider := newWorkerAPITestProvider(t, mock)

	err := provider.Rollback(context.Background(), canaryTestConfig(), core.RollbackOptions{Steps: 1, ToCommit: ""})
	if err != nil {
		t.Fatal(err)
	}

	if len(mock.created) != 1 {
		t.Fatalf("expected one rollback deployment, got %v", mock.created)
	}

	if versionID := canaryCreatedVersions(t, mock, 0)[0]["version_id"]; versionID != "v1" {
		t.Fatalf("rolled back to %v, want v1", versionID)
	}
	// Re-shipping the v2 build must not be skipped as "unchanged" now that v1 serves.
	if len(mock.tags) != 0 {
		t.Fatalf("rollback must clear the deploy-hash tag, tags=%v", mock.tags)
	}
}
