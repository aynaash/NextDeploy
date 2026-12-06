package cloudflare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/workers"

	"github.com/aynaash/nextdeploy/shared/config"
)

// canaryWorkerFake serves the Workers deployments and versions endpoints.
// Script-settings calls (deploy-hash invalidation) get a 404, which the code
// under test only logs.
type canaryWorkerFake struct {
	mu               sync.Mutex
	listStatus       int                // non-zero: deployments list fails with this status.
	deployStatus     int                // non-zero: creating a deployment fails with this status.
	deployments      []map[string]any   // GET .../deployments result (newest first).
	versionNumbers   map[string]float64 // GET .../versions/<id> → number; missing → 404.
	createdBodies    []map[string]any   // POST .../deployments bodies.
	requestedVersion []string           // version IDs fetched.
}

func newCanaryWorkerFake(deployments []map[string]any, numbers map[string]float64) *canaryWorkerFake {
	return &canaryWorkerFake{
		mu:               sync.Mutex{},
		listStatus:       0,
		deployStatus:     0,
		deployments:      deployments,
		versionNumbers:   numbers,
		createdBodies:    nil,
		requestedVersion: nil,
	}
}

func (f *canaryWorkerFake) ServeHTTP(writer http.ResponseWriter, req *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	path := req.URL.Path

	switch {
	case strings.HasSuffix(path, "/deployments") && req.Method == http.MethodGet:
		if f.listStatus != 0 {
			writeApplySliceJSON(writer, f.listStatus, applySliceErrorEnvelope(f.listStatus, "list failed"))

			return
		}

		writeApplySliceJSON(writer, http.StatusOK, applySliceSuccessEnvelope(map[string]any{"deployments": f.deployments}))
	case strings.HasSuffix(path, "/deployments") && req.Method == http.MethodPost:
		f.serveCreate(writer, req)
	case strings.Contains(path, "/versions/") && req.Method == http.MethodGet:
		versionID := path[strings.LastIndex(path, "/")+1:]
		f.requestedVersion = append(f.requestedVersion, versionID)

		number, found := f.versionNumbers[versionID]
		if !found {
			writeApplySliceJSON(writer, http.StatusNotFound, applySliceErrorEnvelope(10007, "version not found"))

			return
		}

		writeApplySliceJSON(writer, http.StatusOK, applySliceSuccessEnvelope(map[string]any{"id": versionID, "number": number}))
	default:
		writeApplySliceJSON(writer, http.StatusNotFound, applySliceErrorEnvelope(7003, "no route"))
	}
}

func (f *canaryWorkerFake) serveCreate(writer http.ResponseWriter, req *http.Request) {
	if f.deployStatus != 0 {
		writeApplySliceJSON(writer, f.deployStatus, applySliceErrorEnvelope(f.deployStatus, "deploy failed"))

		return
	}

	var body map[string]any

	err := json.NewDecoder(req.Body).Decode(&body)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusBadRequest)

		return
	}

	f.createdBodies = append(f.createdBodies, body)

	writeApplySliceJSON(writer, http.StatusOK, applySliceSuccessEnvelope(map[string]any{"id": "dep-new"}))
}

func (f *canaryWorkerFake) created() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]map[string]any(nil), f.createdBodies...)
}

// canaryDeployment is a deployments-list result holding one deployment with
// the given version → percentage split.
func canaryDeployment(versions ...map[string]any) []map[string]any {
	return []map[string]any{{"id": "dep-1", "versions": versions}}
}

func canaryVersion(versionID string, percentage float64) map[string]any {
	return map[string]any{"version_id": versionID, "percentage": percentage}
}

func canaryTestConfig() *config.NextDeployConfig {
	cfg := new(config.NextDeployConfig)
	cfg.App.Name = "myapp"

	return cfg
}

