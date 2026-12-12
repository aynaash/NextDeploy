package main

import (
	"bytes"
	"image"
	"image/png"
	"testing"
)

// A PNG of one flat color compresses to a few kilobytes whatever its pixel
// size, so the 50 MB byte cap alone lets a tiny file decode into gigabytes.
// decodeImage must read the header first and refuse to decode past
// maxDecodePixels, serving the source unoptimized instead.
func TestDecodeImage_RefusesTooManyPixels(t *testing.T) {
	t.Parallel()

	const height = 1000

	width := maxDecodePixels/height + 1

	var buf bytes.Buffer

	err := png.Encode(&buf, image.NewGray(image.Rect(0, 0, width, height)))
	if err != nil {
		t.Fatalf("encode: %v", err)
	}

	if buf.Len() > 1<<20 {
		t.Fatalf("fixture is %d bytes; it should be a small file with a big pixel count", buf.Len())
	}

	img, _ := decodeImage(buf.Bytes())
	if img != nil {
		t.Fatalf("decoded a %dx%d image; want it refused above %d pixels", width, height, maxDecodePixels)
	}
}

// An image at the limit still decodes.
func TestDecodeImage_DecodesWithinLimit(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	err := png.Encode(&buf, image.NewGray(image.Rect(0, 0, 64, 32)))
	if err != nil {
		t.Fatalf("encode: %v", err)
	}

	img, format := decodeImage(buf.Bytes())
	if img == nil || format != "png" {
		t.Fatalf("decodeImage = %v, %q; want a png", img, format)
	}
}
