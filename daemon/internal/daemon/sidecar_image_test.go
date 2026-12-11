package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

// errImageTestClose is what imageTestFailingCloser returns from Close.
var errImageTestClose = errors.New("close failed")

// imageTestFailingCloser is an io.Closer whose Close always fails.
type imageTestFailingCloser struct{}

func (imageTestFailingCloser) Close() error { return errImageTestClose }

// imageTestNode is a stand-in Node.js upstream that tags what it served.
func imageTestNode(t *testing.T) (node *httptest.Server, port int) {
	t.Helper()

	node = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("X-Test-Upstream", "node")
		writer.WriteHeader(http.StatusTeapot)
	}))
	t.Cleanup(node.Close)

	parsed, err := url.Parse(node.URL)
	if err != nil {
		t.Fatal(err)
	}

	port, err = strconv.Atoi(parsed.Port())
	if err != nil {
		t.Fatal(err)
	}

	return node, port
}

// newImageTestHandler builds an image-enabled handler over a temp release
// whose public/ dir is returned alongside it.
func newImageTestHandler(
	t *testing.T, imageConfig *nextcore.ImageConfig,
) (handler *SidecarHandler, publicDir string) {
	t.Helper()

	release := t.TempDir()
	publicDir = filepath.Join(release, "public")

	for _, dir := range []string{filepath.Join(release, ".next"), publicDir} {
		err := os.MkdirAll(dir, 0o750)
		if err != nil {
			t.Fatal(err)
		}
	}

	_, port := imageTestNode(t)

	enabled := true
	meta := new(nextcore.NextCorePayload)
	meta.DistDir = ".next"
	meta.GoSidecar = new(config.GoSidecarConfig)
	meta.GoSidecar.Enabled = true
	meta.GoSidecar.ImageOptimization = &enabled
	meta.ImageConfig = imageConfig

	handler, err := NewSidecarHandler(release, "", filepath.Join(t.TempDir(), "cache"), port, meta)
	if err != nil {
		t.Fatal(err)
	}

	handler.logger = log.New(io.Discard, "", 0)
	t.Cleanup(handler.Close)

	return handler, publicDir
}

// imageTestConfig returns a zero ImageConfig after applying mutate.
func imageTestConfig(mutate func(cfg *nextcore.ImageConfig)) *nextcore.ImageConfig {
	cfg := new(nextcore.ImageConfig)
	mutate(cfg)

	return cfg
}

// imageTestPattern spells out every field of a remote pattern. A non-empty
// port is a configured one; imagePinnedToDefaultPort builds `port: ""`.
func imageTestPattern(
	hostname, protocol, port, pathname, search string, searchConfigured bool,
) nextcore.ImageRemotePattern {
	return nextcore.ImageRemotePattern{
		Protocol:         protocol,
		Hostname:         hostname,
		Port:             port,
		PortConfigured:   port != "",
		Pathname:         pathname,
		Search:           search,
		SearchConfigured: searchConfigured,
	}
}

func imageTestJPEG(t *testing.T, width, height int) []byte {
	t.Helper()

	src := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		for x := range width {
			src.Set(x, y, color.RGBA{R: 10, G: 200, B: 30, A: 255})
		}
	}

	var buf bytes.Buffer

	err := jpeg.Encode(&buf, src, &jpeg.Options{Quality: 90})
	if err != nil {
		t.Fatal(err)
	}

	return buf.Bytes()
}

// imageTestJPEGTruncated keeps the JPEG header but cuts the scan data, so
// DecodeConfig succeeds and Decode fails.
func imageTestJPEGTruncated(t *testing.T) []byte {
	t.Helper()

	full := imageTestJPEG(t, 40, 20)

	startOfScan := bytes.Index(full, []byte{0xFF, 0xDA})
	if startOfScan < 0 {
		t.Fatal("encoded JPEG has no start-of-scan marker")
	}

	return full[:startOfScan+4]
}

