package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/gif"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
)

// nextImagesJSON is config.images from a Next 16.4.6 build's
// required-server-files.json (the reference app), as the deploy passes it.
const nextImagesJSON = `{"deviceSizes":[640,750,828,1080,1200,1920,2048,3840],` +
	`"imageSizes":[32,48,64,96,128,256,384],"path":"/_next/image","loader":"default","domains":[],` +
	`"formats":["image/webp"],"dangerouslyAllowSVG":false,"localPatterns":[{"pathname":"**","search":""}],` +
	`"remotePatterns":[{"protocol":"https","hostname":"s3.amazonaws.com","pathname":"/my-bucket/**"}],` +
	`"qualities":[75],"unoptimized":false}`

func nextConfigOptimizer(t *testing.T) *optimizer {
	t.Helper()

	cfg := loadImageConfig(func(key string) string {
		if key == envImageConfig {
			return nextImagesJSON
		}

		return ""
	})

	return newOptimizer(&cfg, "src-bucket", nil)
}

func TestLoadImageConfig_NextShapeAndDefaults(t *testing.T) {
	t.Parallel()

	cfg := nextConfigOptimizer(t).cfg
	if !slices.Equal(cfg.ImageSizes, []int{32, 48, 64, 96, 128, 256, 384}) || !slices.Equal(cfg.Qualities, []int{75}) {
		t.Errorf("sizes/qualities = %v %v", cfg.ImageSizes, cfg.Qualities)
	}

	if len(cfg.RemotePatterns) != 1 || cfg.RemotePatterns[0].Pathname == nil ||
		*cfg.RemotePatterns[0].Pathname != "/my-bucket/**" || cfg.RemotePatterns[0].Port != nil {
		t.Errorf("remotePatterns = %+v", cfg.RemotePatterns)
	}

	empty := loadImageConfig(func(string) string { return "" })
	if !slices.Equal(empty.DeviceSizes, defaultDeviceSizes()) || !slices.Equal(empty.ImageSizes, defaultImageSizes()) ||
		!slices.Equal(empty.Qualities, []int{75}) || empty.LocalPatterns != nil {
		t.Errorf("defaults = %+v", empty)
	}

	bad := loadImageConfig(func(string) string { return "{not json" })
	if !slices.Equal(bad.DeviceSizes, defaultDeviceSizes()) {
		t.Errorf("bad json config = %+v", bad)
	}
}

// Regression: only deviceSizes were accepted (w=32..384 got 400), q was
// never checked against images.qualities, and a missing w served the
// original. These are Next 16's own answers.
func TestValidate_MatchesNext(t *testing.T) {
	t.Parallel()

	opt := nextConfigOptimizer(t)
	long := "/" + strings.Repeat("a", maxURLLength)

	for _, testCase := range []struct {
		params map[string]string
		want   string
	}{
		{map[string]string{}, msgURLRequired},
		{map[string]string{"url": long, "w": "640", "q": "75"}, msgURLTooLong},
		{map[string]string{"url": "//evil.com/a.png", "w": "640", "q": "75"}, msgURLProtoRelative},
		{map[string]string{"url": "/_next/image?url=/a.png", "w": "640", "q": "75"}, msgURLRecursive},
		{map[string]string{"url": "/a.png?v=1", "w": "640", "q": "75"}, msgURLNotAllowed},
		{map[string]string{"url": "ftp://s3.amazonaws.com/my-bucket/a.png", "w": "640", "q": "75"}, msgURLInvalid},
		{map[string]string{"url": "https://s3.amazonaws.com/other/a.png", "w": "640", "q": "75"}, msgURLNotAllowed},
		{map[string]string{"url": "/a.png", "q": "75"}, msgWRequired},
		{map[string]string{"url": "/a.png", "w": "-1", "q": "75"}, msgWInvalid},
		{map[string]string{"url": "/a.png", "w": "0", "q": "75"}, msgWInvalid},
		{map[string]string{"url": "/a.png", "w": "16", "q": "75"}, `"w" parameter (width) of 16 is not allowed`},
		{map[string]string{"url": "/a.png", "w": "640"}, msgQRequired},
		{map[string]string{"url": "/a.png", "w": "640", "q": "x"}, msgQInvalid},
		{map[string]string{"url": "/a.png", "w": "640", "q": "0"}, msgQInvalid},
		{map[string]string{"url": "/a.png", "w": "640", "q": "101"}, msgQInvalid},
		{map[string]string{"url": "/a.png", "w": "640", "q": "99"}, `"q" parameter (quality) of 99 is not allowed`},
		{map[string]string{"url": "/a.png", "w": "32", "q": "75"}, ""},
		{map[string]string{"url": "/a.png", "w": "3840", "q": "75"}, ""},
		{map[string]string{"url": "https://s3.amazonaws.com/my-bucket/a/b.png", "w": "64", "q": "75"}, ""},
	} {
		_, got := opt.validate(testCase.params)
		if got != testCase.want {
			t.Errorf("validate(%v) = %q, want %q", testCase.params, got, testCase.want)
		}
	}
}

