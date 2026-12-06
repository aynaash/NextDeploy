package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// newTestImage returns a width×height image filled with a non-uniform pattern
// so a resampler has something real to work on.
func newTestImage(width, height int) image.Image {
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		for x := range width {
			img.Set(x, y, color.RGBA{R: uint8(x % 256), G: uint8(y % 256), B: 128, A: 255})
		}
	}

	return img
}

// resizeToWidth must scale to the requested width and derive the height from
// the source aspect ratio — matching the old imaging.Resize(w, 0) contract.
func TestResizeToWidth_PreservesAspectRatio(t *testing.T) {
	t.Parallel()

	src := newTestImage(200, 100) // 2:1

	got := resizeToWidth(src, 50)
	if bounds := got.Bounds(); bounds.Dx() != 50 || bounds.Dy() != 25 {
		t.Errorf("resizeToWidth(200x100, 50) = %dx%d, want 50x25", bounds.Dx(), bounds.Dy())
	}
}

// A target width that would round the height below 1px must still yield a
// valid (≥1px tall) image rather than an empty/zero-height one.
func TestResizeToWidth_ClampsTinyHeight(t *testing.T) {
	t.Parallel()

	src := newTestImage(1000, 1) // extreme aspect ratio.

	got := resizeToWidth(src, 2)
	if bounds := got.Bounds(); bounds.Dy() < 1 {
		t.Errorf("height clamped to %d, want ≥1", bounds.Dy())
	}
}

// Non-positive widths and degenerate sources are passed through untouched, so
// the caller's `if width > 0` guard and any zero-area input stay safe.
func TestResizeToWidth_PassThrough(t *testing.T) {
	t.Parallel()

	src := newTestImage(80, 40)
	if got := resizeToWidth(src, 0); got != src {
		t.Error("width 0 should return the source image unchanged")
	}

	if got := resizeToWidth(src, -10); got != src {
		t.Error("negative width should return the source image unchanged")
	}

	empty := image.NewRGBA(image.Rect(0, 0, 0, 0))
	if got := resizeToWidth(empty, 100); got != image.Image(empty) {
		t.Error("zero-area source should return unchanged")
	}
}

func TestAllows_Security(t *testing.T) {
	t.Parallel()

	// 1. When empty, must deny by default.
	empty := testConfig()
	if empty.allows("example.com", "https") {
		t.Error("expected deny by default when no allowed domains are configured")
	}

	// 2. Private, loopback, and metadata IPs must always be blocked.
	wildcard := testConfig("*")
	wildcard.RemotePatterns = []Pattern{{Protocol: "", Hostname: "", Port: "", Pathname: ""}}

	for _, host := range []string{
		"localhost", "localhost:8080", "127.0.0.1", "127.0.0.1:3000", "169.254.169.254",
		"10.0.0.1", "192.168.1.1", "172.16.0.1", "::1",
	} {
		if wildcard.allows(host, "http") || wildcard.allows(host, "https") {
			t.Errorf("expected host %q to be blocked as private/local", host)
		}
	}

	// 3. Non-http/https protocols must be rejected.
	unsplash := testConfig("images.unsplash.com")
	if unsplash.allows("images.unsplash.com", "file") {
		t.Error("expected file:// protocol to be rejected")
	}

	// 4. Configured domain allows matching host, with or without a port.
	if !unsplash.allows("images.unsplash.com", "https") || !unsplash.allows("images.unsplash.com:443", "https") {
		t.Error("expected images.unsplash.com to be allowed")
	}

	if unsplash.allows("malicious.com", "https") {
		t.Error("expected malicious.com to be denied")
	}
}

func TestAllows_DomainWhitespaceAndEmpty(t *testing.T) {
	t.Parallel()

	cfg := testConfig(" a.com ", "", "b.com")
	for host, want := range map[string]bool{"a.com": true, "b.com": true, "c.com": false, "": false} {
		if got := cfg.domainAllowed(host); got != want {
			t.Errorf("domainAllowed(%q) = %v, want %v", host, got, want)
		}
	}
}

