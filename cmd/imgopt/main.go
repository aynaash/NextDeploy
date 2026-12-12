// Command imgopt is the AWS Lambda behind next/image on the serverless
// target. It validates the request as Next's own optimizer does, fetches the
// source image (build output from the S3 bucket, other local URLs through the
// app so middleware runs, absolute URLs from an allow-listed remote origin),
// resizes it and returns it base64-encoded through its Function URL.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"regexp"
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
	_ "golang.org/x/image/webp" // registers the WebP decoder with image.Decode.
)

// ImageOptConfig is IMAGE_CONFIG_JSON: Next's resolved images config, as
// the build wrote it to required-server-files.json (config.images). Field
// names follow Next so the deploy passes the object through unchanged.
type ImageOptConfig struct {
	AllowedDomains []string  `json:"domains"`
	RemotePatterns []Pattern `json:"remotePatterns"`
	// LocalPatterns nil means every local image is allowed (Next's
	// hasLocalMatch); Next 16 defaults it to [{pathname: "**", search: ""}].
	LocalPatterns          []LocalPattern `json:"localPatterns"`
	DeviceSizes            []int          `json:"deviceSizes"`
	ImageSizes             []int          `json:"imageSizes"`
	Qualities              []int          `json:"qualities"`
	Formats                []string       `json:"formats"`
	DangerouslyAllowSVG    bool           `json:"dangerouslyAllowSVG"`
	ContentSecurityPolicy  string         `json:"contentSecurityPolicy,omitempty"`
	ContentDispositionType string         `json:"contentDispositionType,omitempty"`
}

// Pattern is one images.remotePatterns entry. A nil field was absent, which
// matches anything; Port "" (present) allows only the default port and
// Search "" only an empty query (Next's matchRemotePattern).
type Pattern struct {
	Protocol string  `json:"protocol,omitempty"`
	Hostname string  `json:"hostname"`
	Port     *string `json:"port,omitempty"`
	Pathname *string `json:"pathname,omitempty"`
	Search   *string `json:"search,omitempty"`
}

// LocalPattern is one images.localPatterns entry (Next's matchLocalPattern).
type LocalPattern struct {
	Pathname *string `json:"pathname,omitempty"`
	Search   *string `json:"search,omitempty"`
}

const (
	envSourceBucket = "SOURCE_BUCKET"
	envImageConfig  = "IMAGE_CONFIG_JSON"
	// envAppOrigin is the main app's Function URL ("https://<id>.lambda-url.
	// <region>.on.aws"). Local images are fetched through it so the app's
	// middleware runs, as Next's own optimizer does (fetchInternalImage).
	envAppOrigin = "APP_ORIGIN"
	// envOriginGuard is the per-app secret CloudFront adds to origin
	// requests (headerOriginGuard). Requests without it are refused, and
	// internal fetches send it to the app.
	envOriginGuard = "ND_ORIGIN_SECRET"
	// headerOriginGuard carries envOriginGuard.
	headerOriginGuard = "X-Nextdeploy-Origin-Secret"

	maxRedirects = 10
	// maxURLLength is Next's limit on the url parameter.
	maxURLLength = 3072
	maxQuality   = 100

	// remoteFetchTimeout bounds the whole remote fetch (connect, headers and
	// body). Next.js's own optimizer gives up on an upstream after 7s; without
	// it a slow-drip origin holds the Lambda until its 30s timeout.
	remoteFetchTimeout = 7 * time.Second
	// maxRemoteImageBytes caps how much of a remote body is read, matching
	// Next.js's default images.maximumResponseBody (50 MB).
	maxRemoteImageBytes = 50 << 20

	// staticPrefix is the build output CloudFront itself serves from S3,
	// without middleware; imgopt reads it from the bucket too.
	staticPrefix = "/_next/static/"

	headerContentType  = "Content-Type"
	headerCacheControl = "Cache-Control"
	headerCSP          = "Content-Security-Policy"
	headerDisposition  = "Content-Disposition"
	cacheImmutable     = "public, max-age=31536000, immutable"
	// Next's default images.contentSecurityPolicy and contentDispositionType:
	// sandboxes served images (especially SVGs) so scripts cannot run in the
	// app's origin.
	defaultImageCSP         = "script-src 'none'; frame-src 'none'; sandbox;"
	defaultImageDisposition = "attachment"
	mimeJPEG                = "image/jpeg"
	mimePNG                 = "image/png"
	mimeSVG                 = "image/svg+xml"
	mimeText                = "text/plain"
	formatPNG               = "png"
	defaultHTTPPort         = "80"
	defaultHTTPSPort        = "443"
	schemeHTTP              = "http"
	schemeHTTPS             = "https"

	msgURLRequired      = `"url" parameter is required`
	msgURLTooLong       = `"url" parameter is too long`
	msgURLProtoRelative = `"url" parameter cannot be a protocol-relative URL (//)`
	msgURLRecursive     = `"url" parameter cannot be recursive`
	msgURLNotAllowed    = `"url" parameter is not allowed`
	msgURLInvalid       = `"url" parameter is invalid`
	msgWRequired        = `"w" parameter (width) is required`
	msgWInvalid         = `"w" parameter (width) must be an integer greater than 0`
	msgQRequired        = `"q" parameter (quality) is required`
	msgQInvalid         = `"q" parameter (quality) must be an integer between 1 and 100`
	msgInternalInvalid  = `"url" parameter is valid but internal response is invalid`
	msgUpstreamInvalid  = `"url" parameter is valid but upstream response is invalid`
	msgTypeNotAllowed   = `"url" parameter is valid but image type is not allowed`
)