func imageTestEncode(t *testing.T, encode func(io.Writer) error) []byte {
	t.Helper()

	var buf bytes.Buffer

	err := encode(&buf)
	if err != nil {
		t.Fatal(err)
	}

	return buf.Bytes()
}

func TestParseImageOptimizationQuery(t *testing.T) {
	sizes := map[int]struct{}{64: {}, 128: {}}
	qualities := imageTestConfig(func(cfg *nextcore.ImageConfig) { cfg.Qualities = []int{50} })

	emptyImageRequest := imageOptimizationRequest{sourceURL: "", width: 0, quality: 0}

	tests := []struct {
		name    string
		query   string
		cfg     *nextcore.ImageConfig
		want    imageOptimizationRequest
		wantErr error
	}{
		{
			name: "defaults quality", query: "url=/a.jpg&w=64", cfg: nil,
			want: imageOptimizationRequest{sourceURL: "/a.jpg", width: 64, quality: defaultImageQuality}, wantErr: nil,
		},
		{
			name: "explicit quality", query: "url=/a.jpg&w=128&q=50", cfg: qualities,
			want: imageOptimizationRequest{sourceURL: "/a.jpg", width: 128, quality: 50}, wantErr: nil,
		},
		{name: "missing url", query: "w=64", cfg: nil, want: emptyImageRequest, wantErr: errImageQueryInvalid},
		{
			name: "two widths", query: "url=/a&w=64&w=128", cfg: nil,
			want: emptyImageRequest, wantErr: errImageQueryInvalid,
		},
		{
			name: "two qualities", query: "url=/a&w=64&q=1&q=2", cfg: nil,
			want: emptyImageRequest, wantErr: errImageQueryInvalid,
		},
		{
			name: "width not a number", query: "url=/a&w=x", cfg: nil,
			want: emptyImageRequest, wantErr: errImageWidthInvalid,
		},
		{name: "zero width", query: "url=/a&w=0", cfg: nil, want: emptyImageRequest, wantErr: errImageWidthInvalid},
		{
			name: "unconfigured width", query: "url=/a&w=65", cfg: nil,
			want: emptyImageRequest, wantErr: errImageWidthNotConfigured,
		},
		{
			name: "quality out of range", query: "url=/a&w=64&q=101", cfg: nil,
			want: emptyImageRequest, wantErr: errImageQualityInvalid,
		},
		{
			name: "quality not configured", query: "url=/a&w=64&q=80", cfg: qualities,
			want: emptyImageRequest, wantErr: errImageQualityNotConfigured,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			query, err := url.ParseQuery(testCase.query)
			if err != nil {
				t.Fatal(err)
			}

			got, err := parseImageOptimizationQuery(query, sizes, testCase.cfg)
			if !errors.Is(err, testCase.wantErr) {
				t.Fatalf("err = %v, want %v", err, testCase.wantErr)
			}

			if got != testCase.want {
				t.Errorf("got %+v, want %+v", got, testCase.want)
			}
		})
	}
}

func TestImageCacheHelpers(t *testing.T) {
	params := imageOptimizationRequest{sourceURL: "/a.jpg", width: 64, quality: 75}

	first := imageCachePath("/cache", params, remoteImagePlan())
	if filepath.Dir(first) != "/cache" || !strings.HasSuffix(first, ".jpg") || strings.Contains(first, "a.jpg") {
		t.Errorf("cache path %q must be a hashed name inside the cache dir", first)
	}

	params.quality = 50
	if imageCachePath("/cache", params, remoteImagePlan()) == first {
		t.Error("different quality must not share a cache entry")
	}

	if got := imageCacheTTLSeconds(nil); got != defaultImageCacheTTLSeconds {
		t.Errorf("nil config TTL = %d", got)
	}

	if got := imageCacheTTLSeconds(imageTestConfig(func(cfg *nextcore.ImageConfig) { cfg.MinimumCacheTTL = 10 })); got != defaultImageCacheTTLSeconds {
		t.Errorf("TTL below the floor = %d, want the default", got)
	}

	if got := imageCacheTTLSeconds(imageTestConfig(func(cfg *nextcore.ImageConfig) { cfg.MinimumCacheTTL = 3600 })); got != 3600 {
		t.Errorf("configured TTL = %d, want 3600", got)
	}
}

