package main

import (
	"bytes"
	"image/gif"
)

// Source types sniffImage recognizes beyond JPEG, PNG and SVG.
const (
	mimeGIF  = "image/gif"
	mimeWebP = "image/webp"
	mimeAVIF = "image/avif"
	mimeICO  = "image/x-icon"
	mimeBMP  = "image/bmp"
	mimeTIFF = "image/tiff"
)

// sniffLength is how much of the body sniffImage looks at for an SVG root.
const sniffLength = 512

// sniffImage reads the image type from the magic bytes, like Next's
// detectContentType; "" for anything that is not an image.
func sniffImage(data []byte) string {
	signatures := []struct {
		prefix []byte
		offset int
		mime   string
	}{
		{[]byte{0xFF, 0xD8, 0xFF}, 0, mimeJPEG},
		{[]byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A}, 0, mimePNG},
		{[]byte("GIF8"), 0, mimeGIF},
		{[]byte("WEBP"), 8, mimeWebP},
		{[]byte("ftypavif"), 4, mimeAVIF},
		{[]byte("ftypavis"), 4, mimeAVIF},
		{[]byte{0x00, 0x00, 0x01, 0x00}, 0, mimeICO},
		{[]byte("BM"), 0, mimeBMP},
		{[]byte{'I', 'I', 0x2A, 0x00}, 0, mimeTIFF},
		{[]byte{'M', 'M', 0x00, 0x2A}, 0, mimeTIFF},
	}

	for _, sig := range signatures {
		end := sig.offset + len(sig.prefix)
		if len(data) >= end && bytes.Equal(data[sig.offset:end], sig.prefix) {
			return sig.mime
		}
	}

	head := bytes.ToLower(bytes.TrimSpace(data[:min(len(data), sniffLength)]))
	if bytes.HasPrefix(head, []byte("<svg")) ||
		(bytes.HasPrefix(head, []byte("<?xml")) && bytes.Contains(head, []byte("<svg"))) {
		return mimeSVG
	}

	return ""
}

// isAnimatedGIF reports whether a GIF has more than one frame. Next serves
// animated images as they are instead of flattening them to one frame.
func isAnimatedGIF(data []byte) bool {
	decoded, err := gif.DecodeAll(bytes.NewReader(data))

	return err == nil && len(decoded.Image) > 1
}