func TestSetCanaryPercent(t *testing.T) {
	provider := newApplySliceProvider(nil, "")
	provider.SetCanaryPercent(25)

	if provider.canaryPercent != 25 {
		t.Fatalf("canaryPercent = %d, want 25", provider.canaryPercent)
	}
}

func TestWorkerVersionFileDisposition(t *testing.T) {
	got := workerVersionFileDisposition("worker.mjs")
	if got != `form-data; name="worker.mjs"; filename="worker.mjs"` {
		t.Fatalf("unexpected disposition %q", got)
	}
}

// readWorkerVersionParts parses a multipart body back into disposition →
// (content type, payload).
func readWorkerVersionParts(t *testing.T, body *bytes.Buffer, contentType string) map[string][2]string {
	t.Helper()

	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil || mediaType != "multipart/form-data" {
		t.Fatalf("bad content type %q: %v", contentType, err)
	}

	reader := multipart.NewReader(body, params["boundary"])
	parts := map[string][2]string{}

	for {
		part, nextErr := reader.NextPart()
		if errors.Is(nextErr, io.EOF) {
			return parts
		}

		if nextErr != nil {
			t.Fatalf("next part: %v", nextErr)
		}

		data, readErr := io.ReadAll(part)
		if readErr != nil {
			t.Fatalf("read part: %v", readErr)
		}

		parts[part.Header.Get("Content-Disposition")] = [2]string{part.Header.Get("Content-Type"), string(data)}
	}
}

func TestBuildWorkerVersionMultipart_PartsAndOrder(t *testing.T) {
	dir := t.TempDir()
	bundle := filepath.Join(dir, "worker.mjs")
	wasm := filepath.Join(dir, "resvg.wasm")

	err := os.WriteFile(bundle, []byte("export default {};"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(wasm, []byte{0x00, 0x61, 0x73, 0x6d}, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	meta := workers.ScriptUpdateParamsMetadata{MainModule: cloudflare.F("worker.mjs")}

	body, contentType, err := buildWorkerVersionMultipart(&meta, bundle, []string{wasm}, "worker.mjs")
	if err != nil {
		t.Fatalf("buildWorkerVersionMultipart: %v", err)
	}

	parts := readWorkerVersionParts(t, body, contentType)
	if len(parts) != 3 {
		t.Fatalf("expected metadata + module + wasm parts, got %v", parts)
	}

	metaPart := parts[`form-data; name="metadata"`]
	if metaPart[0] != "application/json" || !strings.Contains(metaPart[1], `"main_module":"worker.mjs"`) {
		t.Fatalf("bad metadata part: %v", metaPart)
	}

	modulePart := parts[`form-data; name="worker.mjs"; filename="worker.mjs"`]
	if modulePart[0] != "application/javascript+module" || modulePart[1] != "export default {};" {
		t.Fatalf("bad module part: %v", modulePart)
	}

	wasmPart := parts[`form-data; name="resvg.wasm"; filename="resvg.wasm"`]
	if wasmPart[0] != "application/wasm" || wasmPart[1] != "\x00asm" {
		t.Fatalf("bad wasm part: %v", wasmPart)
	}
}

func TestBuildWorkerVersionMultipart_MissingInputs(t *testing.T) {
	dir := t.TempDir()
	bundle := filepath.Join(dir, "worker.mjs")

	err := os.WriteFile(bundle, []byte("export default {};"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name    string
		bundle  string
		wasm    []string
		wantErr string
	}{
		{"missing bundle", filepath.Join(dir, "absent.mjs"), nil, "read worker bundle"},
		{"missing wasm", bundle, []string{filepath.Join(dir, "absent.wasm")}, "read wasm module"},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			var meta workers.ScriptUpdateParamsMetadata

			_, _, buildErr := buildWorkerVersionMultipart(&meta, testCase.bundle, testCase.wasm, "worker.mjs")
			if buildErr == nil || !strings.Contains(buildErr.Error(), testCase.wantErr) {
				t.Fatalf("expected %q error, got %v", testCase.wantErr, buildErr)
			}
		})
	}
}

func TestParseWorkerVersionResponse(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		body       string
		wantID     string
		wantFailed bool
		wantDecode bool
	}{
		{"success", http.StatusOK, `{"success":true,"result":{"id":"v-1"}}`, "v-1", false, false},
		{"http error", http.StatusBadRequest, `{"success":false,"errors":[{"code":1,"message":"bad"}]}`, "", true, false},
		{"redirect status", http.StatusMultipleChoices, `{"success":true,"result":{"id":"v-1"}}`, "", true, false},
		{"success false", http.StatusOK, `{"success":false,"result":{"id":"v-1"}}`, "", true, false},
		{"missing id", http.StatusOK, `{"success":true,"result":{}}`, "", true, false},
		{"not json", http.StatusBadGateway, `<html>bad gateway</html>`, "", false, true},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got, err := parseWorkerVersionResponse(testCase.status, []byte(testCase.body))

			switch {
			case testCase.wantFailed:
				if !errors.Is(err, errWorkerVersionUploadFailed) || !strings.Contains(err.Error(), testCase.body) {
					t.Fatalf("expected an upload-failed error carrying the body, got %v", err)
				}
			case testCase.wantDecode:
				if err == nil || !strings.Contains(err.Error(), "decode version response (HTTP 502)") {
					t.Fatalf("expected a decode error, got %v", err)
				}
			default:
				if err != nil || got != testCase.wantID {
					t.Fatalf("got %q, %v; want %q", got, err, testCase.wantID)
				}
			}
		})
	}
}