func TestImageSourceErrorStatus(t *testing.T) {
	tests := []struct {
		err  error
		want int
	}{
		{err: errImageRemoteHostNotPermitted, want: http.StatusForbidden},
		{err: errImageRemoteURLInvalid, want: http.StatusBadRequest},
		{err: errImageLocalPathInvalid, want: http.StatusBadRequest},
		{err: fmt.Errorf("%w %d", errImageRemoteHTTPStatus, 404), want: http.StatusBadGateway},
		{err: errImageHostNonPublic, want: http.StatusBadGateway},
	}

	for _, testCase := range tests {
		if got := imageSourceErrorStatus(testCase.err); got != testCase.want {
			t.Errorf("imageSourceErrorStatus(%v) = %d, want %d", testCase.err, got, testCase.want)
		}
	}
}

func TestImageConfigBypassReason(t *testing.T) {
	tests := []struct {
		name   string
		accept string
		cfg    *nextcore.ImageConfig
		want   string
	}{
		{name: "default config jpeg client", accept: "image/jpeg", cfg: nil, want: ""},
		{name: "unoptimized", accept: "image/jpeg", cfg: imageTestConfig(func(cfg *nextcore.ImageConfig) { cfg.Unoptimized = true }), want: "image-config"},
		{name: "custom loader", accept: "image/jpeg", cfg: imageTestConfig(func(cfg *nextcore.ImageConfig) { cfg.Loader = "imgix" }), want: "image-config"},
		{name: "default loader", accept: "image/jpeg", cfg: imageTestConfig(func(cfg *nextcore.ImageConfig) { cfg.Loader = "default" }), want: ""},
		{name: "webp client", accept: "image/webp", cfg: nil, want: "image-format"},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			if got := imageConfigBypassReason(testCase.accept, testCase.cfg); got != testCase.want {
				t.Errorf("got %q, want %q", got, testCase.want)
			}
		})
	}
}

func TestParseAcceptItemAndSpecificity(t *testing.T) {
	tests := []struct {
		item        string
		wantType    string
		wantQuality float64
		wantOK      bool
	}{
		{item: " image/webp ", wantType: "image/webp", wantQuality: 1, wantOK: true},
		{item: "image/webp;q=0.5", wantType: "image/webp", wantQuality: 0.5, wantOK: true},
		{item: "image/webp;q=2", wantType: "", wantQuality: 0, wantOK: false},
		{item: "image/webp;q=x", wantType: "", wantQuality: 0, wantOK: false},
		{item: "", wantType: "", wantQuality: 0, wantOK: false},
	}

	for _, testCase := range tests {
		mediaType, quality, ok := parseAcceptItem(testCase.item)
		if mediaType != testCase.wantType || quality != testCase.wantQuality || ok != testCase.wantOK {
			t.Errorf("parseAcceptItem(%q) = %q %v %v", testCase.item, mediaType, quality, ok)
		}
	}

	for mediaType, want := range map[string]int{
		"image/webp": acceptSpecificityExact,
		"image/*":    acceptSpecificityWildcard,
		"*/*":        acceptSpecificityAny,
		"text/html":  acceptSpecificityNone,
	} {
		if got := acceptSpecificity(mediaType, "image/webp"); got != want {
			t.Errorf("acceptSpecificity(%q) = %d, want %d", mediaType, got, want)
		}
	}
}

func TestParseImageQuality(t *testing.T) {
	quality, err := parseImageQuality("", nil)
	if err != nil || quality != defaultImageQuality {
		t.Errorf("empty q = %d, %v", quality, err)
	}

	_, err = parseImageQuality("0", nil)
	if !errors.Is(err, errImageQualityInvalid) {
		t.Errorf("q=0 err = %v", err)
	}
}

