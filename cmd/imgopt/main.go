// Command imgopt is the AWS Lambda behind next/image on the serverless
// target. It fetches a source image (from the S3 source bucket for relative
// URLs, or from an allow-listed remote origin), resizes it to a configured
// device width and returns it base64-encoded through API Gateway.
package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	xdraw "golang.org/x/image/draw"
)

// ImageOptConfig is the JSON shape of IMAGE_CONFIG_JSON.
type ImageOptConfig struct {
	AllowedDomains []string  `json:"allowed_domains"`
	RemotePatterns []Pattern `json:"remote_patterns"`
	DeviceSizes    []int     `json:"device_sizes"`
	ImageSizes     []int     `json:"image_sizes"`
	Formats        []string  `json:"formats"`
}

// Pattern is one next.config images.remotePatterns entry.
type Pattern struct {
	Protocol string `json:"protocol"`
	Hostname string `json:"hostname"`
	Port     string `json:"port"`
	Pathname string `json:"pathname"`
}

const (
	envSourceBucket   = "SOURCE_BUCKET"
	envImageConfig    = "IMAGE_CONFIG_JSON"
	envAllowedDomains = "ALLOWED_DOMAINS"

	defaultQuality = 75
	maxRedirects   = 10

	// remoteFetchTimeout bounds the whole remote fetch (connect, headers and
	// body). Next.js's own optimizer gives up on an upstream after 7s; without
	// it a slow-drip origin holds the Lambda until its 30s timeout.
	remoteFetchTimeout = 7 * time.Second
	// maxRemoteImageBytes caps how much of a remote body is read, matching
	// Next.js's default images.maximumResponseBody (50 MB).
	maxRemoteImageBytes = 50 << 20

	headerContentType  = "Content-Type"
	headerCacheControl = "Cache-Control"
	cacheImmutable     = "public, max-age=31536000, immutable"
	mimeJPEG           = "image/jpeg"
	mimePNG            = "image/png"
	formatPNG          = "png"
)

var (
	errS3NotInitialized   = errors.New("s3 client is not initialized")
	errDomainNotPermitted = errors.New("domain is not permitted")
	errTooManyRedirects   = errors.New("stopped after 10 redirects")
	errRedirectBlocked    = errors.New("redirect to disallowed domain blocked")
	errUpstreamStatus     = errors.New("upstream returned an error status")
	errImageTooLarge      = errors.New("remote image exceeds the size limit")
)

// objectGetter is the slice of the S3 client imgopt uses, so tests can fake it.
type objectGetter interface {
	GetObject(ctx context.Context, params *s3.GetObjectInput, optFns ...func(*s3.Options)) (*s3.GetObjectOutput, error)
}

// optimizer holds everything one Lambda instance needs to serve requests.
type optimizer struct {
	cfg     ImageOptConfig
	bucket  string
	objects objectGetter // nil when the AWS config could not be loaded.
	client  *http.Client
}

// newOptimizer builds an optimizer whose remote fetches only ever connect to
// public addresses (see dialPublic).
func newOptimizer(cfg *ImageOptConfig, bucket string, objects objectGetter) *optimizer {
	opt := &optimizer{cfg: *cfg, bucket: bucket, objects: objects, client: nil}
	opt.client = newRemoteClient(&opt.cfg, dialPublic, remoteFetchTimeout)

	return opt
}

// loadImageConfig reads the optimizer config from the environment. A bad
// IMAGE_CONFIG_JSON is reported and ignored, as it always has been.
func loadImageConfig(getenv func(string) string) ImageOptConfig {
	var cfg ImageOptConfig

	if configJSON := getenv(envImageConfig); configJSON != "" {
		err := json.Unmarshal([]byte(configJSON), &cfg)
		if err != nil {
			fmt.Printf("Warning: failed to parse IMAGE_CONFIG_JSON: %v\n", err)
		}
	}

	// Fallback to legacy ALLOWED_DOMAINS.
	if len(cfg.AllowedDomains) == 0 {
		if domains := getenv(envAllowedDomains); domains != "" {
			cfg.AllowedDomains = strings.Split(domains, ",")
		}
	}

	if len(cfg.DeviceSizes) == 0 {
		cfg.DeviceSizes = defaultDeviceSizes()
	}

	return cfg
}

// defaultDeviceSizes mirrors Next.js's default images.deviceSizes.
func defaultDeviceSizes() []int {
	return []int{640, 750, 828, 1080, 1200, 1920, 2048, 3840}
}

// queryInt parses an optional integer query parameter. Missing or malformed
// values read as 0, which callers treat as "not set".
func queryInt(raw string) int {
	value, err := strconv.Atoi(raw)
	if err != nil {
		return 0
	}

	return value
}

