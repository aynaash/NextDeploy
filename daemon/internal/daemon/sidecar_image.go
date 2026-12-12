package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/gif" // Registers the GIF decoder so image.DecodeConfig can identify (and refuse) GIFs.
	"image/jpeg"
	_ "image/png" // Registers the PNG decoder used by image.Decode.
	"io"
	"io/fs"
	"math"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	xdraw "golang.org/x/image/draw"

	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

const (
	maxImageBytes           = 20 << 20
	maxImagePixels          = 12_000_000
	maxImageOutputPixels    = 8_000_000
	maxImageOutputDimension = 4096
	imageMemoryBudget       = 256 << 20
	maxEncodedImageBytes    = 20 << 20
)

const (
	// imageHandlerHeaderValue tags responses the Go image optimizer produced.
	imageHandlerHeaderValue = "go-image"
	// imageLoaderDefault is the only next.config image loader the Go path serves.
	imageLoaderDefault = "default"
	// imageFormatJPEG and imageFormatPNG are image package format names.
	imageFormatJPEG = "jpeg"
	// imageFormatWebP is Next's default images.formats entry.
	imageFormatWebP = "image/webp"
	imageFormatPNG  = "png"
	// imageURLSchemeHTTP and imageURLSchemeHTTPS are the remote schemes allowed.
	imageURLSchemeHTTP  = "http"
	imageURLSchemeHTTPS = "https"
	// defaultImageQuality is Next.js's default q when the query omits it.
	defaultImageQuality = 75
	// maxImageQuality is the highest JPEG quality a query may ask for.
	maxImageQuality = 100
	// defaultImageCacheTTLSeconds is Next.js's floor for optimized image caching.
	defaultImageCacheTTLSeconds = 60
	// imageCacheFilePerm keeps cached images readable by the daemon group only.
	imageCacheFilePerm os.FileMode = 0o640
	// imageDialTimeout bounds connecting to a remote image host.
	imageDialTimeout = 5 * time.Second
	// imageDialKeepAlive is the TCP keep-alive for remote image connections.
	imageDialKeepAlive = 30 * time.Second
	// imageBytesPerPixel is the RGBA cost of one decoded pixel.
	imageBytesPerPixel = 4
)

// PNG header layout (signature, then the IHDR chunk) and the values that make
// a PNG unsupported by the Go encoder path.
const (
	pngMinHeaderLen       = 26
	pngSignatureLen       = 8
	pngBitDepthOffset     = 24
	pngColorTypeOffset    = 25
	pngMaxBitDepth        = 8
	pngColorTypeGrayAlpha = 4
	pngColorTypeRGBA      = 6
)

// Accept header specificity, from least to most specific.
const (
	acceptSpecificityNone     = -1
	acceptSpecificityAny      = 0
	acceptSpecificityWildcard = 1
	acceptSpecificityExact    = 2
)

var (
	errImageOutputTooLarge = errors.New("encoded image exceeds output size limit")
	errImageSourceTooLarge = errors.New("image source exceeds input size limit")

	// Query validation failures; the text is the HTTP 400 response body.
	errImageQueryInvalid         = errors.New("invalid image optimization query")
	errImageWidthInvalid         = errors.New("invalid image width")
	errImageWidthNotConfigured   = errors.New("image width is not configured")
	errImageQualityInvalid       = errors.New("invalid image quality")
	errImageQualityNotConfigured = errors.New("image quality is not configured")

	// Source loading failures; the text is the HTTP response body and also
	// drives imageSourceErrorStatus.
	errImageLocalPathInvalid       = errors.New("invalid local image path")
	errImageLocalNotRegular        = errors.New("invalid local image")
	errImageRemoteURLInvalid       = errors.New("invalid remote image URL")
	errImageRemoteHostNotPermitted = errors.New("remote image host is not permitted")
	errImageRemoteHTTPStatus       = errors.New("remote image returned HTTP")
	errImageHostNoAddresses        = errors.New("remote image host resolved to no addresses")
	errImageHostNonPublic          = errors.New("remote image host resolves to a non-public address")
)

// imageOptimizationRequest is a validated /_next/image query.
type imageOptimizationRequest struct {
	sourceURL string
	width     int
	quality   int
}