func TestAllows_RemotePatterns(t *testing.T) {
	t.Parallel()

	cfg := testConfig()
	cfg.RemotePatterns = []Pattern{
		{Protocol: "https", Hostname: "*.cdn.example.com", Port: "", Pathname: ""},
		{Protocol: "", Hostname: "img.example.org", Port: "", Pathname: ""},
	}

	cases := []struct {
		host, scheme string
		want         bool
	}{
		{"a.cdn.example.com", "https", true},
		{"a.cdn.example.com", "http", false},
		{"cdn.example.com", "https", false},
		{"img.example.org", "http", true},
		{"img.example.org", "https", true},
		{"other.example.org", "https", false},
	}
	for _, testCase := range cases {
		if got := cfg.allows(testCase.host, testCase.scheme); got != testCase.want {
			t.Errorf("allows(%q, %q) = %v, want %v", testCase.host, testCase.scheme, got, testCase.want)
		}
	}
}

func TestMatchHostname(t *testing.T) {
	t.Parallel()

	cases := []struct {
		host, pattern string
		want          bool
	}{
		{"a.example.com", "*.example.com", true},
		{"a.b.example.com", "*.example.com", true},
		{"example.com", "*.example.com", false},
		{"evilexample.com", "*.example.com", false},
		{"example.com", "example.com", true},
		{"www.example.com", "example.com", false},
	}
	for _, testCase := range cases {
		if got := matchHostname(testCase.host, testCase.pattern); got != testCase.want {
			t.Errorf("matchHostname(%q, %q) = %v, want %v", testCase.host, testCase.pattern, got, testCase.want)
		}
	}
}

func TestLoadImageConfig(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		env         map[string]string
		wantDomains []string
		wantSizes   []int
		wantFormats []string
	}{
		{
			name:        "empty env gets default sizes",
			env:         map[string]string{},
			wantDomains: nil,
			wantSizes:   defaultDeviceSizes(),
			wantFormats: nil,
		},
		{
			name: "json config wins",
			env: map[string]string{
				envImageConfig:    `{"allowed_domains":["a.com"],"device_sizes":[100,200],"formats":["image/webp"]}`,
				envAllowedDomains: "legacy.com",
			},
			wantDomains: []string{"a.com"},
			wantSizes:   []int{100, 200},
			wantFormats: []string{"image/webp"},
		},
		{
			name:        "legacy domains fill in",
			env:         map[string]string{envAllowedDomains: "a.com,b.com"},
			wantDomains: []string{"a.com", "b.com"},
			wantSizes:   defaultDeviceSizes(),
			wantFormats: nil,
		},
		{
			name:        "bad json is ignored",
			env:         map[string]string{envImageConfig: "{not json", envAllowedDomains: "a.com"},
			wantDomains: []string{"a.com"},
			wantSizes:   defaultDeviceSizes(),
			wantFormats: nil,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			cfg := loadImageConfig(func(key string) string { return testCase.env[key] })

			if !slices.Equal(cfg.AllowedDomains, testCase.wantDomains) {
				t.Errorf("AllowedDomains = %v, want %v", cfg.AllowedDomains, testCase.wantDomains)
			}

			if !slices.Equal(cfg.DeviceSizes, testCase.wantSizes) {
				t.Errorf("DeviceSizes = %v, want %v", cfg.DeviceSizes, testCase.wantSizes)
			}

			if !slices.Equal(cfg.Formats, testCase.wantFormats) {
				t.Errorf("Formats = %v, want %v", cfg.Formats, testCase.wantFormats)
			}
		})
	}
}

func TestQueryInt(t *testing.T) {
	t.Parallel()

	for raw, want := range map[string]int{"": 0, "640": 640, "abc": 0, "-5": -5, "1.5": 0} {
		if got := queryInt(raw); got != want {
			t.Errorf("queryInt(%q) = %d, want %d", raw, got, want)
		}
	}
}

