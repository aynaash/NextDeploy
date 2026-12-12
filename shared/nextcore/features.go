package nextcore

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// serverReferenceManifestName is the file Next writes under <distDir>/server
// listing every Server Action of an App Router build (empty maps when there
// are none).
const serverReferenceManifestName = "server-reference-manifest.json"

// serverReferenceManifest is the part of the manifest that says whether the
// build has Server Actions: one entry per action id, per runtime.
type serverReferenceManifest struct {
	Node map[string]json.RawMessage `json:"node"`
	Edge map[string]json.RawMessage `json:"edge"`
}

// buildHasServerActions reports whether the build in cwd/distDir has any
// Server Action. experimental.serverActions only mattered in Next 13; from
// Next 14 actions need no flag, so the build's manifest is what tells.
func buildHasServerActions(cwd, distDir string) bool {
	if distDir == "" {
		distDir = nextBuildDistDirDefault
	}

	path := filepath.Join(cwd, distDir, "server", serverReferenceManifestName)

	// #nosec G304 -- a fixed Next.js manifest name under the project's build output.
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}

	var manifest serverReferenceManifest

	err = json.Unmarshal(data, &manifest)
	if err != nil {
		NextCoreLogger.Warn("Could not read %s (%v); assuming the app has no Server Actions.", path, err)

		return false
	}

	return len(manifest.Node) > 0 || len(manifest.Edge) > 0
}

const (
	// nextBuildDistDirDefault is the Next.js build output directory used when
	// next.config does not set distDir.
	nextBuildDistDirDefault = ".next"
	// nextExportDirDefault is the directory `next export` writes to by default.
	nextExportDirDefault = "out"

	cspSourceSelf         = "'self'"
	cspSourceUnsafeInline = "'unsafe-inline'"
	cspHeaderName         = "content-security-policy"
)

type DetectedFeatures struct {
	HasYouTube         bool     `json:"HasYouTube"`
	HasGoogleFonts     bool     `json:"HasGoogleFonts"`
	HasGoogleAnalytics bool     `json:"HasGoogleAnalytics"`
	HasStripe          bool     `json:"HasStripe"`
	HasCloudinary      bool     `json:"HasCloudinary"`
	HasExternalImages  []string `json:"HasExternalImages"`
	HasServerActions   bool     `json:"HasServerActions"`
	HasI18n            bool     `json:"HasI18n"`
	UserDefinedCSP     bool     `json:"UserDefinedCSP"`
	AllowedOrigins     []string `json:"AllowedOrigins"`
	DistDir            string   `json:"DistDir"`
	ExportDir          string   `json:"ExportDir"`
}

// DetectFeatures inspects a NextConfig and returns what external services
// the app uses — this drives the dynamic CSP generation in Caddy.
func DetectFeatures(config *NextConfig) *DetectedFeatures {
	features := &DetectedFeatures{
		HasYouTube:         false,
		HasGoogleFonts:     false,
		HasGoogleAnalytics: false,
		HasStripe:          false,
		HasCloudinary:      false,
		HasExternalImages:  nil,
		HasServerActions:   false,
		HasI18n:            false,
		UserDefinedCSP:     false,
		AllowedOrigins:     nil,
		DistDir:            nextBuildDistDirDefault,
		// ExportDir is usually not in next.config.mjs; `next export -o [dir]`
		// is the usual way to change it.
		ExportDir: nextExportDirDefault,
	}

	if config == nil {
		return features
	}

	if config.Images != nil {
		for _, domain := range config.Images.Domains {
			features.addExternalImageHost(domain)
		}

		for idx := range config.Images.RemotePatterns {
			features.addExternalImageHost(config.Images.RemotePatterns[idx].Hostname)
		}
	}

	features.HasServerActions = config.Experimental != nil && config.Experimental.ServerActions
	features.HasI18n = config.I18n != nil
	// If the user already set a CSP in headers we must NOT override it in Caddy.
	features.UserDefinedCSP = headersDefineCSP(config.Headers)

	if config.DistDir != "" {
		features.DistDir = config.DistDir
	}

	return features
}

// addExternalImageHost records an external image host as an allowed origin
// and flags any well-known service it belongs to.
func (f *DetectedFeatures) addExternalImageHost(host string) {
	f.AllowedOrigins = append(f.AllowedOrigins, host)
	f.HasExternalImages = append(f.HasExternalImages, host)
	detectWellKnownService(f, host)
}