type limitedImageBuffer struct {
	buffer bytes.Buffer
	limit  int
}

func (b *limitedImageBuffer) Write(p []byte) (int, error) {
	if b.buffer.Len()+len(p) > b.limit {
		return 0, errImageOutputTooLarge
	}

	written, err := b.buffer.Write(p)
	if err != nil {
		return written, fmt.Errorf("buffer encoded image: %w", err)
	}

	return written, nil
}

func (b *limitedImageBuffer) Bytes() []byte {
	return b.buffer.Bytes()
}

func (s *SidecarHandler) handleImageOptimization(writer http.ResponseWriter, req *http.Request) {
	writer.Header().Set("X-Nextdeploy-Handler", imageHandlerHeaderValue)

	cfg := s.images()
	if reason := imageConfigBypassReason(req.Header.Get("Accept"), cfg); reason != "" {
		s.proxyToNode(writer, req, reason)

		return
	}

	params, err := parseImageOptimizationQuery(req.URL.Query(), s.deviceSizes, cfg)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusBadRequest)

		return
	}

	// The source is checked before the cache: a cached optimization must not
	// outlive a localPatterns or middleware rule that now refuses it.
	plan, err := s.planImageSource(params.sourceURL)
	if err != nil {
		status, body := imageSourceErrorResponse(err)
		http.Error(writer, body, status)

		return
	}

	if plan.nodeReason != "" {
		s.proxyToNode(writer, req, plan.nodeReason)

		return
	}

	cachePath := imageCachePath(s.imageCacheDir, params, plan)
	cacheTTL := imageCacheTTLSeconds(cfg)

	if s.serveCachedImage(writer, req, cachePath, imageCacheControl(plan, cacheTTL), cacheTTL) {
		return
	}

	if !s.acquireImageSlot(writer, req) {
		return
	}
	defer func() { <-s.imageSem }()

	s.optimizeAndServeImage(writer, req, params, plan, cachePath, cacheTTL)
}

// imageCacheControl is the Cache-Control Next sends for an optimized image:
// immutable for static imports, otherwise the TTL with must-revalidate.
func imageCacheControl(plan imageSourcePlan, ttl int) string {
	if plan.static {
		return imageStaticCacheControl
	}

	return fmt.Sprintf("public, max-age=%d, must-revalidate", ttl)
}

// serveCachedImage writes a fresh cached optimization, reporting whether it
// did. A missing, stale or unreadable entry falls through to re-optimizing.
func (s *SidecarHandler) serveCachedImage(
	writer http.ResponseWriter, req *http.Request, cachePath, cacheControl string, cacheTTL int,
) bool {
	// #nosec G703 -- cachePath is imageCacheDir plus a sha256 hex name.
	info, err := os.Stat(cachePath)
	if err != nil {
		if !os.IsNotExist(err) {
			s.logf("[gosidecar] inspect optimized image cache %q: %v", cachePath, err)
		}

		return false
	}

	if time.Since(info.ModTime()) >= time.Duration(cacheTTL)*time.Second {
		return false
	}

	// #nosec G304 G703 -- cachePath is imageCacheDir plus a sha256 hex name.
	data, err := os.ReadFile(cachePath)
	if err != nil {
		s.logf("[gosidecar] read optimized image cache %q: %v", cachePath, err)

		return false
	}

	s.writeOptimizedImage(writer, req, data, cacheControl)

	return true
}

// acquireImageSlot takes an optimizer slot without waiting. It answers 503
// when every slot is busy and reports whether the caller now holds a slot.
func (s *SidecarHandler) acquireImageSlot(writer http.ResponseWriter, req *http.Request) bool {
	select {
	case s.imageSem <- struct{}{}:
		return true
	case <-req.Context().Done():
		return false
	default:
		http.Error(writer, "image optimizer is busy", http.StatusServiceUnavailable)

		return false
	}
}