func TestTranscodeImageToJPEG(t *testing.T) {
	rgba := image.NewRGBA(image.Rect(0, 0, 4, 4))
	paletted := image.NewPaletted(image.Rect(0, 0, 4, 4), color.Palette{color.Black, color.White})

	tests := []struct {
		name       string
		source     []byte
		wantReason string
	}{
		{name: "jpeg", source: imageTestJPEG(t, 40, 20), wantReason: ""},
		{name: "garbage", source: []byte("not an image"), wantReason: "image-decode-config"},
		{
			name:       "rgba png needs node",
			source:     imageTestEncode(t, func(w io.Writer) error { return png.Encode(w, rgba) }),
			wantReason: "image-source-format",
		},
		{
			name:       "gif needs node",
			source:     imageTestEncode(t, func(w io.Writer) error { return gif.Encode(w, paletted, nil) }),
			wantReason: "image-source-format",
		},
		{
			name:       "truncated jpeg",
			source:     imageTestJPEGTruncated(t),
			wantReason: "image-decode",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			output, reason, err := transcodeImageToJPEG(testCase.source, 20, 80)
			if err != nil {
				t.Fatal(err)
			}

			if reason != testCase.wantReason {
				t.Fatalf("reason = %q, want %q", reason, testCase.wantReason)
			}

			if reason != "" {
				return
			}

			decoded, err := jpeg.Decode(bytes.NewReader(output))
			if err != nil {
				t.Fatal(err)
			}

			if decoded.Bounds().Dx() != 20 || decoded.Bounds().Dy() != 10 {
				t.Errorf("output bounds = %v, want 20x10", decoded.Bounds())
			}
		})
	}
}

func TestResizeAndEncodeJPEGLimits(t *testing.T) {
	// A 1px-wide, very tall source scales to an output taller than allowed.
	tall := image.NewRGBA(image.Rect(0, 0, 1, maxImageOutputDimension+1))

	_, reason, err := resizeAndEncodeJPEG(tall, 1, 80)
	if err != nil || reason != "image-output-dimensions" {
		t.Errorf("tall image: reason=%q err=%v", reason, err)
	}

	// Never upscales: width is capped at the source width.
	small := image.NewRGBA(image.Rect(0, 0, 8, 8))

	output, reason, err := resizeAndEncodeJPEG(small, 64, 80)
	if err != nil || reason != "" {
		t.Fatalf("small image: reason=%q err=%v", reason, err)
	}

	cfg, err := jpeg.DecodeConfig(bytes.NewReader(output))
	if err != nil {
		t.Fatal(err)
	}

	if cfg.Width != 8 {
		t.Errorf("width = %d, want 8 (no upscaling)", cfg.Width)
	}
}

func TestLimitedImageBuffer(t *testing.T) {
	buffer := &limitedImageBuffer{buffer: bytes.Buffer{}, limit: 4}

	written, err := buffer.Write([]byte("abc"))
	if err != nil || written != 3 {
		t.Fatalf("first write = %d, %v", written, err)
	}

	_, err = buffer.Write([]byte("de"))
	if !errors.Is(err, errImageOutputTooLarge) {
		t.Fatalf("over-limit write err = %v", err)
	}

	if string(buffer.Bytes()) != "abc" {
		t.Errorf("buffer = %q, want abc", buffer.Bytes())
	}
}

func TestPNGRequiresNode(t *testing.T) {
	gray := image.NewGray(image.Rect(0, 0, 2, 2))
	plain := imageTestEncode(t, func(w io.Writer) error { return png.Encode(w, gray) })

	if pngRequiresNode(plain) {
		t.Error("an 8-bit grayscale PNG without extra chunks is supported")
	}

	tests := map[string][]byte{
		"too short":     plain[:10],
		"bad signature": append([]byte("XXXXXXXX"), plain[8:]...),
		"16-bit depth":  imageTestEncode(t, func(w io.Writer) error { return png.Encode(w, image.NewGray16(gray.Rect)) }),
		"rgba color":    imageTestEncode(t, func(w io.Writer) error { return png.Encode(w, image.NewNRGBA(gray.Rect)) }),
		"gAMA chunk":    slices.Concat(plain, []byte("gAMA")),
	}

	for name, source := range tests {
		if !pngRequiresNode(source) {
			t.Errorf("%s: expected Node fallback", name)
		}
	}

	if !jpegHasUnsupportedMetadata([]byte("xxExif\x00\x00yy")) || jpegHasUnsupportedMetadata([]byte("plain")) {
		t.Error("jpeg metadata detection is wrong")
	}
}