var (
	errS3NotInitialized   = errors.New("s3 client is not initialized")
	errNoAppOrigin        = errors.New("APP_ORIGIN is not set")
	errBadAppOrigin       = errors.New("APP_ORIGIN must be an http(s) origin with no path, query or credentials")
	errLocalPath          = errors.New("local image path could leave the app origin")
	errDomainNotPermitted = errors.New("domain is not permitted")
	errTooManyRedirects   = errors.New("stopped after 10 redirects")
	errRedirectBlocked    = errors.New("redirect to disallowed domain blocked")
	errUpstreamStatus     = errors.New("upstream returned an error status")
	errImageTooLarge      = errors.New("remote image exceeds the size limit")
	errInternalStatus     = errors.New("internal image response failed")
	errEmptyImage         = errors.New("image response is empty")
)

// recursivePath is Next's check that a local url is not /_next/image itself.
var recursivePath = regexp.MustCompile(`/_next/image($|/)`)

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
	// internal fetches local images from the app; it never follows redirects.
	internal *http.Client
	// appOrigin is APP_ORIGIN parsed once at startup (see parseAppOrigin);
	// nil when it is unset or invalid.
	appOrigin    *url.URL
	originSecret string
}

// newOptimizer builds an optimizer whose remote fetches only ever connect to
// public addresses (see dialPublic).
func newOptimizer(cfg *ImageOptConfig, bucket string, objects objectGetter) *optimizer {
	opt := &optimizer{
		cfg: *cfg, bucket: bucket, objects: objects, client: nil,
		internal: &http.Client{
			Transport: nil,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
			Jar:     nil,
			Timeout: remoteFetchTimeout,
		},
		appOrigin: nil, originSecret: "",
	}
	opt.client = newRemoteClient(&opt.cfg, dialPublic, remoteFetchTimeout)

	return opt
}

// loadImageConfig reads the optimizer config from the environment. A bad
// IMAGE_CONFIG_JSON is reported and Next's defaults apply.
func loadImageConfig(getenv func(string) string) ImageOptConfig {
	var cfg ImageOptConfig

	if configJSON := getenv(envImageConfig); configJSON != "" {
		err := json.Unmarshal([]byte(configJSON), &cfg)
		if err != nil {
			fmt.Printf("Warning: failed to parse IMAGE_CONFIG_JSON: %v\n", err)
		}
	}

	if len(cfg.DeviceSizes) == 0 {
		cfg.DeviceSizes = defaultDeviceSizes()
	}

	if cfg.ImageSizes == nil {
		cfg.ImageSizes = defaultImageSizes()
	}

	if cfg.Qualities == nil {
		cfg.Qualities = []int{defaultQuality}
	}

	return cfg
}

// defaultQuality is Next 16's images.qualities default ([75]).
const defaultQuality = 75