// optimizeAndServeImage loads, transcodes, caches and writes one image. Any
// input the Go path cannot reproduce exactly is handed to Node instead.
func (s *SidecarHandler) optimizeAndServeImage(
	writer http.ResponseWriter, req *http.Request, params imageOptimizationRequest, plan imageSourcePlan,
	cachePath string, cacheTTL int,
) {
	source, err := s.loadPlannedImageSource(req.Context(), params.sourceURL, plan)
	if err != nil {
		if errors.Is(err, errImageSourceTooLarge) {
			s.proxyToNode(writer, req, "image-source-too-large")

			return
		}

		s.logf("[gosidecar] load image source: %v", err)

		status, body := imageSourceErrorResponse(err)
		http.Error(writer, body, status)

		return
	}

	output, reason, err := transcodeImageToJPEG(source, params.width, params.quality)
	if reason != "" {
		s.proxyToNode(writer, req, reason)

		return
	}

	if err != nil {
		http.Error(writer, "failed to encode optimized image", http.StatusInternalServerError)

		return
	}

	err = writeAtomicFile(cachePath, output)
	if err != nil {
		s.logf("[gosidecar] cache optimized image: %v", err)
	}

	s.writeOptimizedImage(writer, req, output, imageCacheControl(plan, cacheTTL))

	s.maybeSweepImageCache(time.Duration(cacheTTL) * time.Second)
}

// maybeSweepImageCache removes expired cache entries at most once per ttl.
// serveCachedImage never serves an entry older than ttl, so they only take
// disk; without the sweep the cache grew for the life of the release.
func (s *SidecarHandler) maybeSweepImageCache(ttl time.Duration) {
	nowSec := time.Now().Unix()
	lastSec := s.imageSweptAt.Load()

	if nowSec-lastSec < int64(ttl/time.Second) || !s.imageSweptAt.CompareAndSwap(lastSec, nowSec) {
		return
	}

	sweepImageCache(s.imageCacheDir, ttl, s.logf)
}

// sweepImageCache deletes the files in dir last written more than ttl ago.
func sweepImageCache(dir string, ttl time.Duration, logf func(format string, args ...any)) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		logf("[gosidecar] sweep image cache %s: %v", dir, err)

		return
	}

	cutoff := time.Now().Add(-ttl)

	for _, entry := range entries {
		info, infoErr := entry.Info()
		if infoErr != nil || !info.Mode().IsRegular() || info.ModTime().After(cutoff) {
			continue
		}

		// #nosec G703 -- dir is imageCacheDir and the name comes from ReadDir.
		removeErr := os.Remove(filepath.Join(dir, entry.Name()))
		if removeErr != nil && !errors.Is(removeErr, fs.ErrNotExist) {
			logf("[gosidecar] remove expired image cache entry %s: %v", entry.Name(), removeErr)
		}
	}
}

func (s *SidecarHandler) writeOptimizedImage(
	writer http.ResponseWriter, req *http.Request, data []byte, cacheControl string,
) {
	writer.Header().Set("X-Nextdeploy-Handler", imageHandlerHeaderValue)
	writer.Header().Set("Content-Type", "image/jpeg")
	writer.Header().Set("Cache-Control", cacheControl)
	writer.Header().Add("Vary", "Accept")
	writer.Header().Set("Content-Length", strconv.Itoa(len(data)))
	s.stats.imageHits.Add(1)
	writer.WriteHeader(http.StatusOK)

	if req.Method == http.MethodHead {
		return
	}

	_, err := writer.Write(data)
	if err != nil {
		s.logf("[gosidecar] write optimized image: %v", err)
	}
}

// loadImageSource validates and loads source on its own; the request path
// plans once and calls loadPlannedImageSource.
func (s *SidecarHandler) loadImageSource(ctx context.Context, source string) ([]byte, error) {
	plan, err := s.planImageSource(source)
	if err != nil {
		return nil, err
	}

	if plan.nodeReason != "" {
		return nil, fmt.Errorf("%w: %s", errImageNeedsNode, plan.nodeReason)
	}

	return s.loadPlannedImageSource(ctx, source, plan)
}

func (s *SidecarHandler) loadPlannedImageSource(
	ctx context.Context, source string, plan imageSourcePlan,
) ([]byte, error) {
	if !plan.remote {
		return s.readLocalImage(plan.root, plan.relative)
	}

	return s.loadRemoteImageSource(ctx, source)
}