func TestMemoryAwareImageWorkersFloor(t *testing.T) {
	if got := memoryAwareImageWorkers(0); got != 1 {
		t.Errorf("memoryAwareImageWorkers(0) = %d, want 1", got)
	}
}

func TestLocalImageRelativePath(t *testing.T) {
	tests := []struct {
		source  string
		want    string
		wantErr bool
	}{
		{source: "/a.jpg", want: "a.jpg", wantErr: false},
		{source: "/img/b%20c.png", want: filepath.FromSlash("img/b c.png"), wantErr: false},
		{source: "/../etc/passwd", want: "", wantErr: true},
		{source: "/%2e%2e/etc/passwd", want: "", wantErr: true},
		{source: "/", want: "", wantErr: true},
		{source: "/%zz", want: "", wantErr: true},
	}

	for _, testCase := range tests {
		got, err := localImageRelativePath(testCase.source)
		if (err != nil) != testCase.wantErr || got != testCase.want {
			t.Errorf("localImageRelativePath(%q) = %q, %v", testCase.source, got, err)
		}

		if err != nil && !errors.Is(err, errImageLocalPathInvalid) {
			t.Errorf("err = %v, want errImageLocalPathInvalid", err)
		}
	}
}

func TestReadImageBytes(t *testing.T) {
	data, err := readImageBytes(strings.NewReader("abc"), "read")
	if err != nil || string(data) != "abc" {
		t.Fatalf("got %q, %v", data, err)
	}

	_, err = readImageBytes(io.LimitReader(zeroImageReader{}, maxImageBytes+1), "read")
	if !errors.Is(err, errImageSourceTooLarge) {
		t.Fatalf("oversized err = %v", err)
	}

	_, err = readImageBytes(errImageReader{}, "read remote image")
	if err == nil || !strings.HasPrefix(err.Error(), "read remote image: ") {
		t.Fatalf("reader failure err = %v", err)
	}
}

// zeroImageReader is an endless stream of zero bytes.
type zeroImageReader struct{}

func (zeroImageReader) Read(buf []byte) (int, error) {
	clear(buf)

	return len(buf), nil
}

// errImageReader always fails.
type errImageReader struct{}

func (errImageReader) Read([]byte) (int, error) { return 0, errImageTestClose }