func TestPostWorkerVersion_SendsAuthAndParsesID(t *testing.T) {
	var gotAuth, gotType, gotBody string

	srv := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		gotAuth = req.Header.Get("Authorization")
		gotType = req.Header.Get("Content-Type")

		raw, err := io.ReadAll(req.Body)
		if err != nil {
			http.Error(writer, err.Error(), http.StatusBadRequest)

			return
		}

		gotBody = string(raw)

		writeApplySliceJSON(writer, http.StatusOK, applySliceSuccessEnvelope(map[string]any{"id": "v-42"}))
	}))
	t.Cleanup(srv.Close)

	provider := newApplySliceProvider(nil, "secret-token")

	versionID, err := provider.postWorkerVersion(context.Background(), srv.URL, strings.NewReader("payload"), "multipart/form-data; boundary=x")
	if err != nil {
		t.Fatalf("postWorkerVersion: %v", err)
	}

	if versionID != "v-42" {
		t.Fatalf("got %q, want v-42", versionID)
	}

	if gotAuth != "Bearer secret-token" || gotType != "multipart/form-data; boundary=x" || gotBody != "payload" {
		t.Fatalf("unexpected request: auth=%q type=%q body=%q", gotAuth, gotType, gotBody)
	}
}

func TestPostWorkerVersion_Errors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writeApplySliceJSON(writer, http.StatusForbidden, applySliceErrorEnvelope(10000, "auth error"))
	}))
	t.Cleanup(srv.Close)

	provider := newApplySliceProvider(nil, "t")

	_, err := provider.postWorkerVersion(context.Background(), srv.URL, strings.NewReader(""), "x")
	if !errors.Is(err, errWorkerVersionUploadFailed) {
		t.Fatalf("expected errWorkerVersionUploadFailed, got %v", err)
	}

	_, err = provider.postWorkerVersion(context.Background(), "://bad-url", strings.NewReader(""), "x")
	if err == nil || !strings.Contains(err.Error(), "build version upload request") {
		t.Fatalf("expected a request-build error, got %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err = provider.postWorkerVersion(ctx, srv.URL, strings.NewReader(""), "x")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("a canceled context must abort the upload, got %v", err)
	}
}