func TestErrResponse(t *testing.T) {
	t.Parallel()

	resp := errResponse(http.StatusTeapot, "nope")
	if resp.StatusCode != http.StatusTeapot || resp.Body != "nope" || resp.Headers[headerContentType] != "text/plain" {
		t.Fatalf("errResponse = %+v", resp)
	}
}

var (
	errFakeGet    = errors.New("no such key")
	errFakeClose  = errors.New("close failed")
	errFakeRead   = errors.New("read failed")
	errFakePrev   = errors.New("previous failure")
	errFakeConfig = errors.New("no credentials")
	errFakeLookup = errors.New("lookup failed")
	errFakeDown   = errors.New("first address down")
)

// fakeObjects is an objectGetter that serves one object from memory.
type fakeObjects struct {
	body     []byte
	err      error
	closeErr error
	gotInput *s3.GetObjectInput
}

func (f *fakeObjects) GetObject(
	_ context.Context, params *s3.GetObjectInput, _ ...func(*s3.Options),
) (*s3.GetObjectOutput, error) {
	f.gotInput = params
	if f.err != nil {
		return nil, f.err
	}

	return &s3.GetObjectOutput{Body: &closeErrBody{Reader: bytes.NewReader(f.body), err: f.closeErr}}, nil
}

type closeErrBody struct {
	io.Reader

	err error
}

func (b *closeErrBody) Close() error { return b.err }

func newBucketOptimizer(objects objectGetter) *optimizer {
	cfg := testConfig()
	opt := newOptimizer(&cfg, "src-bucket", objects)

	return opt
}

func jpegBytes(t *testing.T, width, height int) []byte {
	t.Helper()

	var buf bytes.Buffer

	err := jpeg.Encode(&buf, newTestImage(width, height), nil)
	if err != nil {
		t.Fatal(err)
	}

	return buf.Bytes()
}

func TestFetchFromBucket(t *testing.T) {
	t.Parallel()

	t.Run("not initialized", func(t *testing.T) {
		t.Parallel()

		opt := newBucketOptimizer(nil)

		_, _, err := opt.fetchImage(context.Background(), "/a.png")
		if !errors.Is(err, errS3NotInitialized) {
			t.Fatalf("err = %v, want errS3NotInitialized", err)
		}
	})

	t.Run("get error", func(t *testing.T) {
		t.Parallel()

		opt := newBucketOptimizer(&fakeObjects{body: nil, err: errFakeGet, closeErr: nil, gotInput: nil})

		_, _, err := opt.fetchImage(context.Background(), "/a.png")
		if !errors.Is(err, errFakeGet) {
			t.Fatalf("err = %v, want errFakeGet", err)
		}
	})

	t.Run("decode error", func(t *testing.T) {
		t.Parallel()

		opt := newBucketOptimizer(&fakeObjects{body: []byte("not an image"), err: nil, closeErr: nil, gotInput: nil})

		_, _, err := opt.fetchImage(context.Background(), "/a.png")
		if !errors.Is(err, image.ErrFormat) {
			t.Fatalf("err = %v, want image.ErrFormat", err)
		}
	})

	t.Run("close error is reported", func(t *testing.T) {
		t.Parallel()

		opt := newBucketOptimizer(&fakeObjects{body: pngBytes(t, 2, 2), err: nil, closeErr: errFakeClose, gotInput: nil})

		_, _, err := opt.fetchImage(context.Background(), "/a.png")
		if !errors.Is(err, errFakeClose) {
			t.Fatalf("err = %v, want errFakeClose", err)
		}
	})

	t.Run("success uses bucket and trimmed key", func(t *testing.T) {
		t.Parallel()

		objects := &fakeObjects{body: pngBytes(t, 3, 2), err: nil, closeErr: nil, gotInput: nil}
		opt := newBucketOptimizer(objects)

		img, format, err := opt.fetchImage(context.Background(), "/_next/static/a.png")
		if err != nil {
			t.Fatalf("fetchImage: %v", err)
		}

		if format != formatPNG || img.Bounds().Dx() != 3 {
			t.Fatalf("format %q width %d, want png 3", format, img.Bounds().Dx())
		}

		if aws.ToString(objects.gotInput.Bucket) != "src-bucket" || aws.ToString(objects.gotInput.Key) != "_next/static/a.png" {
			t.Fatalf("GetObject input = %s/%s", aws.ToString(objects.gotInput.Bucket), aws.ToString(objects.gotInput.Key))
		}
	})
}

