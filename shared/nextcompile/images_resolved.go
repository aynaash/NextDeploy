package nextcompile

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// requiredServerFilesName is the file next build writes with the fully
// resolved next.config (defaults applied, version-specific rules included).
const requiredServerFilesName = "required-server-files.json"

// requiredServerFilesDoc is the part of required-server-files.json read here.
type requiredServerFilesDoc struct {
	Config resolvedConfigDoc `json:"config"`
}

// resolvedConfigDoc is the resolved next.config in required-server-files.json.
type resolvedConfigDoc struct {
	Images *resolvedImagesDoc `json:"images"`
}

// resolvedImagesDoc is the images block of required-server-files.json's
// config. Pointers and RawMessage keep "absent" apart from "empty": Next 15
// leaves qualities and localPatterns out, which means "any".
type resolvedImagesDoc struct {
	DeviceSizes    []int                  `json:"deviceSizes"`
	ImageSizes     []int                  `json:"imageSizes"`
	Qualities      []int                  `json:"qualities"`
	Formats        []string               `json:"formats"`
	Domains        []string               `json:"domains"`
	Unoptimized    bool                   `json:"unoptimized"`
	RemotePatterns []resolvedImagePattern `json:"remotePatterns"`
	LocalPatterns  *[]resolvedLocalPat    `json:"localPatterns"`

	DangerouslyAllowSVG    bool   `json:"dangerouslyAllowSVG"`
	ContentSecurityPolicy  string `json:"contentSecurityPolicy"`
	ContentDispositionType string `json:"contentDispositionType"`
	MinimumCacheTTL        *int   `json:"minimumCacheTTL"`
	MaximumRedirects       *int   `json:"maximumRedirects"`
	MaximumResponseBody    *int64 `json:"maximumResponseBody"`
}

type resolvedImagePattern struct {
	Protocol string  `json:"protocol"`
	Hostname string  `json:"hostname"`
	Port     *string `json:"port"`
	Pathname string  `json:"pathname"`
	Search   *string `json:"search"`
}

type resolvedLocalPat struct {
	Pathname string  `json:"pathname"`
	Search   *string `json:"search"`
}

// ResolvedImageConfig reads images from the build's required-server-files.json:
// the config next build resolved, with Next's own defaults for the installed
// version (Next 16: qualities [75] and localPatterns [{pathname:"**",
// search:""}]; Next 15: neither, meaning any). It is the exact config Next's
// own image optimizer would enforce, so it beats evaluating next.config and
// guessing defaults from a version. Nil when the file or block is missing.
func ResolvedImageConfig(standaloneDir, distDir string) *ImageConfig {
	if distDir == "" {
		distDir = nextDefaultDistDirName
	}

	path := filepath.Join(standaloneDir, distDir, requiredServerFilesName)

	data, err := os.ReadFile(path) // #nosec G304 -- the build's own output
	if err != nil {
		return nil
	}

	var doc requiredServerFilesDoc

	err = json.Unmarshal(data, &doc)
	if err != nil || doc.Config.Images == nil {
		return nil
	}

	return doc.Config.Images.imageConfig()
}

func (doc *resolvedImagesDoc) imageConfig() *ImageConfig {
	out := &ImageConfig{
		RemotePatterns:          make([]ImageRemotePattern, 0, len(doc.RemotePatterns)),
		Domains:                 doc.Domains,
		Formats:                 doc.Formats,
		DeviceSizes:             doc.DeviceSizes,
		ImageSizes:              doc.ImageSizes,
		Qualities:               doc.Qualities,
		Unoptimized:             doc.Unoptimized,
		LocalPatterns:           nil,
		LocalPatternsConfigured: doc.LocalPatterns != nil,
		DangerouslyAllowSVG:     doc.DangerouslyAllowSVG,
		ContentSecurityPolicy:   doc.ContentSecurityPolicy,
		ContentDispositionType:  doc.ContentDispositionType,
		MinimumCacheTTL:         doc.MinimumCacheTTL,
		MaximumRedirects:        doc.MaximumRedirects,
		MaximumResponseBody:     doc.MaximumResponseBody,
	}

	for i := range doc.RemotePatterns {
		pattern := &doc.RemotePatterns[i]
		out.RemotePatterns = append(out.RemotePatterns, ImageRemotePattern{
			Protocol:         pattern.Protocol,
			Hostname:         pattern.Hostname,
			Port:             derefString(pattern.Port),
			PortConfigured:   pattern.Port != nil,
			Pathname:         pattern.Pathname,
			Search:           derefString(pattern.Search),
			SearchConfigured: pattern.Search != nil,
		})
	}

	if doc.LocalPatterns != nil {
		out.LocalPatterns = make([]ImageLocalPattern, 0, len(*doc.LocalPatterns))
		for _, pattern := range *doc.LocalPatterns {
			out.LocalPatterns = append(out.LocalPatterns, ImageLocalPattern{
				Pathname:         pattern.Pathname,
				Search:           derefString(pattern.Search),
				SearchConfigured: pattern.Search != nil,
			})
		}
	}

	return out
}

func derefString(s *string) string {
	if s == nil {
		return ""
	}

	return *s
}