// globMatch must agree with picomatch's makeRe as Next calls it. The table
// is node_modules/next/dist/compiled/picomatch's own answers (Next 16.4.6).
func TestGlobMatch_AgreesWithPicomatch(t *testing.T) {
	t.Parallel()

	hosts := []struct {
		pattern, subject string
		want             bool
	}{
		{"*.example.com", "a.example.com", true},
		{"*.example.com", "a.b.example.com", true},
		{"*.example.com", "example.com", false},
		{"*.example.com", ".example.com", false},
		{"**.example.com", "a.b.example.com", true},
		{"**.example.com", "example.com", false},
		{"s3.amazonaws.com", "s3.amazonaws.com", true},
		{"s3.amazonaws.com", "s3xamazonaws.com", false},
		{"img-*.cdn.io", "img-1.cdn.io", true},
		{"*", "localhost", true},
		{"a?.com", "ab.com", true},
	}
	for _, testCase := range hosts {
		if got := matchHost(testCase.pattern, testCase.subject); got != testCase.want {
			t.Errorf("host match(%q, %q) = %v, want %v", testCase.pattern, testCase.subject, got, testCase.want)
		}
	}

	paths := []struct {
		pattern, subject string
		want             bool
	}{
		{"/my-bucket/**", "/my-bucket/a.png", true},
		{"/my-bucket/**", "/my-bucket/a/b.png", true},
		{"/my-bucket/**", "/my-bucket", true},
		{"/my-bucket/**", "/my-bucket/", true},
		{"/my-bucket/**", "/other/a.png", false},
		{"/my-bucket/**", "/my-bucket/.hidden/x", true},
		{"/a/*", "/a/b", true},
		{"/a/*", "/a/b/c", false},
		{"/a/*", "/a/", false},
		{"/a/*", "/a/.b", true},
		{"**", "/anything/x", true},
		{"**", "/", true},
		{"/img/*.png", "/img/x.png", true},
		{"/img/*.png", "/img/x.jpg", false},
		{"/a/**/z", "/a/z", true},
		{"/a/**/z", "/a/b/c/z", true},
	}
	for _, testCase := range paths {
		if got := matchPath(testCase.pattern, testCase.subject); got != testCase.want {
			t.Errorf("path match(%q, %q) = %v, want %v", testCase.pattern, testCase.subject, got, testCase.want)
		}
	}
}