func TestLoadLocalImageSource(t *testing.T) {
	handler, publicDir := newImageTestHandler(t, nil)

	err := os.WriteFile(filepath.Join(publicDir, "a.jpg"), []byte("jpeg-bytes"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = os.Mkdir(filepath.Join(publicDir, "dir"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	data, err := handler.loadImageSource(t.Context(), "/a.jpg")
	if err != nil || string(data) != "jpeg-bytes" {
		t.Fatalf("got %q, %v", data, err)
	}

	_, err = handler.loadImageSource(t.Context(), "/dir")
	if !errors.Is(err, errImageLocalNotRegular) {
		t.Errorf("directory err = %v", err)
	}

	_, err = handler.loadImageSource(t.Context(), "/missing.jpg")
	if !errors.Is(err, errImageLocalNotFound) {
		t.Errorf("missing err = %v", err)
	}

	handler.publicDir = filepath.Join(t.TempDir(), "absent")

	_, err = handler.loadImageSource(t.Context(), "/a.jpg")
	if err == nil || !strings.Contains(err.Error(), "open image root") {
		t.Errorf("missing public dir err = %v", err)
	}
}

func TestLoadRemoteImageSource(t *testing.T) {
	remote := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/missing.jpg" {
			http.NotFound(writer, req)

			return
		}

		_, err := writer.Write([]byte("remote-bytes"))
		if err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(remote.Close)

	remoteURL, err := url.Parse(remote.URL)
	if err != nil {
		t.Fatal(err)
	}

	handler, _ := newImageTestHandler(t, imageTestConfig(func(cfg *nextcore.ImageConfig) { cfg.Domains = []string{remoteURL.Hostname()} }))
	// The production client refuses loopback; the test server lives there.
	handler.imageClient = remote.Client()

	data, err := handler.loadImageSource(t.Context(), remote.URL+"/a.jpg")
	if err != nil || string(data) != "remote-bytes" {
		t.Fatalf("got %q, %v", data, err)
	}

	tests := []struct {
		source  string
		wantErr error
	}{
		{source: "ftp://example.com/a.jpg", wantErr: errImageRemoteURLInvalid},
		{source: "https://user@example.com/a.jpg", wantErr: errImageRemoteURLInvalid},
		{source: "https://not-listed.example.com/a.jpg", wantErr: errImageRemoteHostNotPermitted},
		{source: remote.URL + "/missing.jpg", wantErr: errImageRemoteHTTPStatus},
	}

	for _, testCase := range tests {
		_, loadErr := handler.loadImageSource(t.Context(), testCase.source)
		if !errors.Is(loadErr, testCase.wantErr) {
			t.Errorf("loadImageSource(%q) err = %v, want %v", testCase.source, loadErr, testCase.wantErr)
		}
	}
}

// imagePinnedToDefaultPort is a pattern declared with `port: ""`.
func imagePinnedToDefaultPort(hostname string) nextcore.ImageRemotePattern {
	pattern := imageTestPattern(hostname, "", "", "", "", false)
	pattern.PortConfigured = true

	return pattern
}

func TestRemotePatternMatches(t *testing.T) {
	target, err := url.Parse("https://img.example.com:8443/assets/a.png?v=1")
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name    string
		pattern nextcore.ImageRemotePattern
		want    bool
	}{
		{
			name:    "hostname only",
			pattern: imageTestPattern("img.example.com", "", "", "", "", false),
			want:    true,
		},
		{name: "empty hostname", pattern: imageTestPattern("", "", "", "", "", false), want: false},
		{
			name:    "protocol with colon",
			pattern: imageTestPattern("img.example.com", "https:", "", "", "", false),
			want:    true,
		},
		{
			name:    "wrong protocol",
			pattern: imageTestPattern("img.example.com", "http", "", "", "", false),
			want:    false,
		},
		{
			name:    "wrong port",
			pattern: imageTestPattern("img.example.com", "", "443", "", "", false),
			want:    false,
		},
		{
			// next.config `port: ""` allows the default port only; the
			// matcher read "" as "any port" (bug: :8443 got through).
			name:    "port pinned to the default",
			pattern: imagePinnedToDefaultPort("img.example.com"),
			want:    false,
		},
		{
			name:    "path mismatch",
			pattern: imageTestPattern("img.example.com", "", "", "/other/**", "", false),
			want:    false,
		},
		{
			name:    "search must match exactly",
			pattern: imageTestPattern("img.example.com", "", "", "", "?v=1", true),
			want:    true,
		},
		{
			name:    "search mismatch",
			pattern: imageTestPattern("img.example.com", "", "", "", "v=2", true),
			want:    false,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			if got := remotePatternMatches(&testCase.pattern, target); got != testCase.want {
				t.Errorf("got %v, want %v", got, testCase.want)
			}
		})
	}

	// The default port spelled out is still the default port.
	pinned := imagePinnedToDefaultPort("img.example.com")

	for raw, want := range map[string]bool{
		"https://img.example.com/a.png":     true,
		"https://img.example.com:443/a.png": true,
		"http://img.example.com:80/a.png":   true,
		"https://img.example.com:80/a.png":  false,
	} {
		u, parseErr := url.Parse(raw)
		if parseErr != nil {
			t.Fatal(parseErr)
		}

		if got := remotePatternMatches(&pinned, u); got != want {
			t.Errorf("port \"\" vs %s: got %v, want %v", raw, got, want)
		}
	}

	handler := new(SidecarHandler)
	handler.meta = new(nextcore.NextCorePayload)

	if handler.remoteImageAllowed(target) {
		t.Error("no image config must allow nothing")
	}
}

func TestDialPublicImageHostRefusals(t *testing.T) {
	_, err := dialPublicImageHost(t.Context(), "tcp", "no-port")
	if err == nil || !strings.Contains(err.Error(), "invalid remote image address") {
		t.Errorf("bad address err = %v", err)
	}

	_, err = dialPublicImageHost(t.Context(), "tcp", "127.0.0.1:80")
	if !errors.Is(err, errImageHostNonPublic) {
		t.Errorf("loopback err = %v", err)
	}
}

func TestWriteAtomicFile(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "x.jpg")

	err := writeAtomicFile(dest, []byte("data"))
	if err != nil {
		t.Fatal(err)
	}

	info, err := os.Stat(dest)
	if err != nil {
		t.Fatal(err)
	}

	if info.Mode().Perm() != imageCacheFilePerm {
		t.Errorf("mode = %o, want %o", info.Mode().Perm(), imageCacheFilePerm)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	if len(entries) != 1 {
		t.Errorf("temp files left behind: %v", entries)
	}

	err = writeAtomicFile(filepath.Join(dir, "absent", "x.jpg"), []byte("data"))
	if err == nil {
		t.Error("expected failure for a missing directory")
	}

	// A non-empty directory at dest makes the rename fail; the temp file
	// must still be cleaned up.
	blocked := filepath.Join(dir, "blocked")

	err = os.MkdirAll(filepath.Join(blocked, "child"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = writeAtomicFile(blocked, []byte("data"))
	if err == nil || !strings.Contains(err.Error(), "commit image cache") {
		t.Errorf("rename failure err = %v", err)
	}
}

func TestWriteImageCacheTempOnClosedFile(t *testing.T) {
	tmp, err := os.CreateTemp(t.TempDir(), "x")
	if err != nil {
		t.Fatal(err)
	}

	err = tmp.Close()
	if err != nil {
		t.Fatal(err)
	}

	err = writeImageCacheTemp(tmp, []byte("data"))
	if err == nil || !strings.Contains(err.Error(), "chmod image cache") {
		t.Errorf("err = %v, want chmod failure", err)
	}
}

func TestCloseImageResourceLogsFailure(t *testing.T) {
	var logs bytes.Buffer

	handler := new(SidecarHandler)
	handler.logger = log.New(&logs, "", 0)
	handler.closeImageResource(imageTestFailingCloser{}, "thing")

	if !strings.Contains(logs.String(), "close thing: close failed") {
		t.Errorf("log = %q", logs.String())
	}
}

func TestHandleImageOptimizationResponses(t *testing.T) {
	handler, publicDir := newImageTestHandler(t, imageTestConfig(func(cfg *nextcore.ImageConfig) { cfg.DeviceSizes = []int{20} }))

	err := os.WriteFile(filepath.Join(publicDir, "a.jpg"), imageTestJPEG(t, 40, 20), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name         string
		target       string
		wantStatus   int
		wantFallback string
	}{
		{name: "optimized", target: "/_next/image?url=%2Fa.jpg&w=20", wantStatus: http.StatusOK, wantFallback: ""},
		{name: "bad width", target: "/_next/image?url=%2Fa.jpg&w=21", wantStatus: http.StatusBadRequest, wantFallback: ""},
		{
			name: "remote not permitted", target: "/_next/image?url=https%3A%2F%2Fx.example%2Fa.jpg&w=20",
			wantStatus: http.StatusForbidden, wantFallback: "",
		},
		{
			name: "missing source", target: "/_next/image?url=%2Fmissing.jpg&w=20",
			wantStatus: http.StatusNotFound, wantFallback: "",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, testCase.target, http.NoBody))

			if recorder.Code != testCase.wantStatus {
				t.Fatalf("status = %d, want %d (body %q)", recorder.Code, testCase.wantStatus, recorder.Body.String())
			}

			if got := recorder.Header().Get("X-Nextdeploy-Fallback"); got != testCase.wantFallback {
				t.Errorf("fallback = %q, want %q", got, testCase.wantFallback)
			}
		})
	}

	// The optimized result was cached; a second request is a cache hit.
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/_next/image?url=%2Fa.jpg&w=20", http.NoBody))

	if hits := handler.stats.snapshot().ImageHits; hits != 2 || recorder.Code != http.StatusOK {
		t.Errorf("image hits = %d status = %d, want 2 hits and 200", hits, recorder.Code)
	}
}