func TestUploadWorkerVersionMultipart_MissingBundleFailsBeforeNetwork(t *testing.T) {
	provider := newApplySliceProvider(nil, "t")

	var meta workers.ScriptUpdateParamsMetadata

	_, err := provider.uploadWorkerVersionMultipart(context.Background(), "app",
		filepath.Join(t.TempDir(), "absent.mjs"), nil, "worker.mjs", &meta)
	if err == nil || !strings.Contains(err.Error(), "read worker bundle") {
		t.Fatalf("expected a read error, got %v", err)
	}
}

func TestLiveCanaryBaseVersion(t *testing.T) {
	cases := []struct {
		name        string
		listStatus  int
		deployments []map[string]any
		wantID      string
		wantLive    bool
		wantErr     bool
	}{
		{"not found", http.StatusNotFound, nil, "", false, false},
		{"forbidden", http.StatusForbidden, nil, "", false, true},
		{"no deployments", 0, []map[string]any{}, "", false, false},
		{"empty versions", 0, canaryDeployment(), "", false, false},
		{"majority version", 0, canaryDeployment(canaryVersion("v-a", 30), canaryVersion("v-b", 70)), "v-b", true, false},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			fake := newCanaryWorkerFake(testCase.deployments, nil)
			fake.listStatus = testCase.listStatus
			provider := newApplySliceServerProvider(t, fake)

			versionID, live, err := provider.liveCanaryBaseVersion(context.Background(), "app")
			if testCase.wantErr {
				if err == nil || !strings.Contains(err.Error(), "refusing to fall back to a 100% rollout") {
					t.Fatalf("expected a refusal error, got %v", err)
				}

				return
			}

			if err != nil || versionID != testCase.wantID || live != testCase.wantLive {
				t.Fatalf("got (%q, %v, %v), want (%q, %v, nil)", versionID, live, err, testCase.wantID, testCase.wantLive)
			}
		})
	}
}

func TestDeployCanaryVersion_UploadFailureDeploysNothing(t *testing.T) {
	fake := newCanaryWorkerFake(canaryDeployment(canaryVersion("v-live", 100)), nil)
	provider := newApplySliceServerProvider(t, fake)

	fallback, err := provider.deployCanaryVersion(context.Background(), "app",
		filepath.Join(t.TempDir(), "absent.mjs"), nil, "worker.mjs", workers.ScriptUpdateParamsMetadata{}, 10)
	if err == nil || fallback || !strings.Contains(err.Error(), "upload canary version") {
		t.Fatalf("expected an upload error without fallback, got fallback=%v err=%v", fallback, err)
	}

	if len(fake.created()) != 0 {
		t.Fatalf("no deployment may be created after a failed upload: %v", fake.created())
	}
}

func TestNewWorkerPercentageDeployment(t *testing.T) {
	fake := newCanaryWorkerFake(nil, nil)
	provider := newApplySliceServerProvider(t, fake)

	err := provider.newWorkerPercentageDeployment(context.Background(), "app", []workers.DeploymentVersionParam{
		{VersionID: cloudflare.F("v-old"), Percentage: cloudflare.F(90.0)},
		{VersionID: cloudflare.F("v-new"), Percentage: cloudflare.F(10.0)},
	})
	if err != nil {
		t.Fatalf("newWorkerPercentageDeployment: %v", err)
	}

	created := fake.created()
	if len(created) != 1 || created[0]["strategy"] != "percentage" {
		t.Fatalf("expected one percentage deployment, got %v", created)
	}

	versions, ok := created[0]["versions"].([]any)
	if !ok || len(versions) != 2 {
		t.Fatalf("expected two versions, got %v", created[0]["versions"])
	}

	fake.deployStatus = http.StatusBadRequest

	err = provider.newWorkerPercentageDeployment(context.Background(), "app", nil)
	if err == nil || !strings.Contains(err.Error(), "new deployment for app") {
		t.Fatalf("expected a wrapped deployment error, got %v", err)
	}
}

