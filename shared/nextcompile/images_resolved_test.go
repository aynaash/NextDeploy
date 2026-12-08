package nextcompile

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A real Next 16.4.6 required-server-files.json images block (trimmed).
const next16ResolvedImages = `{"config":{"images":{
	"deviceSizes":[640,750,828,1080,1200,1920,2048,3840],
	"imageSizes":[32,48,64,96,128,256,384],
	"domains":[],"formats":["image/webp"],
	"localPatterns":[{"pathname":"**","search":""}],
	"remotePatterns":[{"protocol":"https","hostname":"images.unsplash.com"}],
	"qualities":[75],"unoptimized":false}}}`

// Next 15 leaves qualities and localPatterns out: any quality, any local path.
const next15ResolvedImages = `{"config":{"images":{
	"deviceSizes":[640,750,828,1080,1200,1920,2048,3840],
	"imageSizes":[16,32,48,64,96,128,256,384],
	"domains":[],"formats":["image/webp"],
	"remotePatterns":[{"protocol":"https","hostname":"cdn.example.com","pathname":"/img/**","search":"?v=1"}],
	"unoptimized":false}}}`

func TestResolvedImageConfig_Next16(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, ".next", "required-server-files.json"), next16ResolvedImages)

	got := ResolvedImageConfig(dir, "")
	if got == nil {
		t.Fatal("ResolvedImageConfig = nil, want the build's images")
	}

	if !slices.Equal(got.Qualities, []int{75}) || !slices.Equal(got.ImageSizes, []int{32, 48, 64, 96, 128, 256, 384}) {
		t.Errorf("qualities %v imageSizes %v, want Next 16's [75] and no 16", got.Qualities, got.ImageSizes)
	}

	if !got.LocalPatternsConfigured || len(got.LocalPatterns) != 1 ||
		got.LocalPatterns[0].Pathname != "**" || !got.LocalPatterns[0].SearchConfigured || got.LocalPatterns[0].Search != "" {
		t.Errorf("localPatterns = %+v (configured %v), want [{** search:\"\"}]", got.LocalPatterns, got.LocalPatternsConfigured)
	}

	if len(got.RemotePatterns) != 1 || got.RemotePatterns[0].Hostname != "images.unsplash.com" || got.RemotePatterns[0].SearchConfigured {
		t.Errorf("remotePatterns = %+v", got.RemotePatterns)
	}
}

func TestResolvedImageConfig_Next15KeepsAbsentAsAny(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "build", "required-server-files.json"), next15ResolvedImages)

	got := ResolvedImageConfig(dir, "build")
	if got == nil {
		t.Fatal("ResolvedImageConfig = nil")
	}

	if got.Qualities != nil || got.LocalPatternsConfigured {
		t.Errorf("qualities %v localPatternsConfigured %v, want both absent (any)", got.Qualities, got.LocalPatternsConfigured)
	}

	images := convertImageConfig(got)
	if images.LocalPatterns != nil || len(images.Qualities) != 0 {
		t.Errorf("manifest images %+v: absent lists must stay absent", images)
	}

	pattern := got.RemotePatterns[0]
	if pattern.Pathname != "/img/**" || !pattern.SearchConfigured || pattern.Search != "?v=1" {
		t.Errorf("remote pattern = %+v", pattern)
	}
}

func TestResolvedImageConfig_MissingOrMalformed(t *testing.T) {
	dir := t.TempDir()
	if got := ResolvedImageConfig(dir, ""); got != nil {
		t.Errorf("no file: got %+v, want nil", got)
	}

	writeFile(t, filepath.Join(dir, ".next", "required-server-files.json"), `{"config":{}}`)

	if got := ResolvedImageConfig(dir, ""); got != nil {
		t.Errorf("no images block: got %+v, want nil", got)
	}

	writeFile(t, filepath.Join(dir, ".next", "required-server-files.json"), `{`)

	if got := ResolvedImageConfig(dir, ""); got != nil {
		t.Errorf("malformed: got %+v, want nil", got)
	}
}

// Next's resolved config for an app that pins its image host to the default
// port ("port": "") and opts into SVG, with non-default limits.
const resolvedImagesWithLimits = `{"config":{"images":{
	"deviceSizes":[640],"imageSizes":[32],"qualities":[75],"formats":["image/webp"],
	"remotePatterns":[{"protocol":"https","hostname":"cdn.example.com","port":""},{"protocol":"https","hostname":"any.example.com"}],
	"dangerouslyAllowSVG":true,"contentSecurityPolicy":"default-src 'none'","contentDispositionType":"inline",
	"minimumCacheTTL":600,"maximumRedirects":0,"maximumResponseBody":1000000,"unoptimized":false}}}`

// The manifest used to drop "port": "" (omitempty), so the runtime saw no
// port and let ANY port through: https://cdn.example.com:8443/ matched a
// pattern that allows only 443. dangerouslyAllowSVG, the CSP, the content
// disposition and the TTL / redirect / size limits never reached it at all.
func TestResolvedImageConfig_KeepsPortAndLimits(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, ".next", "required-server-files.json"), resolvedImagesWithLimits)

	got := ResolvedImageConfig(dir, "")
	if got == nil {
		t.Fatal("ResolvedImageConfig = nil")
	}

	raw, err := json.Marshal(convertImageConfig(got))
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{
		`{"protocol":"https","hostname":"cdn.example.com","port":""}`,
		`{"protocol":"https","hostname":"any.example.com"}`,
		`"dangerouslyAllowSVG":true`,
		`"contentSecurityPolicy":"default-src 'none'"`,
		`"contentDispositionType":"inline"`,
		`"minimumCacheTTL":600`,
		`"maximumRedirects":0`,
		`"maximumResponseBody":1000000`,
	} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("manifest images %s\nmissing %s", raw, want)
		}
	}
}

// Next 15 has no maximumRedirects / maximumResponseBody: they stay absent so
// the runtime keeps Next's defaults.
func TestResolvedImageConfig_AbsentLimitsStayAbsent(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "build", "required-server-files.json"), next15ResolvedImages)

	raw, err := json.Marshal(convertImageConfig(ResolvedImageConfig(dir, "build")))
	if err != nil {
		t.Fatal(err)
	}

	for _, absent := range []string{"maximumRedirects", "maximumResponseBody", "minimumCacheTTL", "dangerouslyAllowSVG", "port"} {
		if strings.Contains(string(raw), absent) {
			t.Errorf("manifest images %s: %s must be absent", raw, absent)
		}
	}
}
