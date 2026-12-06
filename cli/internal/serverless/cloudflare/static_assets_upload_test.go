package cloudflare

import (
	"encoding/base64"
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
	"time"

	"github.com/aynaash/nextdeploy/internal/packaging"
	"github.com/aynaash/nextdeploy/shared/config"
)

const staticAssetsTestSessionSuffix = "/workers/scripts/shop-worker/assets-upload-session"

var (
	errStaticAssetsTestRead  = errors.New("read failed")
	errStaticAssetsTestClose = errors.New("close failed")
)

// staticAssetsTestBundle writes files into a temp dir and returns them as
// packaged assets keyed by their S3 key.
func staticAssetsTestBundle(t *testing.T, files map[string]string) []packaging.S3Asset {
	t.Helper()

	dir := t.TempDir()

	assets := make([]packaging.S3Asset, 0, len(files))
	for key, content := range files {
		path := filepath.Join(dir, strings.ReplaceAll(key, "/", "_"))

		err := os.WriteFile(path, []byte(content), 0o600)
		if err != nil {
			t.Fatalf("write %s: %v", path, err)
		}

		assets = append(assets, packaging.S3Asset{LocalPath: path, S3Key: key, CacheControl: "", ContentType: ""})
	}

	return assets
}

func staticAssetsTestHash(t *testing.T, content string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "f")

	err := os.WriteFile(path, []byte(content), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	hash, _, err := hashAssetForWorkers(path)
	if err != nil {
		t.Fatal(err)
	}

	return hash
}

// staticAssetsManifestCapture records the manifest an upload session received.
type staticAssetsManifestCapture struct {
	mu       sync.Mutex
	manifest map[string]workersAssetEntry
}

func (c *staticAssetsManifestCapture) get() map[string]workersAssetEntry {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.manifest
}

// staticAssetsTestSession answers the upload-session call with the given
// buckets and, when capture is non-nil, records the manifest it received.
func staticAssetsTestSession(
	t *testing.T,
	buckets [][]string,
	capture *staticAssetsManifestCapture,
) http.HandlerFunc {
	t.Helper()

	return func(writer http.ResponseWriter, req *http.Request) {
		var body struct {
			Manifest map[string]workersAssetEntry `json:"manifest"`
		}

		err := json.NewDecoder(req.Body).Decode(&body)
		if err != nil {
			t.Errorf("decode session request: %v", err)
		}

		if capture != nil {
			capture.mu.Lock()
			capture.manifest = body.Manifest
			capture.mu.Unlock()
		}

		writer.Header().Set("Content-Type", "application/json")

		err = json.NewEncoder(writer).Encode(map[string]any{
			"success": true, "errors": []any{}, "messages": []any{},
			"result": map[string]any{"jwt": "session-jwt", "buckets": buckets},
		})
		if err != nil {
			t.Errorf("encode session response: %v", err)
		}
	}
}

// staticAssetsUploadRecorder is a fake bucket upload endpoint.
type staticAssetsUploadRecorder struct {
	t         *testing.T
	mu        sync.Mutex
	auth      []string
	fields    map[string]string
	status    int
	responses []string
}

func newStaticAssetsUploadRecorder(t *testing.T, status int, responses ...string) *staticAssetsUploadRecorder {
	t.Helper()

	return &staticAssetsUploadRecorder{
		t: t, mu: sync.Mutex{}, auth: nil, fields: map[string]string{}, status: status, responses: responses,
	}
}

func (r *staticAssetsUploadRecorder) ServeHTTP(writer http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.auth = append(r.auth, req.Header.Get("Authorization"))

	_, params, err := mime.ParseMediaType(req.Header.Get("Content-Type"))
	if err == nil {
		r.recordFields(multipart.NewReader(req.Body, params["boundary"]))
	}

	writer.WriteHeader(r.status)

	if len(r.responses) == 0 {
		return
	}

	_, err = io.WriteString(writer, r.responses[0])
	if err != nil {
		r.t.Errorf("write upload response: %v", err)
	}

	r.responses = r.responses[1:]
}