// loadRemoteImageSource fetches an allow-listed remote image through the
// public-IP-only image client.
func (s *SidecarHandler) loadRemoteImageSource(ctx context.Context, source string) ([]byte, error) {
	parsed, err := url.Parse(source)
	if err != nil || (parsed.Scheme != imageURLSchemeHTTPS && parsed.Scheme != imageURLSchemeHTTP) ||
		parsed.User != nil || parsed.Host == "" {
		return nil, errImageRemoteURLInvalid
	}

	if !s.remoteImageAllowed(parsed) {
		return nil, errImageRemoteHostNotPermitted
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("create remote image request: %w", err)
	}

	resp, err := s.imageClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch remote image: %w", err)
	}
	defer s.closeImageResource(resp.Body, "remote image body")

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w %d", errImageRemoteHTTPStatus, resp.StatusCode)
	}

	return readImageBytes(resp.Body, "read remote image")
}

// closeImageResource closes a read-only image resource, logging a failure:
// nothing was written, so there is nothing to lose but the descriptor.
func (s *SidecarHandler) closeImageResource(closer io.Closer, what string) {
	err := closer.Close()
	if err != nil {
		s.logf("[gosidecar] close %s: %v", what, err)
	}
}

func (s *SidecarHandler) remoteImageAllowed(target *url.URL) bool {
	cfg := s.images()
	if cfg == nil {
		return false
	}

	for i := range cfg.RemotePatterns {
		if remotePatternMatches(&cfg.RemotePatterns[i], target) {
			return true
		}
	}

	return slices.ContainsFunc(cfg.Domains, func(domain string) bool {
		return exactHostnameMatches(domain, target.Hostname())
	})
}

// imageConfigBypassReason names why Node must handle this image request, or
// returns "" when the Go optimizer can serve it.
func imageConfigBypassReason(accept string, cfg *nextcore.ImageConfig) string {
	if cfg != nil && (cfg.Unoptimized || (cfg.Loader != "" && cfg.Loader != imageLoaderDefault)) {
		return "image-config"
	}

	if !sidecarCanServeJPEG(accept, cfg) {
		return "image-format"
	}

	return ""
}

// parseImageOptimizationQuery validates url, w and q the way Next.js does:
// exactly one url and w, at most one q, w from the configured sizes and q
// from the configured qualities.
func parseImageOptimizationQuery(
	query url.Values, deviceSizes map[int]struct{}, cfg *nextcore.ImageConfig,
) (imageOptimizationRequest, error) {
	var params imageOptimizationRequest

	if len(query["url"]) != 1 || len(query["w"]) != 1 || len(query["q"]) > 1 {
		return params, errImageQueryInvalid
	}

	width, err := strconv.Atoi(query.Get("w"))
	if err != nil || width <= 0 {
		return params, errImageWidthInvalid
	}

	if _, allowed := deviceSizes[width]; !allowed {
		return params, errImageWidthNotConfigured
	}

	quality, err := parseImageQuality(query.Get("q"), cfg)
	if err != nil {
		return params, err
	}

	params.sourceURL = query.Get("url")
	params.width = width
	params.quality = quality

	return params, nil
}

// parseImageQuality validates the q parameter; empty means the default.
func parseImageQuality(raw string, cfg *nextcore.ImageConfig) (int, error) {
	quality := defaultImageQuality

	if raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > maxImageQuality {
			return 0, errImageQualityInvalid
		}

		quality = parsed
	}

	if !imageQualityAllowed(quality, cfg) {
		return 0, errImageQualityNotConfigured
	}

	return quality, nil
}

// imageCacheSubdir holds an app's optimized images, one directory per
// release, under the app's directory.
const imageCacheSubdir = "cache/images"

// imageCachePath is where the optimized result for params is cached: the
// sha256 of the source, width and quality, so the name never carries user
// input. A local source is keyed on the file plan reads, not the url: its
// query string is not part of the file name, and keyed on the url every
// /a.jpg?x=N cached another copy of the same image.
func imageCachePath(cacheDir string, params imageOptimizationRequest, plan imageSourcePlan) string {
	source := params.sourceURL
	if !plan.remote {
		source = "local\x00" + plan.root + "\x00" + plan.relative
	}

	cacheKey := sha256.Sum256([]byte(source + "\x00" + strconv.Itoa(params.width) +
		"\x00" + strconv.Itoa(params.quality)))

	return filepath.Join(cacheDir, hex.EncodeToString(cacheKey[:])+".jpg")
}