func TestFetchImage_BadURL(t *testing.T) {
	t.Parallel()

	_, _, err := newBucketOptimizer(nil).fetchImage(context.Background(), "http://[::1")
	if err == nil {
		t.Fatal("want a parse error")
	}
}

// remoteOptimizer points images.example.com at server and allows it.
func remoteOptimizer(server *httptest.Server) *optimizer {
	cfg := testConfig("images.example.com")

	return newTestOptimizer(&cfg, dialTo(server.Listener.Addr().String()), time.Second)
}

func remoteURL(t *testing.T, server *httptest.Server, path string) string {
	t.Helper()

	return "http://images.example.com:" + mustURL(t, server.URL).Port() + path
}

func TestFetchRemote(t *testing.T) {
	t.Parallel()

	pixel := pngBytes(t, 4, 4)
	mux := http.NewServeMux()
	mux.HandleFunc("/ok.png", func(writer http.ResponseWriter, _ *http.Request) {
		_, writeErr := writer.Write(pixel)
		if writeErr != nil {
			t.Errorf("write: %v", writeErr)
		}
	})
	mux.HandleFunc("/garbage", func(writer http.ResponseWriter, _ *http.Request) {
		_, writeErr := writer.Write([]byte("garbage"))
		if writeErr != nil {
			t.Errorf("write: %v", writeErr)
		}
	})
	mux.HandleFunc("/hop", func(writer http.ResponseWriter, req *http.Request) {
		http.Redirect(writer, req, "/ok.png", http.StatusFound)
	})
	mux.HandleFunc("/escape", func(writer http.ResponseWriter, req *http.Request) {
		http.Redirect(writer, req, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
	})

	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	cases := []struct {
		name    string
		url     string
		wantErr error
	}{
		{"ok", remoteURL(t, server, "/ok.png"), nil},
		{"same-host redirect", remoteURL(t, server, "/hop"), nil},
		{"redirect to metadata", remoteURL(t, server, "/escape"), errRedirectBlocked},
		{"upstream 404", remoteURL(t, server, "/missing"), errUpstreamStatus},
		{"not an image", remoteURL(t, server, "/garbage"), image.ErrFormat},
		{"not allowed", "http://other.example.com/ok.png", errDomainNotPermitted},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			img, _, err := remoteOptimizer(server).fetchImage(context.Background(), testCase.url)
			if testCase.wantErr == nil {
				if err != nil || img.Bounds().Dx() != 4 {
					t.Fatalf("fetchImage = %v, %v; want a 4px image", img, err)
				}

				return
			}

			if !errors.Is(err, testCase.wantErr) {
				t.Fatalf("err = %v, want %v", err, testCase.wantErr)
			}
		})
	}
}

func TestCheckRedirect(t *testing.T) {
	t.Parallel()

	cfg := testConfig("a.com")
	allowed := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "https://a.com/x", http.NoBody)
	blocked := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "https://b.com/x", http.NoBody)

	err := checkRedirect(&cfg, allowed, make([]*http.Request, maxRedirects-1))
	if err != nil {
		t.Fatalf("allowed hop: %v", err)
	}

	err = checkRedirect(&cfg, allowed, make([]*http.Request, maxRedirects))
	if !errors.Is(err, errTooManyRedirects) {
		t.Fatalf("err = %v, want errTooManyRedirects", err)
	}

	err = checkRedirect(&cfg, blocked, nil)
	if !errors.Is(err, errRedirectBlocked) {
		t.Fatalf("err = %v, want errRedirectBlocked", err)
	}
}

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

