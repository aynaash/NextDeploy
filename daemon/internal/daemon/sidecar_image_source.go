package daemon

import (
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

const (
	// imageStaticPrefix is where next build serves its static output; static
	// image imports point next/image at /_next/static/media/....
	imageStaticPrefix = "/_next/static/"
	// imageStaticCacheControl is what Next sends for an optimized static import.
	imageStaticCacheControl = "public, max-age=315360000, immutable"

	// Fixed response bodies, taken from Next's image optimizer, so an error
	// never echoes a file system path or a syscall back to the client.
	imageBodyNotAllowed      = `"url" parameter is not allowed`
	imageBodyRecursive       = `"url" parameter cannot be recursive`
	imageBodyInternalInvalid = `"url" parameter is valid but internal response is invalid`
	imageBodyUpstreamInvalid = `"url" parameter is valid but upstream response is invalid`
)

var (
	errImageLocalNotFound   = errors.New("local image not found")
	errImageLocalNotAllowed = errors.New("local image is not allowed")
	errImageRecursive       = errors.New("recursive image url")
	errImageNeedsNode       = errors.New("image source must be loaded by Node.js")

	// imageRecursivePattern is Next's check that url does not point back at
	// the optimizer itself.
	imageRecursivePattern = regexp.MustCompile(`/_next/image($|/)`)
	// imageStaticMediaPattern is the part of /_next/static Next treats as
	// static image imports (immutable caching).
	imageStaticMediaPattern = regexp.MustCompile(`^/_next/static/(?:immutable/)?media/`)
)

// nextDefaultImageSizes and sidecarDefaultDeviceSizes are Next 16's defaults
// for images.imageSizes and images.deviceSizes. next.config overrides each
// list separately; the other keeps its default.
func nextDefaultImageSizes() []int {
	return []int{32, 48, 64, 96, 128, 256, 384}
}

// imageSourcePlan says where a validated url= source is read from.
type imageSourcePlan struct {
	// remote is set for http(s) sources; root and relative are then empty.
	remote bool
	// root is the directory (public/ or the static output) a local source
	// is read from, relative the file below it.
	root     string
	relative string
	// static marks a /_next/static/media import (immutable Cache-Control).
	static bool
	// nodeReason, when set, means Node must answer the whole request.
	nodeReason string
}

// remoteImagePlan is the plan for an http(s) source.
func remoteImagePlan() imageSourcePlan {
	return imageSourcePlan{remote: true, root: "", relative: "", static: false, nodeReason: ""}
}

// nodeImagePlan hands the whole request to Node for reason.
func nodeImagePlan(reason string) imageSourcePlan {
	return imageSourcePlan{remote: false, root: "", relative: "", static: false, nodeReason: reason}
}

// sidecarImageConfig is the images config the Go optimizer enforces: the
// build's resolved config (required-server-files.json) when present, else
// the evaluated next.config from the metadata.
func sidecarImageConfig(meta *nextcore.NextCorePayload, distDir string) *nextcore.ImageConfig {
	resolved := nextcore.ResolvedImageConfig(distDir)
	if resolved != nil {
		return resolved
	}

	return meta.ImageConfig
}

// applyImageConfig installs cfg and the width allowlist derived from it.
func (s *SidecarHandler) applyImageConfig(cfg *nextcore.ImageConfig) {
	s.imageConfig = cfg
	s.deviceSizes = imageWidthsFor(cfg)
}

// imageWidthsFor is deviceSizes plus imageSizes, each defaulting to Next's
// list when next.config leaves it out.
func imageWidthsFor(cfg *nextcore.ImageConfig) map[int]struct{} {
	device := sidecarDefaultDeviceSizes()
	sizes := nextDefaultImageSizes()

	if cfg != nil {
		if slices.ContainsFunc(cfg.DeviceSizes, isPositive) {
			device = cfg.DeviceSizes
		}

		if slices.ContainsFunc(cfg.ImageSizes, isPositive) {
			sizes = cfg.ImageSizes
		}
	}

	widths := make(map[int]struct{}, len(device)+len(sizes))

	for _, size := range append(append([]int(nil), device...), sizes...) {
		if size > 0 {
			widths[size] = struct{}{}
		}
	}

	return widths
}

func isPositive(size int) bool { return size > 0 }

// images is the images config in force: the one NewSidecarHandler resolved,
// or the metadata's for a handler built field by field.
func (s *SidecarHandler) images() *nextcore.ImageConfig {
	if s.imageConfig != nil || s.meta == nil {
		return s.imageConfig
	}

	return s.meta.ImageConfig
}

// planImageSource validates source the way Next's optimizer does before it
// loads it: localPatterns (pathname and search), no recursion, basePath, and
// the build's middleware matchers, which Next runs for a local source
// because it fetches it through its own router.
func (s *SidecarHandler) planImageSource(source string) (imageSourcePlan, error) {
	if !strings.HasPrefix(source, "/") || strings.HasPrefix(source, "//") {
		return remoteImagePlan(), nil
	}

	parsed, err := url.Parse(source)
	if err != nil || parsed.Path == "" {
		return imageSourcePlan{}, errImageLocalPathInvalid
	}

	if imageRecursivePattern.MatchString(parsed.Path) {
		return imageSourcePlan{}, errImageRecursive
	}

	allowed, known := localImagePatternsAllow(s.images(), parsed)
	if !known {
		return nodeImagePlan("image-local-pattern"), nil
	}

	if !allowed {
		return imageSourcePlan{}, errImageLocalNotAllowed
	}

	routePath, inBase := s.imageSourceRoutePath(parsed.Path)
	if !inBase {
		return nodeImagePlan("image-base-path"), nil
	}

	if s.imageSourceMiddlewareMatches(source) {
		return nodeImagePlan("middleware-source"), nil
	}

	return s.localImagePlan(routePath)
}

// imageSourceRoutePath strips basePath from a local source. inBase is false
// when a basePath is configured and the source is outside it: Next would
// route that itself, so Node answers.
func (s *SidecarHandler) imageSourceRoutePath(sourcePath string) (routePath string, inBase bool) {
	if s.basePath == "" {
		return sourcePath, true
	}

	routePath, found := strings.CutPrefix(sourcePath, s.basePath+"/")
	if !found {
		return "", false
	}

	return "/" + routePath, true
}

// imageSourceMiddlewareMatches reports whether the build's middleware/proxy
// may run for the source. Next fetches the source with an empty header set,
// so has/missing conditions are evaluated against no headers or cookies.
func (s *SidecarHandler) imageSourceMiddlewareMatches(source string) bool {
	if !s.hasMiddleware {
		return false
	}

	internal, err := http.NewRequestWithContext(s.ctx, http.MethodGet, source, http.NoBody)
	if err != nil {
		return true
	}

	return s.middlewareMayMatch(internal, s.stripBasePath(internal.URL.Path))
}

// localImagePlan maps a local route path to the file Next would serve:
// /_next/static/... from the build's static output, everything else from
// public/. The query string is not part of the file name.
func (s *SidecarHandler) localImagePlan(routePath string) (imageSourcePlan, error) {
	root := s.publicDir
	filePath := routePath

	if rest, found := strings.CutPrefix(routePath, imageStaticPrefix); found {
		root = s.sharedStatic
		filePath = "/" + rest
	}

	relative, err := localImageRelativePath(filePath)
	if err != nil {
		return imageSourcePlan{}, err
	}

	return imageSourcePlan{
		remote:     false,
		root:       root,
		relative:   relative,
		static:     imageStaticMediaPattern.MatchString(routePath),
		nodeReason: "",
	}, nil
}

// localImagePatternsAllow is Next's hasLocalMatch: no localPatterns allows
// every local source; otherwise one entry must match the pathname (picomatch
// glob, dot: true) and, when it names a search, the exact query string.
// known is false when a pattern uses glob syntax this matcher does not
// implement, so Node must decide.
func localImagePatternsAllow(cfg *nextcore.ImageConfig, source *url.URL) (allowed, known bool) {
	if cfg == nil || !cfg.LocalPatternsConfigured {
		return true, true
	}

	search := ""
	if source.RawQuery != "" {
		search = "?" + source.RawQuery
	}

	for _, pattern := range cfg.LocalPatterns {
		if pattern.SearchConfigured && pattern.Search != search {
			continue
		}

		glob := pattern.Pathname
		if glob == "" {
			glob = "**"
		}

		matches, globKnown := localImageGlobMatches(glob, source.EscapedPath())
		if !globKnown {
			return false, false
		}

		if matches {
			return true, true
		}
	}

	return false, true
}

// localImageGlobMatches matches pathname against a picomatch glob with
// dot: true: "**" as a whole segment spans any number of segments
// (including none), "*" and "?" stay within one segment. ok is false for
// syntax it does not implement (braces, classes, extglobs, escapes).
func localImageGlobMatches(glob, pathname string) (matches, ok bool) {
	if strings.ContainsAny(glob, `{}[]()!+@\`) {
		return false, false
	}

	var expr strings.Builder

	expr.WriteString("^")

	for index, segment := range strings.Split(glob, "/") {
		segmentExpr, known := globSegmentExpr(segment, index)
		if !known {
			return false, false
		}

		expr.WriteString(segmentExpr)
	}

	expr.WriteString("$")

	compiled, err := regexp.Compile(expr.String())
	if err != nil {
		return false, false
	}

	return compiled.MatchString(pathname), true
}

// globSegmentExpr is the regular expression for one "/"-separated glob
// segment at index, including the "/" in front of it unless it is the
// first. A "**" segment absorbs its separator so it can match no segment.
func globSegmentExpr(segment string, index int) (expr string, ok bool) {
	first := index == 0

	if segment == "**" {
		if first {
			return `[^/]*(?:/[^/]*)*`, true
		}

		return `(?:/[^/]*)*`, true
	}

	if strings.Contains(segment, "**") {
		return "", false
	}

	var out strings.Builder

	if !first {
		out.WriteString("/")
	}

	for _, char := range segment {
		switch char {
		case '*':
			out.WriteString(`[^/]*`)
		case '?':
			out.WriteString(`[^/]`)
		default:
			out.WriteString(regexp.QuoteMeta(string(char)))
		}
	}

	return out.String(), true
}

// readLocalImage reads root/relative through an os.Root, so neither ".."
// nor a symlink can leave root, and refuses a symlink at the leaf and any
// non-regular file: the release tree is writable by the app user, and the
// daemon reading it runs as root.
func (s *SidecarHandler) readLocalImage(root, relative string) ([]byte, error) {
	rootHandle, err := os.OpenRoot(root)
	if err != nil {
		return nil, fmt.Errorf("open image root: %w", err)
	}
	defer s.closeImageResource(rootHandle, "image root")

	file, err := rootHandle.Open(relative)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, errImageLocalNotFound
		}

		return nil, fmt.Errorf("open local image: %w", err)
	}
	defer s.closeImageResource(file, "local image")

	linkInfo, err := rootHandle.Lstat(relative)
	if err != nil || linkInfo.Mode()&fs.ModeSymlink != 0 {
		return nil, errImageLocalNotRegular
	}

	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat local image: %w", err)
	}

	if !info.Mode().IsRegular() || !os.SameFile(info, linkInfo) {
		return nil, errImageLocalNotRegular
	}

	if info.Size() > maxImageBytes {
		return nil, errImageSourceTooLarge
	}

	return readImageBytes(file, "read local image")
}

// imageSourceErrorResponse is the status and fixed body for a source error.
func imageSourceErrorResponse(err error) (status int, body string) {
	switch {
	case errors.Is(err, errImageLocalNotAllowed):
		return http.StatusBadRequest, imageBodyNotAllowed
	case errors.Is(err, errImageRecursive):
		return http.StatusBadRequest, imageBodyRecursive
	case errors.Is(err, errImageLocalNotFound):
		return http.StatusNotFound, imageBodyInternalInvalid
	case errors.Is(err, errImageLocalPathInvalid), errors.Is(err, errImageLocalNotRegular):
		return http.StatusBadRequest, errImageLocalPathInvalid.Error()
	case errors.Is(err, errImageRemoteURLInvalid):
		return http.StatusBadRequest, errImageRemoteURLInvalid.Error()
	case errors.Is(err, errImageRemoteHostNotPermitted):
		return http.StatusForbidden, errImageRemoteHostNotPermitted.Error()
	case errors.Is(err, errImageHostNonPublic), errors.Is(err, errImageHostNoAddresses),
		errors.Is(err, errImageRemoteHTTPStatus), errors.Is(err, errSidecarImageRedirectBlocked):
		// Fixed sentinel texts: they name the refusal, never a host or path.
		return http.StatusBadGateway, sentinelImageError(err).Error()
	default:
		return imageSourceErrorStatus(err), imageBodyUpstreamInvalid
	}
}

// sentinelImageError is the first fixed-text sentinel err wraps.
func sentinelImageError(err error) error {
	for _, sentinel := range []error{
		errImageHostNonPublic, errImageHostNoAddresses, errImageRemoteHTTPStatus, errSidecarImageRedirectBlocked,
	} {
		if errors.Is(err, sentinel) {
			return sentinel
		}
	}

	return errImageNeedsNode
}