// imageCacheTTLSeconds is the configured minimumCacheTTL, never below the
// Next.js default.
func imageCacheTTLSeconds(cfg *nextcore.ImageConfig) int {
	if cfg != nil && cfg.MinimumCacheTTL > defaultImageCacheTTLSeconds {
		return cfg.MinimumCacheTTL
	}

	return defaultImageCacheTTLSeconds
}

// imageSourceErrorStatus maps a source-loading error to an HTTP status. It
// matches on the message on purpose: wrapped transport errors carry the same
// words, and this mapping predates the sentinel errors.
func imageSourceErrorStatus(err error) int {
	switch {
	case strings.Contains(err.Error(), "not permitted"):
		return http.StatusForbidden
	case strings.Contains(err.Error(), "invalid"):
		return http.StatusBadRequest
	default:
		return http.StatusBadGateway
	}
}

// transcodeImageToJPEG decodes source and re-encodes it as a JPEG at most
// width pixels wide. A non-empty fallbackReason means Node must handle the
// image; err is set only when encoding failed for another reason.
func transcodeImageToJPEG(source []byte, width, quality int) (output []byte, fallbackReason string, err error) {
	decoded, reason := decodeSidecarImage(source)
	if reason != "" {
		return nil, reason, nil
	}

	return resizeAndEncodeJPEG(decoded, width, quality)
}

// decodeSidecarImage decodes source when the Go path can reproduce what Next
// would serve, or returns the reason it cannot.
func decodeSidecarImage(source []byte) (decoded image.Image, fallbackReason string) {
	imageConfig, sourceFormat, err := image.DecodeConfig(bytes.NewReader(source))
	if err != nil {
		return nil, "image-decode-config"
	}

	if !imagePixelCountWithin(imageConfig.Width, imageConfig.Height, maxImagePixels) {
		return nil, "image-dimensions"
	}

	if !sidecarSupportsImageSource(source, sourceFormat) {
		return nil, "image-source-format"
	}

	decoded, format, err := image.Decode(bytes.NewReader(source))
	if err != nil {
		return nil, "image-decode"
	}

	if format != imageFormatJPEG && format != imageFormatPNG {
		return nil, "image-decoded-format"
	}

	if _, cmyk := decoded.(*image.CMYK); cmyk {
		return nil, "image-colorspace"
	}

	return decoded, ""
}

// resizeAndEncodeJPEG scales decoded onto a white background and encodes it.
func resizeAndEncodeJPEG(
	decoded image.Image, width, quality int,
) (output []byte, fallbackReason string, err error) {
	bounds := decoded.Bounds()
	targetWidth := min(width, bounds.Dx())

	targetHeight := max(1, int(math.Round(float64(bounds.Dy())*float64(targetWidth)/float64(bounds.Dx()))))
	if targetWidth > maxImageOutputDimension || targetHeight > maxImageOutputDimension ||
		!imagePixelCountWithin(targetWidth, targetHeight, maxImageOutputPixels) {
		return nil, "image-output-dimensions", nil
	}

	resized := image.NewRGBA(image.Rect(0, 0, targetWidth, targetHeight))
	draw.Draw(resized, resized.Bounds(), &image.Uniform{C: color.White}, image.Point{}, draw.Src)
	xdraw.CatmullRom.Scale(resized, resized.Bounds(), decoded, bounds, draw.Over, nil)

	encoded := &limitedImageBuffer{buffer: bytes.Buffer{}, limit: maxEncodedImageBytes}

	err = jpeg.Encode(encoded, resized, &jpeg.Options{Quality: quality})
	if err != nil {
		if errors.Is(err, errImageOutputTooLarge) {
			return nil, "image-output-too-large", nil
		}

		return nil, "", fmt.Errorf("encode optimized image: %w", err)
	}

	return encoded.Bytes(), "", nil
}