// defaultDeviceSizes mirrors Next.js's default images.deviceSizes.
func defaultDeviceSizes() []int {
	return []int{640, 750, 828, 1080, 1200, 1920, 2048, 3840}
}

// defaultImageSizes mirrors Next 16's default images.imageSizes.
func defaultImageSizes() []int {
	return []int{32, 48, 64, 96, 128, 256, 384}
}

// imageRequest is a validated /_next/image request.
type imageRequest struct {
	href     string
	parsed   *url.URL
	absolute bool
	width    int
	quality  int
}

// validate applies Next's ImageOptimizerCache.validateParams, with its
// messages. It returns "" and the request, or the 400 message.
func (o *optimizer) validate(params map[string]string) (req *imageRequest, msg string) {
	href := params["url"]

	switch {
	case href == "":
		return nil, msgURLRequired
	case len(href) > maxURLLength:
		return nil, msgURLTooLong
	case strings.HasPrefix(href, "//"):
		return nil, msgURLProtoRelative
	}

	req = &imageRequest{href: href, parsed: nil, absolute: !strings.HasPrefix(href, "/"), width: 0, quality: 0}

	parsed, err := url.Parse(href)
	if err != nil {
		return nil, msgURLInvalid
	}

	req.parsed = parsed

	msg = o.validateSource(req)
	if msg != "" {
		return nil, msg
	}

	return o.validateSize(req, params)
}

// validateSource checks the url against localPatterns, or against domains
// and remotePatterns for an absolute one.
func (o *optimizer) validateSource(req *imageRequest) string {
	if !req.absolute {
		decoded, err := url.PathUnescape(req.parsed.EscapedPath())
		if err != nil {
			decoded = req.parsed.Path
		}

		if recursivePath.MatchString(decoded) {
			return msgURLRecursive
		}

		if !o.cfg.localAllowed(req.parsed) {
			return msgURLNotAllowed
		}

		return ""
	}

	if req.parsed.Scheme != schemeHTTP && req.parsed.Scheme != schemeHTTPS || req.parsed.Host == "" {
		return msgURLInvalid
	}

	if !o.cfg.allowsURL(req.parsed) {
		return msgURLNotAllowed
	}

	return ""
}

// validateSize checks w and q against the configured sizes and qualities.
func (o *optimizer) validateSize(req *imageRequest, params map[string]string) (valid *imageRequest, msg string) {
	width, msg := o.validWidth(params["w"])
	if msg != "" {
		return nil, msg
	}

	if params["q"] == "" {
		return nil, msgQRequired
	}

	quality, msg := o.validQuality(params["q"])
	if msg != "" {
		return nil, msg
	}

	req.width, req.quality = width, quality

	return req, ""
}

// validWidth is the w check: required, digits, and one of the sizes.
func (o *optimizer) validWidth(raw string) (width int, msg string) {
	if raw == "" {
		return 0, msgWRequired
	}

	width, err := strconv.Atoi(raw)
	if !isDigits(raw) || err != nil || width <= 0 {
		return 0, msgWInvalid
	}

	if !slices.Contains(o.cfg.DeviceSizes, width) && !slices.Contains(o.cfg.ImageSizes, width) {
		return 0, fmt.Sprintf(`"w" parameter (width) of %d is not allowed`, width)
	}

	return width, ""
}

// validQuality is the q check: digits, 1 to 100, and one of the qualities.
func (o *optimizer) validQuality(raw string) (quality int, msg string) {
	quality, err := strconv.Atoi(raw)
	if !isDigits(raw) || err != nil || quality < 1 || quality > maxQuality {
		return 0, msgQInvalid
	}

	if len(o.cfg.Qualities) > 0 && !slices.Contains(o.cfg.Qualities, quality) {
		return 0, fmt.Sprintf(`"q" parameter (quality) of %s is not allowed`, raw)
	}

	return quality, ""
}

// isDigits is Next's /^[0-9]+$/.
func isDigits(raw string) bool {
	return raw != "" && strings.Trim(raw, "0123456789") == ""
}

