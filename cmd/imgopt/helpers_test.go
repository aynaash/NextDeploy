package main

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"net/url"
)

// fetchImage fetches raw the way handle does and decodes it, for tests that
// exercise one source path.
func (o *optimizer) fetchImage(ctx context.Context, raw string) (image.Image, string, error) {
	parsed, err := url.Parse(raw)
	if err != nil {
		return nil, "", fmt.Errorf("parse: %w", err)
	}

	req := &imageRequest{href: raw, parsed: parsed, absolute: parsed.Host != "", width: 0, quality: 0}

	source, err := o.fetchSource(ctx, req)
	if err != nil {
		return nil, "", err
	}

	img, format, err := image.Decode(bytes.NewReader(source.data))
	if err != nil {
		return nil, "", fmt.Errorf("decode: %w", err)
	}

	return img, format, nil
}