func TestHandleImageOptimizationFallsBackToNode(t *testing.T) {
	handler, publicDir := newImageTestHandler(t, imageTestConfig(func(cfg *nextcore.ImageConfig) { cfg.DeviceSizes = []int{20} }))

	err := os.WriteFile(filepath.Join(publicDir, "bad.jpg"), []byte("not an image"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/_next/image?url=%2Fbad.jpg&w=20", http.NoBody))

	if got := recorder.Header().Get("X-Nextdeploy-Fallback"); got != "image-decode-config" {
		t.Errorf("fallback = %q, want image-decode-config", got)
	}

	handler.meta.ImageConfig.Unoptimized = true
	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/_next/image?url=%2Fbad.jpg&w=20", http.NoBody))

	if got := recorder.Header().Get("X-Nextdeploy-Fallback"); got != "image-config" {
		t.Errorf("fallback = %q, want image-config", got)
	}
}

func TestAcquireImageSlot(t *testing.T) {
	handler, _ := newImageTestHandler(t, nil)

	for range cap(handler.imageSem) {
		handler.imageSem <- struct{}{}
	}

	recorder := httptest.NewRecorder()
	if handler.acquireImageSlot(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody)) {
		t.Fatal("acquired a slot while all were busy")
	}

	if recorder.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", recorder.Code)
	}

	<-handler.imageSem

	if !handler.acquireImageSlot(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody)) {
		t.Fatal("free slot was not acquired")
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	canceled := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody).WithContext(ctx)
	// All slots are taken again, so only the canceled context or the busy
	// default can win; neither acquires.
	if handler.acquireImageSlot(httptest.NewRecorder(), canceled) {
		t.Fatal("acquired a slot with a canceled request")
	}
}