func (r *staticAssetsUploadRecorder) recordFields(reader *multipart.Reader) {
	for part, partErr := reader.NextPart(); partErr == nil; part, partErr = reader.NextPart() {
		data, err := io.ReadAll(part)
		if err != nil {
			r.t.Errorf("read form field: %v", err)
		}

		r.fields[part.FormName()] = string(data)
	}
}

func newStaticAssetsTestUploader(t *testing.T, recorder *staticAssetsUploadRecorder) *workersAssetsUploader {
	t.Helper()

	srv := httptest.NewServer(recorder)
	t.Cleanup(srv.Close)

	return &workersAssetsUploader{
		httpClient:  &http.Client{Timeout: 5 * time.Second},
		uploadURL:   srv.URL + "/upload?base64=true",
		hashToAsset: nil,
	}
}

func TestStaticAssetsUseWorkers(t *testing.T) {
	t.Parallel()

	withMode := func(mode string) *config.CloudflareConfig {
		cfCfg := new(config.CloudflareConfig)
		cfCfg.StaticAssets = &config.CFStaticAssets{Mode: mode, Binding: "", RunWorkerFirst: nil, NotFoundHandling: ""}

		return cfCfg
	}

	cases := []struct {
		name  string
		cfCfg *config.CloudflareConfig
		want  bool
	}{
		{"nil config", nil, false},
		{"no static assets", new(config.CloudflareConfig), false},
		{"r2 mode", withMode("r2"), false},
		{"workers assets", withMode("workers_assets"), true},
		{"case and space insensitive", withMode("  Workers_Assets "), true},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			if got := staticAssetsUseWorkers(testCase.cfCfg); got != testCase.want {
				t.Errorf("got %v, want %v", got, testCase.want)
			}
		})
	}
}

func TestBuildWorkersAssetsManifest(t *testing.T) {
	t.Parallel()

	assets := staticAssetsTestBundle(t, map[string]string{"/_next/app.js": "js", "favicon.ico": "icon"})

	manifest, hashToAsset, err := buildWorkersAssetsManifest(assets)
	if err != nil {
		t.Fatalf("buildWorkersAssetsManifest: %v", err)
	}

	jsEntry, ok := manifest["/_next/app.js"]
	if !ok || jsEntry.Size != 2 || jsEntry.Hash != staticAssetsTestHash(t, "js") {
		t.Errorf("app.js entry = %+v (present=%v)", jsEntry, ok)
	}

	if _, ok = manifest["/favicon.ico"]; !ok {
		t.Errorf("keys must be /-rooted, got %v", manifest)
	}

	if hashToAsset[jsEntry.Hash].S3Key != "/_next/app.js" {
		t.Errorf("hash index points at %+v", hashToAsset[jsEntry.Hash])
	}

	missing := []packaging.S3Asset{{LocalPath: filepath.Join(t.TempDir(), "nope"), S3Key: "nope", CacheControl: "", ContentType: ""}}

	_, _, err = buildWorkersAssetsManifest(missing)
	if err == nil || !strings.Contains(err.Error(), "hash static asset nope") {
		t.Errorf("missing file: got %v", err)
	}
}

func TestHashAssetForWorkers_MissingFile(t *testing.T) {
	t.Parallel()

	_, _, err := hashAssetForWorkers(filepath.Join(t.TempDir(), "missing.js"))
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("want os.ErrNotExist, got %v", err)
	}
}

func TestUploadWorkersStaticAssets_AllCached(t *testing.T) {
	t.Parallel()

	capture := &staticAssetsManifestCapture{mu: sync.Mutex{}, manifest: nil}
	api := newPlanFakeCFAPI(t).custom(http.MethodPost, staticAssetsTestSessionSuffix, staticAssetsTestSession(t, nil, capture))
	assets := staticAssetsTestBundle(t, map[string]string{"/a.css": "body{}"})

	// The production wrapper is safe to call here: with no buckets to upload it
	// never reaches the real upload endpoint.
	jwt, err := newPlanFakeProvider(t, api).uploadWorkersStaticAssets(t.Context(), "shop-worker", assets)
	if err != nil || jwt != "session-jwt" {
		t.Fatalf("got %q, %v", jwt, err)
	}

	if _, ok := capture.get()["/a.css"]; !ok {
		t.Errorf("session manifest = %v", capture.get())
	}
}

