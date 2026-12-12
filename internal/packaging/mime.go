// Package packaging provides MIME type detection and HTTP caching helpers.
package packaging

import (
	"path/filepath"
	"strings"
)

const (
	contentTypeHTML = "text/html; charset=utf-8"
	contentTypeJS   = "application/javascript; charset=utf-8"
	contentTypeJSON = "application/json; charset=utf-8"
	contentTypeJPEG = "image/jpeg"
	contentTypeRSC  = "text/x-component"
	contentTypeMP4  = "video/mp4"
	// contentTypeOctetStream is bytes of no particular type.
	contentTypeOctetStream = "application/octet-stream"

	cacheControlImmutable      = "public, max-age=31536000, immutable"
	cacheControlMustRevalidate = "public, max-age=0, must-revalidate"
	cacheControlPublicHour     = "public, max-age=3600, must-revalidate"

	// minHashedNameParts is "name" plus "hash" in name.hash.ext.
	minHashedNameParts = 2
	// minContentHashLen is the shortest hex run treated as a content hash.
	minContentHashLen = 8
)

// mimeTypes maps file extensions to their MIME content type.
// It is read-only after initialization.
var mimeTypes = map[string]string{ //nolint:gochecknoglobals // immutable lookup table
	".html":  contentTypeHTML,
	".htm":   contentTypeHTML,
	".css":   "text/css; charset=utf-8",
	".js":    contentTypeJS,
	".mjs":   contentTypeJS,
	".json":  contentTypeJSON,
	".png":   "image/png",
	".jpg":   contentTypeJPEG,
	".jpeg":  contentTypeJPEG,
	".gif":   "image/gif",
	".svg":   "image/svg+xml",
	".webp":  "image/webp",
	".ico":   "image/x-icon",
	".woff":  "font/woff",
	".woff2": "font/woff2",
	".ttf":   "font/ttf",
	".otf":   "font/otf",
	".txt":   "text/plain; charset=utf-8",
	".xml":   "text/xml; charset=utf-8",
	".rsc":   contentTypeRSC,
	".avif":  "image/avif",
	".pdf":   "application/pdf",
	".wasm":  "application/wasm",
	".map":   contentTypeJSON,
	".vtt":   "text/vtt; charset=utf-8",
	// Media. Without these, videos were stored as application/octet-stream,
	// and Safari won't play a <video> served with that type.
	".mp4":  contentTypeMP4,
	".m4v":  contentTypeMP4,
	".webm": "video/webm",
	".mov":  "video/quicktime",
	".ogv":  "video/ogg",
	".mp3":  "audio/mpeg",
	".m4a":  "audio/mp4",
	".wav":  "audio/wav",
	".ogg":  "audio/ogg",
}

func mimeForExt(ext string) string {
	if mime, ok := mimeTypes[strings.ToLower(ext)]; ok {
		return mime
	}

	return contentTypeOctetStream
}

func cacheControlForPublicFile(filename string) string {
	if isContentHashed(filename) {
		return cacheControlImmutable
	}

	return cacheControlPublicHour
}

func isContentHashed(filename string) bool {
	base := strings.TrimSuffix(filepath.Base(filename), filepath.Ext(filename))
	parts := strings.Split(base, ".")

	if len(parts) < minHashedNameParts {
		return false
	}

	last := parts[len(parts)-1]
	if len(last) < minContentHashLen {
		return false
	}

	for _, c := range last {
		if !isLowerHexDigit(c) {
			return false
		}
	}

	return true
}

// isLowerHexDigit reports whether c is 0-9 or a-f.
func isLowerHexDigit(c rune) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')
}