// headersDefineCSP reports whether any next.config `headers()` entry sets a
// Content-Security-Policy header (key compared case-insensitively).
func headersDefineCSP(headerRules []any) bool {
	for _, rawRule := range headerRules {
		rule, isMap := rawRule.(map[string]any)
		if !isMap {
			continue
		}

		headers, isSlice := rule["headers"].([]any)
		if !isSlice {
			continue
		}

		if slices.ContainsFunc(headers, isCSPHeaderEntry) {
			return true
		}
	}

	return false
}

// isCSPHeaderEntry reports whether a single {key, value} header entry is a
// Content-Security-Policy header.
func isCSPHeaderEntry(rawHeader any) bool {
	header, isMap := rawHeader.(map[string]any)
	if !isMap {
		return false
	}

	key, isString := header["key"].(string)

	return isString && strings.EqualFold(key, cspHeaderName)
}

// wellKnownServiceRule maps hostname substrings to the feature flag they set.
type wellKnownServiceRule struct {
	needles []string
	mark    func(features *DetectedFeatures)
}

// wellKnownServiceRules returns the ordered detection rules; the first rule
// with a matching needle wins.
func wellKnownServiceRules() []wellKnownServiceRule {
	return []wellKnownServiceRule{
		{
			needles: []string{"youtube.com", "ytimg.com", "youtu.be"},
			mark:    func(features *DetectedFeatures) { features.HasYouTube = true },
		},
		{
			needles: []string{"fonts.googleapis.com", "gstatic.com", "fonts.google.com"},
			mark:    func(features *DetectedFeatures) { features.HasGoogleFonts = true },
		},
		{
			needles: []string{"google-analytics.com", "googletagmanager.com"},
			mark:    func(features *DetectedFeatures) { features.HasGoogleAnalytics = true },
		},
		{
			needles: []string{"stripe.com", "stripe.network"},
			mark:    func(features *DetectedFeatures) { features.HasStripe = true },
		},
		{
			needles: []string{"cloudinary.com", "res.cloudinary.com"},
			mark:    func(features *DetectedFeatures) { features.HasCloudinary = true },
		},
	}
}

// detectWellKnownService checks a hostname against known services
// and sets the relevant feature flag.
func detectWellKnownService(features *DetectedFeatures, host string) {
	lowerHost := strings.ToLower(host)

	for _, rule := range wellKnownServiceRules() {
		matches := slices.ContainsFunc(rule.needles, func(needle string) bool {
			return strings.Contains(lowerHost, needle)
		})
		if matches {
			rule.mark(features)

			return
		}
	}
}

// cspSources holds the source lists of each CSP directive BuildCSP emits.
type cspSources struct {
	defaultSrc []string
	scriptSrc  []string
	styleSrc   []string
	imgSrc     []string
	frameSrc   []string
	connectSrc []string
	fontSrc    []string
	mediaSrc   []string
}

// newBaseCSPSources returns the same-origin baseline every policy starts from.
func newBaseCSPSources() *cspSources {
	return &cspSources{
		defaultSrc: []string{cspSourceSelf},
		scriptSrc:  []string{cspSourceSelf, cspSourceUnsafeInline}, // removed 'unsafe-eval' for better score.
		styleSrc:   []string{cspSourceSelf, cspSourceUnsafeInline},
		imgSrc:     []string{cspSourceSelf, "data:"},
		frameSrc:   []string{cspSourceSelf},
		connectSrc: []string{cspSourceSelf},
		fontSrc:    []string{cspSourceSelf},
		mediaSrc:   []string{cspSourceSelf},
	}
}

func (s *cspSources) allowYouTube() {
	s.frameSrc = append(s.frameSrc, "https://www.youtube.com", "https://www.youtube-nocookie.com")
	s.imgSrc = append(s.imgSrc, "https://i.ytimg.com", "https://img.youtube.com")
	s.scriptSrc = append(s.scriptSrc, "https://www.youtube.com")
	s.connectSrc = append(s.connectSrc, "https://www.youtube.com")
	s.mediaSrc = append(s.mediaSrc, "https://www.youtube.com")
}

func (s *cspSources) allowGoogleFonts() {
	s.styleSrc = append(s.styleSrc, "https://fonts.googleapis.com")
	s.fontSrc = append(s.fontSrc, "https://fonts.gstatic.com")
}