// Regression: remotePatterns arrived flattened to hostnames, so a pattern
// for one S3 bucket path allowed every bucket on s3.amazonaws.com, plain
// http and any port.
func TestPatternMatches_FullPattern(t *testing.T) {
	t.Parallel()

	pathname, port, search, empty := "/my-bucket/**", "8443", "?v=1", ""
	bucket := Pattern{Protocol: "https", Hostname: "s3.amazonaws.com", Port: nil, Pathname: &pathname, Search: nil}
	ported := Pattern{Protocol: "https:", Hostname: "**.cdn.example.com", Port: &port, Pathname: nil, Search: &search}
	defaultPort := Pattern{Protocol: "", Hostname: "img.example.com", Port: &empty, Pathname: nil, Search: nil}

	for _, testCase := range []struct {
		pattern *Pattern
		raw     string
		want    bool
	}{
		{&bucket, "https://s3.amazonaws.com/my-bucket/a.png", true},
		{&bucket, "https://s3.amazonaws.com/other-bucket/a.png", false},
		{&bucket, "http://s3.amazonaws.com/my-bucket/a.png", false},
		{&bucket, "https://s3.amazonaws.com:8443/my-bucket/a.png", true},
		{&ported, "https://a.b.cdn.example.com:8443/x.png?v=1", true},
		{&ported, "https://a.cdn.example.com/x.png?v=1", false},
		{&ported, "https://a.cdn.example.com:8443/x.png", false},
		{&defaultPort, "https://img.example.com:443/x.png", true},
		{&defaultPort, "https://img.example.com:8443/x.png", false},
	} {
		if got := testCase.pattern.matches(mustURL(t, testCase.raw)); got != testCase.want {
			t.Errorf("%+v matches %s = %v, want %v", testCase.pattern, testCase.raw, got, testCase.want)
		}
	}
}

// appServer stands in for the main app behind its Function URL: a
// middleware-like redirect for /private/*, a 404, and an image.
func appServer(t *testing.T, seen *[]*http.Request) *httptest.Server {
	t.Helper()

	img := pngBytes(t, 1280, 640)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		*seen = append(*seen, req.Clone(req.Context()))

		switch {
		case strings.HasPrefix(req.URL.Path, "/private/"):
			http.Redirect(writer, req, "/login", http.StatusTemporaryRedirect)
		case req.URL.Path == "/pub.png":
			writer.Header().Set(headerContentType, mimePNG)

			_, writeErr := writer.Write(img)
			if writeErr != nil {
				t.Error(writeErr)
			}
		default:
			http.NotFound(writer, req)
		}
	}))
	t.Cleanup(server.Close)

	return server
}

func call(t *testing.T, opt *optimizer, params, headers map[string]string) events.APIGatewayV2HTTPResponse {
	t.Helper()

	req := &events.APIGatewayV2HTTPRequest{QueryStringParameters: params, Headers: headers}
	if opt.originSecret == "" {
		// Without a secret only an IAM-authenticated request is served.
		req.RequestContext.Authorizer = &events.APIGatewayV2HTTPRequestContextAuthorizerDescription{
			IAM: &events.APIGatewayV2HTTPRequestContextAuthorizerIAMDescription{AccountID: "123456789012"},
		}
	}

	resp, err := opt.handle(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}

	return resp
}

// Regression: local images were read straight from the bucket by key, so
// /_next/image served files the app's middleware protects (and anything
// else in the bucket, deploy zips included). Local URLs now go through the
// app, as Next's fetchInternalImage does, without the viewer's cookies.
func TestHandle_LocalImagesGoThroughTheApp(t *testing.T) {
	t.Parallel()

	var seen []*http.Request

	opt := nextConfigOptimizer(t)
	setAppOrigin(t, opt, appServer(t, &seen).URL)
	opt.originSecret = "s3cret-value-0123456789"
	secret := map[string]string{headerOriginGuard: opt.originSecret, "cookie": "session=abc"}

	resp := call(t, opt, map[string]string{"url": "/pub.png", "w": "640", "q": "75"}, secret)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("pub.png: %d %s", resp.StatusCode, resp.Body)
	}

	assertImageBody(t, &resp, 640)

	last := seen[len(seen)-1]
	if last.Header.Get(headerOriginGuard) != opt.originSecret || last.Header.Get("Cookie") != "" {
		t.Errorf("internal request headers = %v; want the origin secret and no cookie", last.Header)
	}

	resp = call(t, opt, map[string]string{"url": "/private/x.png", "w": "640", "q": "75"}, secret)
	if resp.StatusCode != http.StatusInternalServerError || resp.Body != msgInternalInvalid {
		t.Errorf("middleware-protected image: %d %q, want 500 internal response is invalid", resp.StatusCode, resp.Body)
	}

	resp = call(t, opt, map[string]string{"url": "/missing.png", "w": "640", "q": "75"}, secret)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("missing image: %d, want 404", resp.StatusCode)
	}

	resp = call(t, opt, map[string]string{"url": "/pub.png", "w": "640", "q": "75"}, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("request without the origin secret: %d, want 403", resp.StatusCode)
	}

	noOrigin := nextConfigOptimizer(t)

	resp = call(t, noOrigin, map[string]string{"url": "/pub.png", "w": "640", "q": "75"}, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("no APP_ORIGIN: %d, want 404", resp.StatusCode)
	}
}