func TestReadCapped(t *testing.T) {
	t.Parallel()

	data, err := readCapped(strings.NewReader("12345"), 5)
	if err != nil || string(data) != "12345" {
		t.Fatalf("at limit: %q, %v", data, err)
	}

	_, err = readCapped(strings.NewReader("123456"), 5)
	if !errors.Is(err, errImageTooLarge) {
		t.Fatalf("over limit: err = %v, want errImageTooLarge", err)
	}

	_, err = readCapped(errReader{err: errFakeRead}, 5)
	if !errors.Is(err, errFakeRead) {
		t.Fatalf("read error: err = %v, want errFakeRead", err)
	}
}

func TestCloseBody(t *testing.T) {
	t.Parallel()

	err := closeBody(&closeErrBody{Reader: nil, err: nil}, nil)
	if err != nil {
		t.Fatalf("clean close: %v", err)
	}

	err = closeBody(&closeErrBody{Reader: nil, err: nil}, errFakePrev)
	if !errors.Is(err, errFakePrev) {
		t.Fatalf("err = %v, want errFakePrev kept", err)
	}

	err = closeBody(&closeErrBody{Reader: nil, err: errFakeClose}, errFakePrev)
	if !errors.Is(err, errFakePrev) || !errors.Is(err, errFakeClose) {
		t.Fatalf("err = %v, want both errors", err)
	}
}

func TestEncodeImage(t *testing.T) {
	t.Parallel()

	img := newTestImage(8, 8)

	body, contentType, err := encodeImage(img, formatPNG, defaultQuality)
	if err != nil || contentType != mimePNG || len(body) == 0 {
		t.Fatalf("png: %d bytes, %q, %v", len(body), contentType, err)
	}

	body, contentType, err = encodeImage(img, "jpeg", defaultQuality)
	if err != nil || contentType != mimeJPEG || len(body) == 0 {
		t.Fatalf("jpeg: %d bytes, %q, %v", len(body), contentType, err)
	}

	empty := image.NewRGBA(image.Rect(0, 0, 0, 0))

	_, _, err = encodeImage(empty, formatPNG, defaultQuality)
	if err == nil {
		t.Fatal("png: want an error for a zero-size image")
	}

	tooWide := image.NewGray(image.Rect(0, 0, 1<<16, 1))

	_, _, err = encodeImage(tooWide, "jpeg", defaultQuality)
	if err == nil {
		t.Fatal("jpeg: want an error for an image wider than 65535px")
	}
}

func lambdaRequest(params map[string]string) *events.APIGatewayV2HTTPRequest {
	return &events.APIGatewayV2HTTPRequest{QueryStringParameters: params}
}

func TestHandle(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		objects     objectGetter
		params      map[string]string
		wantStatus  int
		wantType    string
		wantWidth   int
		wantMessage string
	}{
		{
			name: "missing url", objects: nil, params: map[string]string{},
			wantStatus: http.StatusBadRequest, wantType: "text/plain", wantWidth: 0, wantMessage: "Missing 'url' parameter",
		},
		{
			name: "width not in device sizes", objects: nil, params: map[string]string{"url": "/a.png", "w": "123"},
			wantStatus: http.StatusBadRequest, wantType: "text/plain", wantWidth: 0, wantMessage: "Invalid width 123",
		},
		{
			name: "fetch failure", objects: nil, params: map[string]string{"url": "/a.png"},
			wantStatus: http.StatusNotFound, wantType: "text/plain", wantWidth: 0, wantMessage: "could not fetch image",
		},
		{
			name:       "png resized",
			objects:    &fakeObjects{body: pngBytes(t, 1280, 640), err: nil, closeErr: nil, gotInput: nil},
			params:     map[string]string{"url": "/a.png", "w": "640"},
			wantStatus: http.StatusOK, wantType: mimePNG, wantWidth: 640, wantMessage: "",
		},
		{
			name:       "jpeg at original size with bad quality",
			objects:    &fakeObjects{body: jpegBytes(t, 30, 20), err: nil, closeErr: nil, gotInput: nil},
			params:     map[string]string{"url": "/a.jpg", "q": "x"},
			wantStatus: http.StatusOK, wantType: mimeJPEG, wantWidth: 30, wantMessage: "",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			resp, err := newBucketOptimizer(testCase.objects).handle(context.Background(), lambdaRequest(testCase.params))
			if err != nil {
				t.Fatalf("handle returned error: %v", err)
			}

			if resp.StatusCode != testCase.wantStatus || resp.Headers[headerContentType] != testCase.wantType {
				t.Fatalf("status %d type %q, want %d %q", resp.StatusCode, resp.Headers[headerContentType],
					testCase.wantStatus, testCase.wantType)
			}

			if testCase.wantStatus != http.StatusOK {
				if resp.Body != testCase.wantMessage {
					t.Fatalf("body %q, want %q", resp.Body, testCase.wantMessage)
				}

				return
			}

			assertImageBody(t, &resp, testCase.wantWidth)
		})
	}
}

