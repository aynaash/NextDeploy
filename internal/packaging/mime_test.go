package packaging

import "testing"

func TestMimeForExtMedia(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		".mp4":  "video/mp4",
		".MP4":  "video/mp4",
		".webm": "video/webm",
		".mp3":  "audio/mpeg",
		".avif": "image/avif",
		".wasm": "application/wasm",
		".bin":  "application/octet-stream",
	}
	for ext, want := range cases {
		if got := mimeForExt(ext); got != want {
			t.Errorf("mimeForExt(%q) = %q, want %q", ext, got, want)
		}
	}
}

func TestCacheControlForPublicFile(t *testing.T) {
	t.Parallel()

	tests := map[string]string{
		"app.1a2b3c4d.js":         "public, max-age=31536000, immutable",
		"img/logo.deadbeef99.png": "public, max-age=31536000, immutable",
		"logo.png":                "public, max-age=3600, must-revalidate",
		"app.1a2b3c.js":           "public, max-age=3600, must-revalidate",
		"app.ABCDEF12.js":         "public, max-age=3600, must-revalidate",
		"app.1a2b3c4z.js":         "public, max-age=3600, must-revalidate",
	}
	for name, want := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if got := cacheControlForPublicFile(name); got != want {
				t.Fatalf("cacheControlForPublicFile(%q) = %q, want %q", name, got, want)
			}
		})
	}
}

func TestIsLowerHexDigit(t *testing.T) {
	t.Parallel()

	for _, c := range "0123456789abcdef" {
		if !isLowerHexDigit(c) {
			t.Errorf("%q should be hex", c)
		}
	}

	for _, c := range "gzAF-/ " {
		if isLowerHexDigit(c) {
			t.Errorf("%q should not be lower hex", c)
		}
	}
}