func sidecarCanServeJPEG(accept string, cfg *nextcore.ImageConfig) bool {
	formats := []string{imageFormatWebP}
	if cfg != nil && len(cfg.Formats) > 0 {
		formats = cfg.Formats
	}

	jpegConfigured := false

	for _, format := range formats {
		format = strings.ToLower(strings.TrimSpace(format))
		if format == "image/jpeg" || format == "image/jpg" {
			jpegConfigured = true

			continue
		}

		if acceptsImageFormat(accept, format) {
			return false
		}
	}

	// No configured format the client accepts: Next answers in the source's
	// own format, which the JPEG path reproduces for JPEG sources.
	return jpegConfigured || cfg == nil || len(cfg.Formats) == 0 || slices.Equal(formats, []string{imageFormatWebP})
}

func acceptsImageFormat(accept, format string) bool {
	bestSpecificity := acceptSpecificityNone
	bestQuality := 0.0

	for item := range strings.SplitSeq(accept, ",") {
		mediaType, quality, ok := parseAcceptItem(item)
		if !ok {
			continue
		}

		specificity := acceptSpecificity(mediaType, format)
		if specificity > bestSpecificity {
			bestSpecificity = specificity
			bestQuality = quality
		} else if specificity == bestSpecificity && quality > bestQuality {
			bestQuality = quality
		}
	}

	return bestSpecificity >= acceptSpecificityAny && bestQuality > 0
}

// parseAcceptItem parses one Accept list item into its media type and q
// value (1 when absent). ok is false for an item the client could not mean.
func parseAcceptItem(item string) (mediaType string, quality float64, ok bool) {
	mediaType, params, err := mime.ParseMediaType(strings.TrimSpace(item))
	if err != nil {
		return "", 0, false
	}

	quality = 1.0

	raw, exists := params["q"]
	if !exists {
		return mediaType, quality, true
	}

	quality, err = strconv.ParseFloat(raw, 64)
	if err != nil || quality < 0 || quality > 1 {
		return "", 0, false
	}

	return mediaType, quality, true
}

// acceptSpecificity ranks how specifically mediaType names format.
func acceptSpecificity(mediaType, format string) int {
	switch mediaType {
	case format:
		return acceptSpecificityExact
	case "image/*":
		return acceptSpecificityWildcard
	case "*/*":
		return acceptSpecificityAny
	default:
		return acceptSpecificityNone
	}
}

func imageQualityAllowed(quality int, cfg *nextcore.ImageConfig) bool {
	if cfg == nil || len(cfg.Qualities) == 0 {
		return true
	}

	return slices.Contains(cfg.Qualities, quality)
}

func memoryAwareImageWorkers(configured int) int {
	configured = max(configured, 1)

	perWorker := int64(maxImagePixels*imageBytesPerPixel + maxImageOutputPixels*imageBytesPerPixel + 2*maxImageBytes)
	memoryWorkers := max(int(int64(imageMemoryBudget)/perWorker), 1)

	return min(configured, memoryWorkers)
}

func imagePixelCountWithin(width, height, limit int) bool {
	return width > 0 && height > 0 && limit > 0 && width <= limit/height
}

func sidecarSupportsImageSource(source []byte, format string) bool {
	switch format {
	case imageFormatJPEG:
		return !jpegHasUnsupportedMetadata(source)
	case imageFormatPNG:
		return !pngRequiresNode(source)
	default:
		return false
	}
}

func jpegHasUnsupportedMetadata(source []byte) bool {
	return bytes.Contains(source, []byte("Exif\x00\x00")) ||
		bytes.Contains(source, []byte("ICC_PROFILE\x00"))
}

func pngRequiresNode(source []byte) bool {
	if len(source) < pngMinHeaderLen ||
		!bytes.Equal(source[:pngSignatureLen], []byte{137, 80, 78, 71, 13, 10, 26, 10}) {
		return true
	}

	if source[pngBitDepthOffset] > pngMaxBitDepth {
		return true
	}

	colorType := source[pngColorTypeOffset]
	if colorType == pngColorTypeGrayAlpha || colorType == pngColorTypeRGBA {
		return true
	}

	for _, chunkType := range [][]byte{
		[]byte("tRNS"),
		[]byte("acTL"),
		[]byte("iCCP"),
		[]byte("sRGB"),
		[]byte("gAMA"),
	} {
		if bytes.Contains(source, chunkType) {
			return true
		}
	}

	return false
}