func (o *optimizer) handle(
	ctx context.Context, req *events.APIGatewayV2HTTPRequest,
) (events.APIGatewayV2HTTPResponse, error) {
	params := req.QueryStringParameters
	rawURL := params["url"]
	width := queryInt(params["w"])

	quality := queryInt(params["q"])
	if quality == 0 {
		quality = defaultQuality
	}

	if rawURL == "" {
		return errResponse(http.StatusBadRequest, "Missing 'url' parameter"), nil
	}

	if width > 0 && len(o.cfg.DeviceSizes) > 0 && !slices.Contains(o.cfg.DeviceSizes, width) {
		return errResponse(http.StatusBadRequest, fmt.Sprintf("Invalid width %d", width)), nil
	}

	src, format, err := o.fetchImage(ctx, rawURL)
	if err != nil {
		fmt.Printf("Error fetching image %s: %v\n", rawURL, err)

		return errResponse(http.StatusNotFound, "could not fetch image"), nil
	}

	if width > 0 {
		src = resizeToWidth(src, width)
	}

	body, contentType, err := encodeImage(src, format, quality)
	if err != nil {
		fmt.Printf("Error encoding image: %v\n", err)

		return errResponse(http.StatusInternalServerError, "could not encode image"), nil
	}

	return events.APIGatewayV2HTTPResponse{
		StatusCode:      http.StatusOK,
		IsBase64Encoded: true,
		Headers: map[string]string{
			headerContentType:  contentType,
			headerCacheControl: cacheImmutable,
		},
		Body: base64.StdEncoding.EncodeToString(body),
	}, nil
}

// encodeImage re-encodes img as PNG when the source was PNG and as JPEG
// otherwise (pure-Go WebP encoding is out of scope here).
func encodeImage(img image.Image, format string, quality int) (body []byte, contentType string, err error) {
	var buf bytes.Buffer

	if format == formatPNG {
		err = png.Encode(&buf, img)
		if err != nil {
			return nil, "", fmt.Errorf("encode png: %w", err)
		}

		return buf.Bytes(), mimePNG, nil
	}

	err = jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality})
	if err != nil {
		return nil, "", fmt.Errorf("encode jpeg: %w", err)
	}

	return buf.Bytes(), mimeJPEG, nil
}

// resizeToWidth scales src to the requested width, preserving aspect ratio
// (height derived from the source ratio, matching the old imaging.Resize(w, 0)
// behavior). CatmullRom is a high-quality bicubic resampler — a close stand-in
// for Lanczos for downscaling. Replacing imaging here also drops the
// unmaintained github.com/disintegration/imaging dependency and, with it, the
// transitively-registered TIFF/BMP decoders (GHSA-q7pp-wcgr-pffx): a crafted
// TIFF now fails to decode instead of being able to crash the function.
func resizeToWidth(src image.Image, width int) image.Image {
	bounds := src.Bounds()
	if width <= 0 || bounds.Dx() <= 0 || bounds.Dy() <= 0 {
		return src
	}

	height := max(int(math.Round(float64(bounds.Dy())*float64(width)/float64(bounds.Dx()))), 1)
	dst := image.NewRGBA(image.Rect(0, 0, width, height))
	xdraw.CatmullRom.Scale(dst, dst.Bounds(), src, bounds, xdraw.Over, nil)

	return dst
}

func (o *optimizer) fetchImage(ctx context.Context, rawURL string) (image.Image, string, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, "", fmt.Errorf("parse image url: %w", err)
	}

	if parsed.Host == "" {
		return o.fetchFromBucket(ctx, rawURL)
	}

	return o.fetchRemote(ctx, parsed)
}

// fetchFromBucket reads a relative image URL from the source bucket with the
// SDK instead of going through public HTTP.
func (o *optimizer) fetchFromBucket(ctx context.Context, rawURL string) (img image.Image, format string, err error) {
	if o.objects == nil {
		return nil, "", errS3NotInitialized
	}

	objectKey := strings.TrimPrefix(rawURL, "/")

	resp, err := o.objects.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(o.bucket),
		Key:    aws.String(objectKey),
	})
	if err != nil {
		return nil, "", fmt.Errorf("failed to get S3 object: %w", err)
	}

	defer func() { err = closeBody(resp.Body, err) }()

	img, format, err = image.Decode(resp.Body)
	if err != nil {
		return nil, "", fmt.Errorf("decode s3 object %s: %w", objectKey, err)
	}

	return img, format, nil
}