func TestPromote_SingleVersionIsAlreadyLive(t *testing.T) {
	fake := newCanaryWorkerFake(canaryDeployment(canaryVersion("v-only", 100)), nil)
	provider := newApplySliceServerProvider(t, fake)

	got, err := provider.Promote(context.Background(), canaryTestConfig())
	if err != nil || got != "v-only" {
		t.Fatalf("got %q, %v; want v-only", got, err)
	}

	if len(fake.created()) != 0 {
		t.Fatalf("a single-version deployment needs no new deployment: %v", fake.created())
	}
}

func TestPromote_ErrorPaths(t *testing.T) {
	splitDeployment := canaryDeployment(canaryVersion("v-old", 90), canaryVersion("v-new", 10))
	bothNumbers := map[string]float64{"v-old": 1, "v-new": 2}

	cases := []struct {
		name         string
		listStatus   int
		deployStatus int
		deployments  []map[string]any
		numbers      map[string]float64
		wantErr      string
		wantSentinel error
	}{
		{"list fails", http.StatusForbidden, 0, nil, nil, "list deployments for", nil},
		{"no deployments", 0, 0, []map[string]any{}, nil, "has no deployments to promote", errPromoteNoDeployments},
		{"version lookup fails", 0, 0, splitDeployment, map[string]float64{"v-old": 1}, "promote: read version v-new", nil},
		{"deploy fails", 0, http.StatusBadRequest, splitDeployment, bothNumbers, "promote version v-new on", nil},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			fake := newCanaryWorkerFake(testCase.deployments, testCase.numbers)
			fake.listStatus = testCase.listStatus
			fake.deployStatus = testCase.deployStatus
			provider := newApplySliceServerProvider(t, fake)

			_, err := provider.Promote(context.Background(), canaryTestConfig())
			if err == nil || !strings.Contains(err.Error(), testCase.wantErr) {
				t.Fatalf("expected error containing %q, got %v", testCase.wantErr, err)
			}

			if testCase.wantSentinel != nil && !errors.Is(err, testCase.wantSentinel) {
				t.Fatalf("expected errors.Is(err, %v), got %v", testCase.wantSentinel, err)
			}
		})
	}
}

func TestPromote_ShiftsAllTrafficToNewestVersion(t *testing.T) {
	fake := newCanaryWorkerFake(
		canaryDeployment(canaryVersion("v-old", 90), canaryVersion("v-new", 10)),
		map[string]float64{"v-old": 1, "v-new": 2},
	)
	provider := newApplySliceServerProvider(t, fake)

	got, err := provider.Promote(context.Background(), canaryTestConfig())
	if err != nil || got != "v-new" {
		t.Fatalf("got %q, %v; want v-new", got, err)
	}

	created := fake.created()
	if len(created) != 1 {
		t.Fatalf("expected one deployment, got %v", created)
	}

	versions, isList := created[0]["versions"].([]any)
	if !isList || len(versions) != 1 {
		t.Fatalf("expected a single 100%% version, got %v", created[0]["versions"])
	}

	only, isObject := versions[0].(map[string]any)
	if !isObject || only["version_id"] != "v-new" || only["percentage"] != 100.0 {
		t.Fatalf("expected v-new at 100%%, got %v", versions[0])
	}
}

func TestPickNewestVersion_Errors(t *testing.T) {
	_, err := pickNewestVersion([]workers.DeploymentVersion{{VersionID: "x"}}, map[string]float64{})
	if !errors.Is(err, errWorkerVersionNumberMissing) || !strings.Contains(err.Error(), "no version number for x") {
		t.Fatalf("expected errWorkerVersionNumberMissing for x, got %v", err)
	}

	_, err = pickNewestVersion(nil, nil)
	if !errors.Is(err, errWorkerDeploymentHasNoVersions) {
		t.Fatalf("expected errWorkerDeploymentHasNoVersions, got %v", err)
	}
}