func TestHandle_StaticMediaComesFromTheBucket(t *testing.T) {
	t.Parallel()

	objects := &fakeObjects{body: jpegBytes(t, 100, 50), err: nil, closeErr: nil, gotInput: nil}
	opt := nextConfigOptimizer(t)
	opt.objects = objects

	resp := call(t, opt, map[string]string{"url": "/_next/static/media/a.jpg", "w": "640", "q": "75"}, nil)
	if resp.StatusCode != http.StatusOK || resp.Headers[headerContentType] != mimeJPEG {
		t.Fatalf("static media: %d %v", resp.StatusCode, resp.Headers)
	}

	// Never upscaled: a 100px source asked for at 640 stays 100px.
	assertImageBody(t, &resp, 100)

	if got := *objects.gotInput.Key; got != "_next/static/media/a.jpg" {
		t.Errorf("key = %q", got)
	}
}

// Regression: WebP sources 404'd (no decoder), animated GIFs were flattened
// to one frame, AVIF failed. Now WebP decodes, and what Go cannot or must
// not re-encode is served as it is.
func TestHandle_SourceFormats(t *testing.T) {
	t.Parallel()

	webp, err := base64.StdEncoding.DecodeString("UklGRiIAAABXRUJQVlA4IBYAAAAwAQCdASoBAAEADsD+JaQAA3AAAAAA")
	if err != nil {
		t.Fatal(err)
	}

	var animated bytes.Buffer

	err = gif.EncodeAll(&animated, &gif.GIF{
		Image: []*image.Paletted{palettedFrame(), palettedFrame()}, Delay: []int{10, 10},
		LoopCount: 0, Disposal: nil, Config: image.Config{ColorModel: nil, Width: 0, Height: 0}, BackgroundIndex: 0,
	})
	if err != nil {
		t.Fatal(err)
	}

	avif := append([]byte{0, 0, 0, 0x1c}, []byte("ftypavif")...)
	svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="4" height="4"></svg>`)

	for _, testCase := range []struct {
		name       string
		body       []byte
		wantStatus int
		wantType   string
		passthru   bool
	}{
		{"webp decodes", webp, http.StatusOK, mimeJPEG, false},
		{"animated gif as is", animated.Bytes(), http.StatusOK, mimeGIF, true},
		{"avif as is", avif, http.StatusOK, mimeAVIF, true},
		{"svg refused", svg, http.StatusBadRequest, mimeText, false},
		{"not an image", []byte("hello"), http.StatusBadRequest, mimeText, false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			opt := nextConfigOptimizer(t)
			opt.objects = &fakeObjects{body: testCase.body, err: nil, closeErr: nil, gotInput: nil}

			resp := call(t, opt, map[string]string{"url": "/_next/static/media/x", "w": "640", "q": "75"}, nil)
			if resp.StatusCode != testCase.wantStatus || resp.Headers[headerContentType] != testCase.wantType {
				t.Fatalf("%d %v %q", resp.StatusCode, resp.Headers, resp.Body)
			}

			if testCase.passthru {
				raw, decodeErr := base64.StdEncoding.DecodeString(resp.Body)
				if decodeErr != nil || !bytes.Equal(raw, testCase.body) {
					t.Error("body was re-encoded, want the source as is")
				}
			}
		})
	}

	allowSVG := nextConfigOptimizer(t)
	allowSVG.cfg.DangerouslyAllowSVG = true
	allowSVG.objects = &fakeObjects{body: svg, err: nil, closeErr: nil, gotInput: nil}

	resp := call(t, allowSVG, map[string]string{"url": "/_next/static/media/x.svg", "w": "640", "q": "75"}, nil)
	if resp.StatusCode != http.StatusOK || resp.Headers[headerContentType] != mimeSVG {
		t.Errorf("svg with dangerouslyAllowSVG: %d %v", resp.StatusCode, resp.Headers)
	}

	if resp.Headers[headerCSP] != defaultImageCSP || resp.Headers[headerDisposition] != defaultImageDisposition {
		t.Errorf("svg missing sandboxing headers: csp=%q disposition=%q", resp.Headers[headerCSP], resp.Headers[headerDisposition])
	}

	allowSVG.cfg.ContentSecurityPolicy = "default-src 'self'"
	allowSVG.cfg.ContentDispositionType = "inline"

	customResp := call(t, allowSVG, map[string]string{"url": "/_next/static/media/x.svg", "w": "640", "q": "75"}, nil)
	if customResp.Headers[headerCSP] != "default-src 'self'" || customResp.Headers[headerDisposition] != "inline" {
		t.Errorf("custom headers not applied: %v", customResp.Headers)
	}
}

func palettedFrame() *image.Paletted {
	return image.NewPaletted(image.Rect(0, 0, 2, 2), color.Palette{color.Black, color.White})
}

func TestFetchErrorResponse(t *testing.T) {
	t.Parallel()

	if got := fetchErrorResponse(&statusError{code: http.StatusTemporaryRedirect}); got.StatusCode != http.StatusInternalServerError {
		t.Errorf("redirect -> %d", got.StatusCode)
	}

	if got := fetchErrorResponse(errDomainNotPermitted); got.StatusCode != http.StatusBadRequest {
		t.Errorf("not permitted -> %d", got.StatusCode)
	}

	if got := fetchErrorResponse(errFakeGet); got.StatusCode != http.StatusNotFound {
		t.Errorf("other -> %d", got.StatusCode)
	}
}

// handle takes the event by pointer; the Lambda runtime must still decode a
// JSON payload into it.
func TestHandle_ThroughLambdaRuntime(t *testing.T) {
	t.Parallel()

	handler := lambda.NewHandler(nextConfigOptimizer(t).handle)

	out, err := handler.Invoke(context.Background(), []byte(`{"queryStringParameters":{"w":"123","q":"75","url":"/a.png"},`+
		`"requestContext":{"authorizer":{"iam":{"accountId":"123456789012"}}}}`))
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}

	var resp events.APIGatewayV2HTTPResponse

	err = json.Unmarshal(out, &resp)
	if err != nil {
		t.Fatalf("decode response: %v", err)
	}

	if resp.StatusCode != http.StatusBadRequest || resp.Body != `"w" parameter (width) of 123 is not allowed` {
		t.Fatalf("got %d %q", resp.StatusCode, resp.Body)
	}
}

// With no origin secret configured, a request the Function URL did not
// authenticate with IAM must be refused: the URL is public once its auth
// type is NONE, so failing open would leave it open to everyone.
func TestHandle_NoSecretRefusesUnauthenticated(t *testing.T) {
	t.Parallel()

	opt := nextConfigOptimizer(t)
	opt.originSecret = ""

	resp, err := opt.handle(context.Background(), &events.APIGatewayV2HTTPRequest{
		QueryStringParameters: map[string]string{"url": "/pub.png", "w": "640", "q": "75"},
	})
	if err != nil {
		t.Fatal(err)
	}

	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("unauthenticated request without a secret: %d, want 403", resp.StatusCode)
	}
}
