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