func (s *cspSources) allowGoogleAnalytics() {
	s.scriptSrc = append(s.scriptSrc, "https://www.googletagmanager.com", "https://www.google-analytics.com")
	s.connectSrc = append(s.connectSrc, "https://www.google-analytics.com", "https://analytics.google.com")
	s.imgSrc = append(s.imgSrc, "https://www.google-analytics.com")
}

func (s *cspSources) allowStripe() {
	s.scriptSrc = append(s.scriptSrc, "https://js.stripe.com")
	s.frameSrc = append(s.frameSrc, "https://js.stripe.com", "https://hooks.stripe.com")
	s.connectSrc = append(s.connectSrc, "https://api.stripe.com")
}

func (s *cspSources) allowCloudinary() {
	s.imgSrc = append(s.imgSrc, "https://res.cloudinary.com")
	s.connectSrc = append(s.connectSrc, "https://res.cloudinary.com")
}

// allowExternalImages adds https://<origin> to img-src and connect-src,
// skipping origins a well-known service already added to img-src.
func (s *cspSources) allowExternalImages(origins []string) {
	for _, origin := range origins {
		host := "https://" + origin
		if !contains(s.imgSrc, host) {
			s.imgSrc = append(s.imgSrc, host)
			s.connectSrc = append(s.connectSrc, host)
		}
	}
}

// header renders the sources as a Content-Security-Policy header value.
func (s *cspSources) header() string {
	return strings.Join([]string{
		"default-src " + strings.Join(s.defaultSrc, " "),
		"script-src " + strings.Join(s.scriptSrc, " "),
		"style-src " + strings.Join(s.styleSrc, " "),
		"img-src " + strings.Join(s.imgSrc, " "),
		"frame-src " + strings.Join(s.frameSrc, " "),
		"connect-src " + strings.Join(s.connectSrc, " "),
		"font-src " + strings.Join(s.fontSrc, " "),
		"media-src " + strings.Join(s.mediaSrc, " "),
		"object-src 'none'",
		"base-uri 'self'",
		"form-action 'self'",
		"upgrade-insecure-requests",
	}, "; ") + ";"
}

// BuildCSP generates a Content-Security-Policy header value
// based on what the app actually uses.
func BuildCSP(features *DetectedFeatures) string {
	return BuildCSPAllowing(features, nil)
}

// BuildCSPAllowing is BuildCSP plus extra sources per directive (app.csp.allow
// in nextdeploy.yml, already validated), for scripts, embeds and APIs the
// detection cannot see. A source already in the directive is not repeated.
func BuildCSPAllowing(features *DetectedFeatures, allow map[string][]string) string {
	if len(allow) == 0 && (features == nil || features.UserDefinedCSP) {
		return defaultCSP()
	}

	sources := newBaseCSPSources()

	if features != nil && !features.UserDefinedCSP {
		sources.allowDetected(features)
	}

	sources.allowExtra(allow)

	return sources.header()
}

// allowDetected adds the sources of every service and image host detected.
func (s *cspSources) allowDetected(features *DetectedFeatures) {
	if features.HasYouTube {
		s.allowYouTube()
	}

	if features.HasGoogleFonts {
		s.allowGoogleFonts()
	}

	if features.HasGoogleAnalytics {
		s.allowGoogleAnalytics()
	}

	if features.HasStripe {
		s.allowStripe()
	}

	if features.HasCloudinary {
		s.allowCloudinary()
	}

	s.allowExternalImages(features.HasExternalImages)
}

// allowExtra appends app.csp.allow sources to their directives. A directive
// the policy does not write is ignored (config validation refuses it).
func (s *cspSources) allowExtra(allow map[string][]string) {
	lists := map[string]*[]string{
		"default-src": &s.defaultSrc,
		"script-src":  &s.scriptSrc,
		"style-src":   &s.styleSrc,
		"img-src":     &s.imgSrc,
		"frame-src":   &s.frameSrc,
		"connect-src": &s.connectSrc,
		"font-src":    &s.fontSrc,
		"media-src":   &s.mediaSrc,
	}

	for directive, extra := range allow {
		list, known := lists[directive]
		if !known {
			continue
		}

		for _, source := range extra {
			if !contains(*list, source) {
				*list = append(*list, source)
			}
		}
	}
}

func defaultCSP() string {
	return "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; " +
		"img-src 'self' data:; connect-src 'self'; object-src 'none'; base-uri 'self'; " +
		"form-action 'self'; upgrade-insecure-requests;"
}

func contains(slice []string, item string) bool {
	return slices.Contains(slice, item)
}