func TestServeCachedImage(t *testing.T) {
	handler, _ := newImageTestHandler(t, nil)
	cachePath := filepath.Join(handler.imageCacheDir, "entry.jpg")
	req := httptest.NewRequestWithContext(t.Context(), http.MethodHead, "/", http.NoBody)

	if handler.serveCachedImage(httptest.NewRecorder(), req, cachePath, "public, max-age=60", 60) {
		t.Fatal("served a missing entry")
	}

	err := os.WriteFile(cachePath, []byte("cached"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	stale := time.Now().Add(-2 * time.Minute)

	err = os.Chtimes(cachePath, stale, stale)
	if err != nil {
		t.Fatal(err)
	}

	if handler.serveCachedImage(httptest.NewRecorder(), req, cachePath, "public, max-age=60", 60) {
		t.Fatal("served a stale entry")
	}

	recorder := httptest.NewRecorder()
	if !handler.serveCachedImage(recorder, req, cachePath, "public, max-age=3600", 3600) {
		t.Fatal("fresh entry was not served")
	}

	if recorder.Body.Len() != 0 || recorder.Header().Get("Content-Length") != "6" {
		t.Errorf("HEAD wrote a body or wrong length: %q %q", recorder.Body.String(), recorder.Header().Get("Content-Length"))
	}

	dirEntry := filepath.Join(handler.imageCacheDir, "dir.jpg")

	err = os.Mkdir(dirEntry, 0o750)
	if err != nil {
		t.Fatal(err)
	}

	if handler.serveCachedImage(httptest.NewRecorder(), req, dirEntry, "public, max-age=3600", 3600) {
		t.Fatal("served an unreadable entry")
	}
}