// originSecretOK checks the CloudFront origin header in constant time.
// With no secret configured (a deploy migrating from an AWS_IAM Function URL,
// before the secret is set) only a request Lambda already authenticated with
// IAM passes: the Function URL is public once it is on auth type NONE, so
// letting everything through would leave it open whenever the variable is
// missing.
func (o *optimizer) originSecretOK(req *events.APIGatewayV2HTTPRequest) bool {
	if o.originSecret == "" {
		return iamAuthorized(req)
	}

	var given string

	for name, value := range req.Headers {
		if strings.EqualFold(name, headerOriginGuard) {
			given = value
		}
	}

	want := sha256.Sum256([]byte(o.originSecret))
	got := sha256.Sum256([]byte(given))

	return subtle.ConstantTimeCompare(want[:], got[:]) == 1
}

// iamAuthorized reports whether the Function URL authenticated the caller
// with IAM (auth type AWS_IAM fills requestContext.authorizer.iam).
func iamAuthorized(req *events.APIGatewayV2HTTPRequest) bool {
	return req.RequestContext.Authorizer != nil && req.RequestContext.Authorizer.IAM != nil
}

func (o *optimizer) handle(
	ctx context.Context, req *events.APIGatewayV2HTTPRequest,
) (events.APIGatewayV2HTTPResponse, error) {
	if !o.originSecretOK(req) {
		// The value is never logged.
		fmt.Println("Refused a request without the CloudFront origin secret")

		return errResponse(http.StatusForbidden, "Forbidden"), nil
	}

	imgReq, msg := o.validate(req.QueryStringParameters)
	if msg != "" {
		return errResponse(http.StatusBadRequest, msg), nil
	}

	source, err := o.fetchSource(ctx, imgReq)
	if err != nil {
		fmt.Printf("Error fetching image %s: %v\n", imgReq.href, err)

		return fetchErrorResponse(err), nil
	}

	return o.optimize(source, imgReq)
}

// sourceImage is a fetched source: its bytes and the type they declare.
type sourceImage struct {
	data        []byte
	contentType string
}

// fetchErrorResponse maps a fetch failure to Next's status and message.
func fetchErrorResponse(err error) events.APIGatewayV2HTTPResponse {
	if status, ok := errors.AsType[*statusError](err); ok {
		code := status.code
		if code < http.StatusBadRequest {
			code = http.StatusInternalServerError
		}

		return errResponse(code, msgInternalInvalid)
	}

	if errors.Is(err, errDomainNotPermitted) || errors.Is(err, errRedirectBlocked) {
		return errResponse(http.StatusBadRequest, msgURLNotAllowed)
	}

	return errResponse(http.StatusNotFound, "could not fetch image")
}

// statusError is a non-2xx answer from the app for a local image.
type statusError struct {
	code int
}

func (e *statusError) Error() string {
	return fmt.Sprintf("%v: HTTP %d", errInternalStatus, e.code)
}

func (*statusError) Unwrap() error { return errInternalStatus }

// optimize resizes and re-encodes a source. Types Go cannot decode or must
// not re-encode are served as they are, as Next does for animated images:
// animated GIF, WebP and AVIF without a decoder, and SVG only when
// dangerouslyAllowSVG is on.
func (o *optimizer) optimize(source *sourceImage, req *imageRequest) (events.APIGatewayV2HTTPResponse, error) {
	kind := sniffImage(source.data)

	switch {
	case kind == mimeSVG:
		if !o.cfg.DangerouslyAllowSVG {
			return errResponse(http.StatusBadRequest, msgTypeNotAllowed), nil
		}

		return o.imageResponse(source.data, mimeSVG), nil
	case kind == "":
		return errResponse(http.StatusBadRequest, msgUpstreamInvalid), nil
	case kind == mimeGIF && isAnimatedGIF(source.data):
		return o.imageResponse(source.data, mimeGIF), nil
	}

	src, format := decodeImage(source.data)
	if src == nil {
		// A type we recognize but cannot decode (AVIF, animated WebP):
		// served unoptimized rather than failing the image.
		return o.imageResponse(source.data, kind), nil
	}

	if req.width < src.Bounds().Dx() {
		src = resizeToWidth(src, req.width)
	}

	body, contentType, err := encodeImage(src, format, req.quality)
	if err != nil {
		fmt.Printf("Error encoding image: %v\n", err)

		return errResponse(http.StatusInternalServerError, "could not encode image"), nil
	}

	return o.imageResponse(body, contentType), nil
}