// localImageRelativePath turns a "/foo.png" image URL into a path relative to
// public/, refusing encoded traversal and anything that is not local.
func localImageRelativePath(source string) (string, error) {
	decodedPath, err := url.PathUnescape(source)
	if err != nil {
		return "", errImageLocalPathInvalid
	}

	if slices.Contains(strings.Split(decodedPath, "/"), "..") {
		return "", errImageLocalPathInvalid
	}

	relative := strings.TrimPrefix(path.Clean(decodedPath), "/")
	if relative == "" || relative == "." || !filepath.IsLocal(filepath.FromSlash(relative)) {
		return "", errImageLocalPathInvalid
	}

	return filepath.FromSlash(relative), nil
}

// readImageBytes reads at most maxImageBytes from reader, returning
// errImageSourceTooLarge when there is more.
func readImageBytes(reader io.Reader, what string) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(reader, maxImageBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}

	if len(data) > maxImageBytes {
		return nil, errImageSourceTooLarge
	}

	return data, nil
}

func dialPublicImageHost(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, fmt.Errorf("invalid remote image address: %w", err)
	}

	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("resolve remote image host: %w", err)
	}

	if len(ips) == 0 {
		return nil, errImageHostNoAddresses
	}

	for _, resolved := range ips {
		addr, ok := netip.AddrFromSlice(resolved.IP)
		if !ok || !isPublicImageIP(addr.Unmap()) {
			return nil, errImageHostNonPublic
		}
	}

	dialer := &net.Dialer{Timeout: imageDialTimeout, KeepAlive: imageDialKeepAlive}

	var lastErr error

	for _, resolved := range ips {
		conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(resolved.IP.String(), port))
		if dialErr == nil {
			return conn, nil
		}

		lastErr = dialErr
	}

	return nil, fmt.Errorf("connect to remote image host: %w", lastErr)
}

// isPublicImageIP reports whether the image sidecar may connect to addr. Only
// globally routable unicast addresses pass; every special-purpose range in the
// IANA registries that the netip predicates do not already cover is refused.
func isPublicImageIP(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsValid() || !addr.IsGlobalUnicast() || addr.IsPrivate() || addr.IsLoopback() ||
		addr.IsLinkLocalUnicast() || addr.IsUnspecified() || addr.IsMulticast() {
		return false
	}

	if addr.Is4() {
		return !inAnyPrefix(addr, reservedIPv4Prefixes())
	}

	if !netip.MustParsePrefix("2000::/3").Contains(addr) {
		return false
	}

	return !inAnyPrefix(addr, reservedIPv6Prefixes())
}

// reservedIPv4Prefixes lists IPv4 special-purpose ranges that are not public.
// 0.0.0.0/8 ("this network") matters because IsUnspecified only matches
// 0.0.0.0 itself; Next.js (ipaddr.js) refuses the whole /8 too.
func reservedIPv4Prefixes() []string {
	return []string{
		"0.0.0.0/8",
		"100.64.0.0/10",
		"192.0.0.0/24",
		"192.0.2.0/24",
		"192.88.99.0/24",
		"198.18.0.0/15",
		"198.51.100.0/24",
		"203.0.113.0/24",
		"240.0.0.0/4",
	}
}

// reservedIPv6Prefixes lists IPv6 special-purpose ranges inside 2000::/3.
func reservedIPv6Prefixes() []string {
	return []string{
		"2001::/23",
		"2001:db8::/32",
		"2002::/16",
		"3fff::/20",
	}
}

func inAnyPrefix(ip netip.Addr, prefixes []string) bool {
	for _, raw := range prefixes {
		if netip.MustParsePrefix(raw).Contains(ip) {
			return true
		}
	}

	return false
}

