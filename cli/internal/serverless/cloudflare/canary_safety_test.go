package cloudflare

import (
	"context"
	"encoding/json"
	"fmt"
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

func (m *workerAPIMock) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()

		m.requests = append(m.requests, r.Method+" "+r.URL.Path)

		w.Header().Set("Content-Type", "application/json")

		ok := func(result any) {
			body, _ := json.Marshal(map[string]any{"success": true, "errors": []any{}, "messages": []any{}, "result": result})
			_, _ = w.Write(body)
		}
		fail := func(status int) {
			w.WriteHeader(status)
			_, _ = fmt.Fprintf(w, `{"success":false,"errors":[{"code":%d,"message":"mock failure"}],"messages":[],"result":null}`, status)
		}

		path := r.URL.Path
		switch {
		case strings.HasSuffix(path, "/deployments") && r.Method == http.MethodGet:
			if m.listStatus != 0 {
				fail(m.listStatus)

				return
			}

			ok(map[string]any{"deployments": m.deployments})
		case strings.HasSuffix(path, "/deployments") && r.Method == http.MethodPost:
			var body map[string]any

			_ = json.NewDecoder(r.Body).Decode(&body)
			m.created = append(m.created, body)

			ok(map[string]any{"id": "dep-new"})
		case strings.Contains(path, "/versions/") && r.Method == http.MethodGet:
			id := path[strings.LastIndex(path, "/")+1:]

			n, found := m.versionNumbers[id]
			if !found {
				fail(http.StatusNotFound)

				return
			}

			ok(map[string]any{"id": id, "number": n})
		case strings.HasSuffix(path, "/script-settings") && r.Method == http.MethodGet:
			ok(map[string]any{"tags": m.tags})
		case strings.HasSuffix(path, "/script-settings") && r.Method == http.MethodPatch:
			// Settings.Edit sends multipart; pull the tags out of the "settings" part.
			err := r.ParseMultipartForm(1 << 20)
			if err == nil { // #nosec G120 -- in-test mock server, bounded to 1 MiB
				var s struct {
					Tags []string `json:"tags"`
				}
				if v := r.FormValue("settings"); v != "" {
					_ = json.Unmarshal([]byte(v), &s)
					m.tags = s.Tags
				}
			} else {
				var s struct {
					Tags []string `json:"tags"`
				}

				_ = json.NewDecoder(r.Body).Decode(&s)
				m.tags = s.Tags
			}

			ok(map[string]any{"tags": m.tags})
		default:
			t.Errorf("unexpected request %s %s", r.Method, path)
			fail(http.StatusNotImplemented)
		}
	})
}

func (m *workerAPIMock) hit(substr string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()

	for _, r := range m.requests {
		if strings.Contains(r, substr) {
			return true
		}
	}

	return false
}

func newWorkerAPITestProvider(t *testing.T, m *workerAPIMock) *CloudflareProvider {
	t.Helper()
	srv := httptest.NewServer(m.handler(t))
	t.Cleanup(srv.Close)

	return &CloudflareProvider{
		log:       shared.PackageLogger("test", ""),
		cf:        cloudflare.NewClient(option.WithBaseURL(srv.URL+"/"), option.WithAPIToken("test-token"), option.WithMaxRetries(0)),
		accountID: "acc123",
	}
}

func split(pairs ...any) []map[string]any {
	var versions []map[string]any
	for i := 0; i+1 < len(pairs); i += 2 {
		versions = append(versions, map[string]any{"version_id": pairs[i], "percentage": pairs[i+1]})
	}

	return []map[string]any{{"id": "dep-1", "versions": versions}}
}

func TestDeployCanaryVersion_ListErrorAborts(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusInternalServerError} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			m := &workerAPIMock{listStatus: status}
			p := newWorkerAPITestProvider(t, m)

			fallback, err := p.deployCanaryVersion(context.Background(), "app", "unused.mjs", nil, "worker.mjs", workers.ScriptUpdateParamsMetadata{}, 5)
			if err == nil || fallback {
				t.Fatalf("status %d must abort the canary, got fallback=%v err=%v", status, fallback, err)
			}

			if m.hit("/versions") || len(m.created) != 0 {
				t.Fatalf("nothing may be uploaded or deployed after a failed list; requests=%v", m.requests)
			}
		})
	}
}