// maxDecodePixels caps width*height before a full decode. The byte cap on the
// download does not bound memory: a flat-color PNG of 30000x30000 is a few
// kilobytes but decodes into gigabytes and kills the 512 MB function. 50
// megapixels (about 200 MB as RGBA) covers camera-sized photos.
const maxDecodePixels = 50_000_000

// decodeImage decodes data, or returns a nil image (logged) when Go has no
// decoder for it or the header declares more than maxDecodePixels.
func decodeImage(data []byte) (img image.Image, format string) {
	header, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		fmt.Printf("Serving the source unoptimized: %v\n", err)

		return nil, ""
	}

	if header.Width <= 0 || header.Height <= 0 || header.Width > maxDecodePixels/header.Height {
		fmt.Printf("Serving the source unoptimized: %dx%d is over the %d pixel limit\n",
			header.Width, header.Height, maxDecodePixels)

		return nil, ""
	}

	img, format, err = image.Decode(bytes.NewReader(data))
	if err != nil {
		fmt.Printf("Serving the source unoptimized: %v\n", err)

		return nil, ""
	}

	return img, format
}

// imageResponse is a 200 with Next's immutable cache and image-sandboxing
// headers (Content-Security-Policy and Content-Disposition).
func (o *optimizer) imageResponse(body []byte, contentType string) events.APIGatewayV2HTTPResponse {
	csp := o.cfg.ContentSecurityPolicy
	if csp == "" {
		csp = defaultImageCSP
	}

	disposition := o.cfg.ContentDispositionType
	if disposition == "" {
		disposition = defaultImageDisposition
	}

	return events.APIGatewayV2HTTPResponse{
		StatusCode:      http.StatusOK,
		IsBase64Encoded: true,
		Headers: map[string]string{
			headerContentType:  contentType,
			headerCacheControl: cacheImmutable,
			headerCSP:          csp,
			headerDisposition:  disposition,
		},
		Body: base64.StdEncoding.EncodeToString(body),
	}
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

// fetchSource reads the source image: build output under /_next/static/
// from the bucket (CloudFront serves the same objects publicly, without
// middleware), any other local url through the app so its middleware runs,
// and an absolute url from the allow-listed remote origin.
func (o *optimizer) fetchSource(ctx context.Context, req *imageRequest) (*sourceImage, error) {
	if req.absolute {
		return o.fetchRemote(ctx, req.parsed)
	}

	if strings.HasPrefix(req.parsed.Path, staticPrefix) {
		return o.fetchFromBucket(ctx, strings.TrimPrefix(req.parsed.Path, "/"))
	}

	return o.fetchInternal(ctx, req.parsed)
}

// fetchInternal GETs a local image from the app's own origin, like Next's
// fetchInternalImage: no viewer cookies or headers, no redirects followed,
// and only a 2xx body counts. The origin secret lets the request through
// the bridge's check.
func (o *optimizer) fetchInternal(ctx context.Context, local *url.URL) (img *sourceImage, err error) {
	target, err := o.internalURL(local)
	if err != nil {
		return nil, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("build internal image request: %w", err)
	}

	if o.originSecret != "" {
		httpReq.Header.Set(headerOriginGuard, o.originSecret)
	}

	resp, err := o.internal.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("fetch internal image: %w", err)
	}

	defer func() { err = closeBody(resp.Body, err) }()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, &statusError{code: resp.StatusCode}
	}

	data, err := readCapped(resp.Body, maxRemoteImageBytes)
	if err != nil {
		return nil, err
	}

	if len(data) == 0 {
		return nil, errEmptyImage
	}

	return &sourceImage{data: data, contentType: resp.Header.Get(headerContentType)}, nil
}