// fetchRemote fetches an allow-listed external image. The URL is rebuilt from
// its validated parts, every redirect hop is re-checked against the
// allowlist, and o.client only connects to public addresses.
func (o *optimizer) fetchRemote(ctx context.Context, parsed *url.URL) (img image.Image, format string, err error) {
	if !o.cfg.allows(parsed.Host, parsed.Scheme) {
		return nil, "", fmt.Errorf("%w: %s", errDomainNotPermitted, parsed.Host)
	}

	targetURL := &url.URL{
		Scheme:   parsed.Scheme,
		Host:     parsed.Host,
		Path:     parsed.Path,
		RawQuery: parsed.RawQuery,
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL.String(), http.NoBody)
	if err != nil {
		return nil, "", fmt.Errorf("build image request: %w", err)
	}

	resp, err := o.client.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("fetch remote image: %w", err)
	}

	defer func() { err = closeBody(resp.Body, err) }()

	if resp.StatusCode >= http.StatusBadRequest {
		return nil, "", fmt.Errorf("%w: HTTP %d", errUpstreamStatus, resp.StatusCode)
	}

	data, err := readCapped(resp.Body, maxRemoteImageBytes)
	if err != nil {
		return nil, "", err
	}

	img, format, err = image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, "", fmt.Errorf("decode remote image: %w", err)
	}

	return img, format, nil
}

// readCapped reads all of reader, failing with errImageTooLarge instead of
// buffering more than limit bytes.
func readCapped(reader io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read remote image: %w", err)
	}

	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%w (%d bytes)", errImageTooLarge, limit)
	}

	return data, nil
}

// closeBody closes a response body and folds a close failure into err.
func closeBody(body io.Closer, err error) error {
	closeErr := body.Close()
	if closeErr != nil {
		return errors.Join(err, fmt.Errorf("close response body: %w", closeErr))
	}

	return err
}

// newRemoteClient builds the HTTP client for remote images: bounded by
// timeout, never using an environment proxy (which would bypass dial), and
// re-validating every redirect against cfg.
func newRemoteClient(cfg *ImageOptConfig, dial dialFunc, timeout time.Duration) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy:               nil,
			DialContext:         dial,
			TLSHandshakeTimeout: timeout,
			ForceAttemptHTTP2:   true,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return checkRedirect(cfg, req, via)
		},
		Timeout: timeout,
	}
}

func checkRedirect(cfg *ImageOptConfig, req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return errTooManyRedirects
	}

	if !cfg.allows(req.URL.Host, req.URL.Scheme) {
		return fmt.Errorf("%w: %s", errRedirectBlocked, req.URL.Host)
	}

	return nil
}

// allows reports whether a remote host (as it appears in a URL, port
// included) may be fetched. Private and local hosts are never allowed;
// otherwise the host must match AllowedDomains or a RemotePattern.
func (c *ImageOptConfig) allows(host, scheme string) bool {
	if scheme != "http" && scheme != "https" {
		return false
	}

	if isPrivateOrLocal(host) {
		return false
	}

	return c.domainAllowed(host) || c.patternAllowed(host, scheme)
}

func (c *ImageOptConfig) domainAllowed(host string) bool {
	for _, domain := range c.AllowedDomains {
		clean := strings.TrimSpace(domain)
		if clean != "" && (host == clean || strings.HasPrefix(host, clean+":")) {
			return true
		}
	}

	return false
}

func (c *ImageOptConfig) patternAllowed(host, scheme string) bool {
	for _, pattern := range c.RemotePatterns {
		if pattern.Protocol != "" && pattern.Protocol != scheme {
			continue
		}

		if pattern.Hostname != "" && !matchHostname(host, pattern.Hostname) {
			continue
		}

		return true
	}

	return false
}

func matchHostname(host, pattern string) bool {
	// Support wildcards like *.example.com.
	if strings.HasPrefix(pattern, "*.") {
		suffix := pattern[1:] // .example.com.

		return strings.HasSuffix(host, suffix)
	}

	return host == pattern
}

func errResponse(code int, msg string) events.APIGatewayV2HTTPResponse {
	return events.APIGatewayV2HTTPResponse{
		StatusCode: code,
		Headers: map[string]string{
			headerContentType: "text/plain",
		},
		Body: msg,
	}
}

// newS3Client loads the AWS config. A failure is reported and returns nil,
// which leaves the S3 path disabled rather than stopping the Lambda, so
// remote images keep working.
func newS3Client(ctx context.Context, load awsConfigLoader) *s3.Client {
	cfg, err := load(ctx)
	if err != nil {
		fmt.Printf("Warning: failed to initialize AWS config: %v\n", err)

		return nil
	}

	return s3.NewFromConfig(cfg)
}

// awsConfigLoader matches config.LoadDefaultConfig without its options.
type awsConfigLoader func(ctx context.Context) (aws.Config, error)

func loadDefaultAWSConfig(ctx context.Context) (aws.Config, error) {
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		return aws.Config{}, fmt.Errorf("load default aws config: %w", err)
	}

	return cfg, nil
}

func main() {
	cfg := loadImageConfig(os.Getenv)
	opt := newOptimizer(&cfg, os.Getenv(envSourceBucket), nil)

	// Assign only a non-nil client: a nil *s3.Client stored in the interface
	// would not compare equal to nil and the S3 path would panic.
	if client := newS3Client(context.Background(), loadDefaultAWSConfig); client != nil {
		opt.objects = client
	}

	lambda.Start(opt.handle)
}