func TestUploadWorkersStaticAssetsWith_UploadsBuckets(t *testing.T) {
	t.Parallel()

	assets := staticAssetsTestBundle(t, map[string]string{"/a.js": "aaa", "/b.js": "bbb", "/c.js": "ccc"})
	hashA, hashB, hashC := staticAssetsTestHash(t, "aaa"), staticAssetsTestHash(t, "bbb"), staticAssetsTestHash(t, "ccc")

	api := newPlanFakeCFAPI(t).custom(http.MethodPost, staticAssetsTestSessionSuffix,
		staticAssetsTestSession(t, [][]string{{hashA, hashB}, {hashC}}, nil))
	recorder := newStaticAssetsUploadRecorder(t, http.StatusCreated,
		`{"success":true,"result":{}}`, `{"success":true,"result":{"jwt":"completion-jwt"}}`)

	jwt, err := newPlanFakeProvider(t, api).uploadWorkersStaticAssetsWith(t.Context(), "shop-worker", assets,
		newStaticAssetsTestUploader(t, recorder))
	if err != nil {
		t.Fatalf("upload: %v", err)
	}

	if jwt != "completion-jwt" {
		t.Errorf("jwt = %q, want completion-jwt", jwt)
	}

	if want := []string{"Bearer session-jwt", "Bearer session-jwt"}; strings.Join(recorder.auth, ",") != strings.Join(want, ",") {
		t.Errorf("auth headers = %v, want %v", recorder.auth, want)
	}

	if got := recorder.fields[hashB]; got != base64.StdEncoding.EncodeToString([]byte("bbb")) {
		t.Errorf("field %s = %q, want base64 of bbb", hashB, got)
	}

	if len(recorder.fields) != len(assets) {
		t.Errorf("uploaded %d fields, want %d", len(recorder.fields), len(assets))
	}
}

func TestUploadWorkersStaticAssetsWith_Errors(t *testing.T) {
	t.Parallel()

	assets := staticAssetsTestBundle(t, map[string]string{"/a.js": "aaa"})
	hashA := staticAssetsTestHash(t, "aaa")

	failedSession := func(writer http.ResponseWriter, _ *http.Request) {
		_, err := io.WriteString(writer, `{"success":false,"errors":[{"code":10021,"message":"bad manifest"}],"result":{}}`)
		if err != nil {
			t.Errorf("write session response: %v", err)
		}
	}

	cases := []struct {
		name     string
		session  http.HandlerFunc
		status   int
		response string
		wantErr  error
		wantText string
	}{
		{
			name: "session rejected", session: failedSession, status: http.StatusOK, response: "",
			wantErr:  errWorkersAssetsSessionFailed,
			wantText: "create workers assets upload session failed: [{Code:10021 Message:bad manifest}]",
		},
		{
			name: "unknown hash requested", session: staticAssetsTestSession(t, [][]string{{"deadbeef"}}, nil), status: http.StatusOK, response: "",
			wantErr: errWorkersAssetsUnknownHash, wantText: "workers assets upload: server requested unknown hash deadbeef",
		},
		{
			name: "upload http error", session: staticAssetsTestSession(t, [][]string{{hashA}}, nil),
			status: http.StatusBadGateway, response: " upstream down \n",
			wantErr: errWorkersAssetsBucketHTTPStatus, wantText: "upload assets bucket 1/1 returned HTTP 502: upstream down",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			api := newPlanFakeCFAPI(t).custom(http.MethodPost, staticAssetsTestSessionSuffix, testCase.session)
			recorder := newStaticAssetsUploadRecorder(t, testCase.status, testCase.response)

			_, err := newPlanFakeProvider(t, api).uploadWorkersStaticAssetsWith(t.Context(), "shop-worker", assets,
				newStaticAssetsTestUploader(t, recorder))
			if !errors.Is(err, testCase.wantErr) {
				t.Fatalf("want %v, got %v", testCase.wantErr, err)
			}

			if err.Error() != testCase.wantText {
				t.Errorf("error text:\n got %q\nwant %q", err.Error(), testCase.wantText)
			}
		})
	}
}