func TestDeployCanaryVersion_NoDeploymentFallsBackToFull(t *testing.T) {
	for name, m := range map[string]*workerAPIMock{
		"404":   {listStatus: http.StatusNotFound},
		"empty": {deployments: []map[string]any{}},
	} {
		t.Run(name, func(t *testing.T) {
			p := newWorkerAPITestProvider(t, m)

			fallback, err := p.deployCanaryVersion(context.Background(), "app", "unused.mjs", nil, "worker.mjs", workers.ScriptUpdateParamsMetadata{}, 5)
			if err != nil || !fallback {
				t.Fatalf("a Worker with no deployment should fall back to a full upload, got fallback=%v err=%v", fallback, err)
			}
		})
	}
}

func TestPromote_AdvancesNewestVersionNotLowestPercentage(t *testing.T) {
	m := &workerAPIMock{
		deployments:    split("v-old", 40.0, "v-new", 60.0),
		versionNumbers: map[string]float64{"v-old": 3, "v-new": 4},
		tags:           []string{"team:web", deployHashTagPrefix + "abc"},
	}
	p := newWorkerAPITestProvider(t, m)

	got, err := p.Promote(context.Background(), &config.NextDeployConfig{App: config.AppConfig{Name: "myapp"}})
	if err != nil {
		t.Fatal(err)
	}

	if got != "v-new" {
		t.Fatalf("promoted %q, want v-new", got)
	}

	if len(m.created) != 1 {
		t.Fatalf("expected one deployment, got %v", m.created)
	}

	versions := m.created[0]["versions"].([]any)

	only := versions[0].(map[string]any)
	if len(versions) != 1 || only["version_id"] != "v-new" || only["percentage"] != 100.0 {
		t.Fatalf("expected v-new at 100%%, got %v", versions)
	}

	for _, tag := range m.tags {
		if strings.HasPrefix(tag, deployHashTagPrefix) {
			t.Fatalf("promote must clear the deploy-hash tag, tags=%v", m.tags)
		}
	}

	if len(m.tags) != 1 || m.tags[0] != "team:web" {
		t.Fatalf("user tags must be preserved, tags=%v", m.tags)
	}
}

func TestWorkerAlreadyAtHash_RequiresSingleLiveVersion(t *testing.T) {
	tags := []string{deployHashTagPrefix + "h1"}

	cases := map[string]struct {
		deployments []map[string]any
		hash        string
		want        bool
	}{
		"matching hash, 100% live":   {split("v1", 100.0), "h1", true},
		"matching hash, canary live": {split("v1", 90.0, "v2", 10.0), "h1", false},
		"different hash":             {split("v1", 100.0), "h2", false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			m := &workerAPIMock{deployments: tc.deployments, tags: tags}

			p := newWorkerAPITestProvider(t, m)
			if got := p.workerAlreadyAtHash(context.Background(), "app", tc.hash); got != tc.want {
				t.Fatalf("workerAlreadyAtHash = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCommitPendingRelease_OnlyOnce(t *testing.T) {
	p := &CloudflareProvider{log: shared.PackageLogger("test", "")}
	p.pendingRelease = &pendingR2Release{bucket: "b", version: "v1"}
	p.commitPendingRelease(context.Background()) // r2s3 nil: prune is a no-op.

	if p.pendingRelease != nil {
		t.Fatal("pending release must be consumed after commit")
	}
}

func TestRollback_ClearsDeployHashTag(t *testing.T) {
	m := &workerAPIMock{
		deployments: []map[string]any{
			{"id": "dep-2", "versions": []map[string]any{{"version_id": "v2", "percentage": 100.0}}},
			{"id": "dep-1", "versions": []map[string]any{{"version_id": "v1", "percentage": 100.0}}},
		},
		tags: []string{deployHashTagPrefix + "hash-of-v2"},
	}

	p := newWorkerAPITestProvider(t, m)
	err := p.Rollback(context.Background(), &config.NextDeployConfig{App: config.AppConfig{Name: "myapp"}}, core.RollbackOptions{Steps: 1})
	if err != nil {
		t.Fatal(err)
	}

	if len(m.created) != 1 {
		t.Fatalf("expected one rollback deployment, got %v", m.created)
	}

	if v := m.created[0]["versions"].([]any)[0].(map[string]any)["version_id"]; v != "v1" {
		t.Fatalf("rolled back to %v, want v1", v)
	}
	// Re-shipping the v2 build must not be skipped as "unchanged" now that v1 serves.
	if len(m.tags) != 0 {
		t.Fatalf("rollback must clear the deploy-hash tag, tags=%v", m.tags)
	}
}