// remotePatternMatches reports whether target satisfies one next.config
// images.remotePatterns entry. Empty fields other than hostname match
// anything, except a declared `port: ""`, which allows the default port only
// (Next compares the port exactly when the pattern has one).
func remotePatternMatches(pattern *nextcore.ImageRemotePattern, target *url.URL) bool {
	if pattern.Hostname == "" || !hostnameMatches(pattern.Hostname, target.Hostname()) {
		return false
	}

	if pattern.Protocol != "" && strings.TrimSuffix(pattern.Protocol, ":") != target.Scheme {
		return false
	}

	if !portMatches(pattern, target) {
		return false
	}

	if pattern.Pathname != "" && !wildcardMatch(pattern.Pathname, target.Path) {
		return false
	}

	return !pattern.SearchConfigured || target.RawQuery == strings.TrimPrefix(pattern.Search, "?")
}

// portMatches applies a pattern's port. A non-empty Port counts as declared
// even without PortConfigured, so metadata written before that field still
// pins its port.
func portMatches(pattern *nextcore.ImageRemotePattern, target *url.URL) bool {
	if !pattern.PortConfigured && pattern.Port == "" {
		return true
	}

	return pattern.Port == effectivePort(target)
}

// effectivePort is target's port as a WHATWG URL (what Next matches) has
// it: "" for the scheme's default port, spelled out or not.
func effectivePort(target *url.URL) string {
	port := target.Port()
	if (target.Scheme == "https" && port == "443") || (target.Scheme == "http" && port == "80") {
		return ""
	}

	return port
}

func hostnameMatches(pattern, host string) bool {
	pattern = strings.ToLower(strings.TrimSuffix(pattern, "."))
	host = strings.ToLower(strings.TrimSuffix(host, "."))

	if suffix, ok := strings.CutPrefix(pattern, "**."); ok {
		return host == suffix || strings.HasSuffix(host, "."+suffix)
	}

	if strings.HasPrefix(pattern, "*.") {
		suffix := strings.TrimPrefix(pattern, "*")
		if !strings.HasSuffix(host, suffix) {
			return false
		}

		subdomain := strings.TrimSuffix(host, suffix)

		return subdomain != "" && !strings.Contains(subdomain, ".")
	}

	return pattern == host
}

func exactHostnameMatches(pattern, host string) bool {
	return strings.EqualFold(strings.TrimSuffix(pattern, "."), strings.TrimSuffix(host, "."))
}

func wildcardMatch(pattern, value string) bool {
	expr := regexp.QuoteMeta(pattern)
	expr = strings.ReplaceAll(expr, `\*\*`, `.*`)
	expr = strings.ReplaceAll(expr, `\*`, `[^/]*`)
	re, err := regexp.Compile("^" + expr + "$")

	return err == nil && re.MatchString(value)
}

// writeAtomicFile writes data to dest via a temp file and rename, so readers
// never see a partial image.
func writeAtomicFile(dest string, data []byte) (err error) {
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".image-cache-*")
	if err != nil {
		return fmt.Errorf("create image cache temp file: %w", err)
	}

	tmpPath := tmp.Name()

	defer func() {
		// After a successful rename the temp name is gone; that is the
		// expected case, not a failure.
		removeErr := os.Remove(tmpPath)
		if removeErr != nil && !errors.Is(removeErr, fs.ErrNotExist) {
			err = errors.Join(err, fmt.Errorf("remove image cache temp file: %w", removeErr))
		}
	}()

	err = writeImageCacheTemp(tmp, data)
	if err != nil {
		return err
	}

	// #nosec G703 -- dest is imageCacheDir plus a sha256 hex name.
	err = os.Rename(tmpPath, dest)
	if err != nil {
		return fmt.Errorf("commit image cache: %w", err)
	}

	return nil
}

// writeImageCacheTemp sets the mode, writes and syncs data, and closes tmp.
func writeImageCacheTemp(tmp *os.File, data []byte) error {
	err := tmp.Chmod(imageCacheFilePerm)
	if err != nil {
		return errors.Join(fmt.Errorf("chmod image cache: %w", err), tmp.Close())
	}

	_, err = tmp.Write(data)
	if err != nil {
		return errors.Join(fmt.Errorf("write image cache: %w", err), tmp.Close())
	}

	err = tmp.Sync()
	if err != nil {
		return errors.Join(fmt.Errorf("sync image cache: %w", err), tmp.Close())
	}

	err = tmp.Close()
	if err != nil {
		return fmt.Errorf("close image cache: %w", err)
	}

	return nil
}