func assertImageBody(t *testing.T, resp *events.APIGatewayV2HTTPResponse, wantWidth int) {
	t.Helper()

	if !resp.IsBase64Encoded || resp.Headers[headerCacheControl] != cacheImmutable {
		t.Fatalf("base64=%v cache=%q", resp.IsBase64Encoded, resp.Headers[headerCacheControl])
	}

	raw, err := base64.StdEncoding.DecodeString(resp.Body)
	if err != nil {
		t.Fatalf("decode base64: %v", err)
	}

	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("decode image: %v", err)
	}

	if img.Bounds().Dx() != wantWidth {
		t.Fatalf("width %d, want %d", img.Bounds().Dx(), wantWidth)
	}
}

func TestNewS3Client(t *testing.T) {
	t.Parallel()

	failing := func(context.Context) (aws.Config, error) { return aws.Config{}, errFakeConfig }
	if got := newS3Client(context.Background(), failing); got != nil {
		t.Fatal("got a client, want nil on config error")
	}

	working := func(context.Context) (aws.Config, error) { return aws.Config{Region: "us-east-1"}, nil }
	if got := newS3Client(context.Background(), working); got == nil {
		t.Fatal("got nil, want an S3 client")
	}
}

// handle takes the API Gateway event by pointer; the Lambda runtime must still
// decode a JSON payload into it.
func TestHandle_ThroughLambdaRuntime(t *testing.T) {
	t.Parallel()

	handler := lambda.NewHandler(newBucketOptimizer(nil).handle)

	out, err := handler.Invoke(context.Background(), []byte(`{"queryStringParameters":{"w":"123","url":"/a.png"}}`))
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}

	var resp events.APIGatewayV2HTTPResponse

	err = json.Unmarshal(out, &resp)
	if err != nil {
		t.Fatalf("decode response: %v", err)
	}

	if resp.StatusCode != http.StatusBadRequest || resp.Body != "Invalid width 123" {
		t.Fatalf("got %d %q, want 400 Invalid width 123", resp.StatusCode, resp.Body)
	}
}

// loadDefaultAWSConfig only reads the environment and shared config files, so
// it can be exercised offline by pointing those at a temp dir.
func TestLoadDefaultAWSConfig(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config")

	err := os.WriteFile(configPath, []byte("[default]\nregion = eu-west-1\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("AWS_CONFIG_FILE", configPath)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(dir, "credentials"))
	t.Setenv("AWS_REGION", "")
	t.Setenv("AWS_DEFAULT_REGION", "")
	t.Setenv("AWS_PROFILE", "")

	cfg, err := loadDefaultAWSConfig(context.Background())
	if err != nil || cfg.Region != "eu-west-1" {
		t.Fatalf("region %q, err %v; want eu-west-1, nil", cfg.Region, err)
	}

	t.Setenv("AWS_PROFILE", "does-not-exist")

	_, err = loadDefaultAWSConfig(context.Background())
	if err == nil {
		t.Fatal("want an error for a missing profile")
	}
}