func TestUploadWorkersStaticAssetsWith_SessionTransportError(t *testing.T) {
	t.Parallel()

	api := newPlanFakeCFAPI(t).fail(http.MethodPost, staticAssetsTestSessionSuffix, http.StatusUnauthorized)

	_, err := newPlanFakeProvider(t, api).uploadWorkersStaticAssetsWith(t.Context(), "shop-worker", nil,
		newStaticAssetsTestUploader(t, newStaticAssetsUploadRecorder(t, http.StatusOK)))
	if err == nil || !strings.HasPrefix(err.Error(), "create workers assets upload session: ") {
		t.Fatalf("got %v", err)
	}
}

func TestWorkersAssetsUploader_MissingFileAndBadURL(t *testing.T) {
	t.Parallel()

	uploader := &workersAssetsUploader{
		httpClient:  &http.Client{Timeout: time.Second},
		uploadURL:   "http://127.0.0.1:0/upload",
		hashToAsset: map[string]packaging.S3Asset{"h1": {LocalPath: filepath.Join(t.TempDir(), "gone"), S3Key: "/gone", CacheControl: "", ContentType: ""}},
	}

	_, _, err := uploader.uploadBuckets(t.Context(), "jwt", [][]string{{"h1"}})
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing asset file: got %v", err)
	}

	uploader.hashToAsset = map[string]packaging.S3Asset{}

	_, err = uploader.uploadBucket(t.Context(), "jwt", nil, 0, 1)
	if err == nil || !strings.HasPrefix(err.Error(), "upload assets bucket 1/1: ") {
		t.Errorf("unreachable endpoint: got %v", err)
	}

	uploader.uploadURL = "://bad url"

	_, err = uploader.uploadBucket(t.Context(), "jwt", nil, 0, 1)
	if err == nil || !strings.HasPrefix(err.Error(), "build assets bucket 1 request: ") {
		t.Errorf("bad url: got %v", err)
	}
}

func TestWorkersAssetsResponseJWT(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		`{"success":true,"result":{"jwt":"next"}}`: "next",
		`{"success":true,"result":{}}`:             "",
		`not json`:                                 "",
		``:                                         "",
	}
	for body, want := range cases {
		if got := workersAssetsResponseJWT([]byte(body)); got != want {
			t.Errorf("workersAssetsResponseJWT(%q) = %q, want %q", body, got, want)
		}
	}
}

// staticAssetsTestBody is an io.ReadCloser whose read and close can fail.
type staticAssetsTestBody struct {
	data     string
	offset   int
	readErr  error
	closeErr error
}

func (b *staticAssetsTestBody) Read(buf []byte) (int, error) {
	if b.readErr != nil {
		return 0, b.readErr
	}

	if b.offset >= len(b.data) {
		return 0, io.EOF
	}

	n := copy(buf, b.data[b.offset:])
	b.offset += n

	return n, nil
}

func (b *staticAssetsTestBody) Close() error { return b.closeErr }

func TestReadAndCloseWorkersAssetsResponse(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		body    *staticAssetsTestBody
		want    string
		wantErr error
	}{
		{"ok", &staticAssetsTestBody{data: "payload", offset: 0, readErr: nil, closeErr: nil}, "payload", nil},
		{
			"read error", &staticAssetsTestBody{data: "", offset: 0, readErr: errStaticAssetsTestRead, closeErr: nil},
			"", errStaticAssetsTestRead,
		},
		{
			"close error", &staticAssetsTestBody{data: "x", offset: 0, readErr: nil, closeErr: errStaticAssetsTestClose},
			"", errStaticAssetsTestClose,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			resp := &http.Response{Body: testCase.body}

			got, err := readAndCloseWorkersAssetsResponse(resp)
			if !errors.Is(err, testCase.wantErr) || string(got) != testCase.want {
				t.Errorf("got %q, %v; want %q, %v", got, err, testCase.want, testCase.wantErr)
			}
		})
	}
}