// internalURL builds the app URL for a local image from the fixed origin's
// scheme and host and the local path and query only, so nothing in the
// image url can change where the request goes.
func (o *optimizer) internalURL(local *url.URL) (*url.URL, error) {
	origin := o.appOrigin
	if origin == nil {
		return nil, errNoAppOrigin
	}

	if !strings.HasPrefix(local.Path, "/") || strings.HasPrefix(local.Path, "//") ||
		strings.Contains(local.Path, `\`) || strings.Contains(local.RawPath, `\`) ||
		local.Scheme != "" || local.Host != "" || local.User != nil {
		return nil, errLocalPath
	}

	target := &url.URL{
		Scheme:   origin.Scheme,
		Host:     origin.Host,
		Path:     local.Path,
		RawPath:  local.RawPath,
		RawQuery: local.RawQuery,
	}

	if target.Host != origin.Host {
		return nil, errLocalPath
	}

	return target, nil
}

// parseAppOrigin parses APP_ORIGIN once: an http or https URL with a host and
// nothing else (a trailing slash is allowed).
func parseAppOrigin(raw string) (*url.URL, error) {
	origin, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errBadAppOrigin, err)
	}

	if !isBareOrigin(origin) {
		return nil, errBadAppOrigin
	}

	return &url.URL{Scheme: origin.Scheme, Host: origin.Host}, nil
}

// isBareOrigin reports whether origin is scheme://host[:port] with at most a
// trailing slash: no credentials, path, query or fragment.
func isBareOrigin(origin *url.URL) bool {
	if origin.Scheme != schemeHTTPS && origin.Scheme != schemeHTTP || origin.Host == "" || origin.User != nil {
		return false
	}

	return origin.Opaque == "" && (origin.Path == "" || origin.Path == "/") &&
		origin.RawQuery == "" && !origin.ForceQuery && origin.Fragment == ""
}

// fetchFromBucket reads build output from the source bucket with the SDK.
func (o *optimizer) fetchFromBucket(ctx context.Context, objectKey string) (img *sourceImage, err error) {
	if o.objects == nil {
		return nil, errS3NotInitialized
	}

	resp, err := o.objects.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(o.bucket),
		Key:    aws.String(objectKey),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get S3 object: %w", err)
	}

	defer func() { err = closeBody(resp.Body, err) }()

	data, err := readCapped(resp.Body, maxRemoteImageBytes)
	if err != nil {
		return nil, err
	}

	return &sourceImage{data: data, contentType: aws.ToString(resp.ContentType)}, nil
}

// fetchRemote fetches an allow-listed external image. The URL is rebuilt from
// its validated parts, every redirect hop is re-checked against the
// allowlist, and o.client only connects to public addresses.
func (o *optimizer) fetchRemote(ctx context.Context, parsed *url.URL) (img *sourceImage, err error) {
	if !o.cfg.allowsURL(parsed) {
		return nil, fmt.Errorf("%w: %s", errDomainNotPermitted, parsed.Host)
	}

	targetURL := &url.URL{
		Scheme:   parsed.Scheme,
		Host:     parsed.Host,
		Path:     parsed.Path,
		RawPath:  parsed.RawPath,
		RawQuery: parsed.RawQuery,
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL.String(), http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("build image request: %w", err)
	}

	resp, err := o.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch remote image: %w", err)
	}

	defer func() { err = closeBody(resp.Body, err) }()

	if resp.StatusCode >= http.StatusBadRequest {
		return nil, fmt.Errorf("%w: HTTP %d", errUpstreamStatus, resp.StatusCode)
	}

	data, err := readCapped(resp.Body, maxRemoteImageBytes)
	if err != nil {
		return nil, err
	}

	return &sourceImage{data: data, contentType: resp.Header.Get(headerContentType)}, nil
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

	if !cfg.allowsURL(req.URL) {
		return fmt.Errorf("%w: %s", errRedirectBlocked, req.URL.Host)
	}

	return nil
}

// allows reports whether a remote host (as it appears in a URL, port
// included) may be fetched at the root path; see allowsURL.
func (c *ImageOptConfig) allows(host, scheme string) bool {
	return c.allowsURL(&url.URL{Scheme: scheme, Host: host, Path: "/"})
}

// allowsURL reports whether a remote URL may be fetched: never a private or
// local host; otherwise its hostname must be in domains or the URL must
// match a remotePatterns entry (Next's hasRemoteMatch).
func (c *ImageOptConfig) allowsURL(target *url.URL) bool {
	if target.Scheme != schemeHTTP && target.Scheme != schemeHTTPS {
		return false
	}

	if isPrivateOrLocal(target.Host) {
		return false
	}

	return c.domainAllowed(target.Host) || c.patternAllowed(target)
}

func (c *ImageOptConfig) domainAllowed(host string) bool {
	hostname := strings.ToLower(hostWithoutPort(host))

	for _, domain := range c.AllowedDomains {
		clean := strings.ToLower(strings.TrimSpace(domain))
		if clean != "" && hostname == clean {
			return true
		}
	}

	return false
}

func (c *ImageOptConfig) patternAllowed(target *url.URL) bool {
	for i := range c.RemotePatterns {
		if c.RemotePatterns[i].matches(target) {
			return true
		}
	}

	return false
}

// matches is Next's matchRemotePattern.
func (p *Pattern) matches(target *url.URL) bool {
	if p.Protocol != "" && strings.TrimSuffix(p.Protocol, ":") != target.Scheme {
		return false
	}

	if p.Port != nil && *p.Port != urlPort(target) {
		return false
	}

	if p.Hostname == "" || !matchHost(p.Hostname, strings.ToLower(target.Hostname())) {
		return false
	}

	if p.Search != nil && *p.Search != urlSearch(target) {
		return false
	}

	return matchPath(patternOrAny(p.Pathname), urlPathname(target))
}

// localAllowed is Next's hasLocalMatch: no localPatterns allows everything.
func (c *ImageOptConfig) localAllowed(local *url.URL) bool {
	if c.LocalPatterns == nil {
		return true
	}

	for _, pattern := range c.LocalPatterns {
		if pattern.Search != nil && *pattern.Search != urlSearch(local) {
			continue
		}

		if matchPath(patternOrAny(pattern.Pathname), urlPathname(local)) {
			return true
		}
	}

	return false
}

// patternOrAny is a pattern's pathname, "**" when absent.
func patternOrAny(pathname *string) string {
	if pathname == nil {
		return "**"
	}

	return *pathname
}

// urlPort is WHATWG URL.port: "" for the scheme's default port.
func urlPort(target *url.URL) string {
	port := target.Port()
	if (target.Scheme == schemeHTTPS && port == defaultHTTPSPort) ||
		(target.Scheme == schemeHTTP && port == defaultHTTPPort) {
		return ""
	}

	return port
}

// urlSearch is WHATWG URL.search: "?" plus the query, or "".
func urlSearch(target *url.URL) string {
	if target.RawQuery == "" {
		return ""
	}

	return "?" + target.RawQuery
}

// urlPathname is WHATWG URL.pathname: the escaped path, "/" when empty.
func urlPathname(target *url.URL) string {
	path := target.EscapedPath()
	if path == "" {
		return "/"
	}

	return path
}

func errResponse(code int, msg string) events.APIGatewayV2HTTPResponse {
	return events.APIGatewayV2HTTPResponse{
		StatusCode: code,
		Headers: map[string]string{
			headerContentType: mimeText,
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
	lambda.Start(optimizerFromEnv(os.Getenv, loadDefaultAWSConfig, os.Stdout).handle)
}

// optimizerFromEnv builds the optimizer main runs from the Lambda's
// environment: the image config, the source bucket, APP_ORIGIN (parsed once;
// an invalid value turns local images off), the origin secret and the S3
// client. Warnings go to logs.
func optimizerFromEnv(getenv func(string) string, loadConfig awsConfigLoader, logs io.Writer) *optimizer {
	cfg := loadImageConfig(getenv)
	opt := newOptimizer(&cfg, getenv(envSourceBucket), nil)
	warn := log.New(logs, "", 0)

	if raw := getenv(envAppOrigin); raw != "" {
		origin, err := parseAppOrigin(raw)
		if err != nil {
			warn.Printf("Warning: local images are disabled: %v", err)
		}

		opt.appOrigin = origin
	}

	opt.originSecret = getenv(envOriginGuard)
	if opt.originSecret == "" {
		// originSecretOK then serves every request: the Function URL (auth
		// NONE) is open to anyone who finds it.
		warn.Printf("WARNING: %s is not set, so requests that bypass CloudFront are served. "+
			"Redeploy with nextdeploy to set it.", envOriginGuard)
	}

	// Assign only a non-nil client: a nil *s3.Client stored in the interface
	// would not compare equal to nil and the S3 path would panic.
	if client := newS3Client(context.Background(), loadConfig); client != nil {
		opt.objects = client
	}

	return opt
}
