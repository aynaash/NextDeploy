package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	xdraw "golang.org/x/image/draw"
)

type ImageOptConfig struct {
	AllowedDomains []string  `json:"allowed_domains"`
	RemotePatterns []Pattern `json:"remote_patterns"`
	DeviceSizes    []int     `json:"device_sizes"`
	ImageSizes     []int     `json:"image_sizes"`
	Formats        []string  `json:"formats"`
}

type Pattern struct {
	Protocol string `json:"protocol"`
	Hostname string `json:"hostname"`
	Port     string `json:"port"`
	Pathname string `json:"pathname"`
}

var (
	sourceBucket string
	imageConfig  ImageOptConfig
	s3Client     *s3.Client
)

func init() {
	sourceBucket = os.Getenv("SOURCE_BUCKET")

	if configJSON := os.Getenv("IMAGE_CONFIG_JSON"); configJSON != "" {
		err := json.Unmarshal([]byte(configJSON), &imageConfig)
		if err != nil {
			fmt.Printf("Warning: failed to parse IMAGE_CONFIG_JSON: %v\n", err)
		}
	}

	// Fallback to legacy ALLOWED_DOMAINS.
	if len(imageConfig.AllowedDomains) == 0 {
		if dm := os.Getenv("ALLOWED_DOMAINS"); dm != "" {
			imageConfig.AllowedDomains = strings.Split(dm, ",")
		}
	}

	// Default device sizes if not configured.
	if len(imageConfig.DeviceSizes) == 0 {
		imageConfig.DeviceSizes = []int{640, 750, 828, 1080, 1200, 1920, 2048, 3840}
	}

	cfg, err := config.LoadDefaultConfig(context.Background())
	if err == nil {
		s3Client = s3.NewFromConfig(cfg)
	} else {
		fmt.Printf("Warning: failed to initialize AWS config: %v\n", err)
	}
}

func handler(ctx context.Context, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	params := req.QueryStringParameters
	rawURL := params["url"]
	width, _ := strconv.Atoi(params["w"])
	quality, _ := strconv.Atoi(params["q"])

	if quality == 0 {
		quality = 75
	}

	if rawURL == "" {
		return errResponse(400, "Missing 'url' parameter"), nil
	}

	// Validate width against configured device sizes.
	if width > 0 && len(imageConfig.DeviceSizes) > 0 {
		validWidth := slices.Contains(imageConfig.DeviceSizes, width)
		if !validWidth {
			return errResponse(400, fmt.Sprintf("Invalid width %d", width)), nil
		}
	}

	// 1. Fetch source image.
	src, format, err := fetchImage(ctx, rawURL)
	if err != nil {
		fmt.Printf("Error fetching image %s: %v\n", rawURL, err)

		return errResponse(404, "could not fetch image"), nil
	}

	// 2. Resize to requested width, preserve aspect ratio.
	if width > 0 {
		src = resizeToWidth(src, width)
	}

	// 3. Encode (fallback to JPEG/PNG since pure go webp encoding is complex for this scope).
	var buf bytes.Buffer

	contentType := "image/jpeg"

	// Fast safe pure go fallback.
	if format == "png" {
		contentType = "image/png"
		err = png.Encode(&buf, src)
	} else {
		err = jpeg.Encode(&buf, src, &jpeg.Options{Quality: quality})
	}

	if err != nil {
		fmt.Printf("Error encoding image: %v\n", err)

		return errResponse(500, "could not encode image"), nil
	}

	// 4. Return base64 body.
	return events.APIGatewayV2HTTPResponse{
		StatusCode:      200,
		IsBase64Encoded: true,
		Headers: map[string]string{
			"Content-Type":  contentType,
			"Cache-Control": "public, max-age=31536000, immutable",
		},
		Body: base64.StdEncoding.EncodeToString(buf.Bytes()),
	}, nil
}

// resizeToWidth scales src to the requested width, preserving aspect ratio
// (height derived from the source ratio, matching the old imaging.Resize(w, 0)
// behavior). CatmullRom is a high-quality bicubic resampler — a close stand-in
// for Lanczos for downscaling. Replacing imaging here also drops the
// unmaintained github.com/disintegration/imaging dependency and, with it, the
// transitively-registered TIFF/BMP decoders (GHSA-q7pp-wcgr-pffx): a crafted
// TIFF now fails to decode instead of being able to crash the function.
func resizeToWidth(src image.Image, width int) image.Image {
	b := src.Bounds()
	if width <= 0 || b.Dx() <= 0 || b.Dy() <= 0 {
		return src
	}

	height := max(int(math.Round(float64(b.Dy())*float64(width)/float64(b.Dx()))), 1)
	dst := image.NewRGBA(image.Rect(0, 0, width, height))
	xdraw.CatmullRom.Scale(dst, dst.Bounds(), src, b, xdraw.Over, nil)

	return dst
}

func fetchImage(ctx context.Context, rawURL string) (image.Image, string, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, "", err
	}

	if parsed.Host == "" {
		// It's a relative URL, fetch directly from S3 using SDK instead of public HTTP.
		if s3Client == nil {
			return nil, "", errors.New("s3 client is not initialized")
		}

		objectKey := strings.TrimPrefix(rawURL, "/")

		resp, err := s3Client.GetObject(ctx, &s3.GetObjectInput{
			Bucket: aws.String(sourceBucket),
			Key:    aws.String(objectKey),
		})
		if err != nil {
			return nil, "", fmt.Errorf("failed to get S3 object: %w", err)
		}
		defer resp.Body.Close()

		return image.Decode(resp.Body)
	}

	// It's an external URL, validate against allowed domains and remote patterns.
	if !isAllowedDomain(parsed.Host, parsed.Scheme) {
		return nil, "", fmt.Errorf("domain %s is not permitted", parsed.Host)
	}

	// The initial host is allow-listed, but http.Get follows redirects by
	// default — an allowed origin could 302 to an internal address (SSRF). Use a
	// client that re-validates every hop against the same allowlist so a
	// redirect can never escape the permitted domains.
	client := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}

			if !isAllowedDomain(req.URL.Host, req.URL.Scheme) {
				return fmt.Errorf("redirect to disallowed domain %s blocked", req.URL.Host)
			}

			return nil
		},
	}

	// Reconstruct a validated target URL to prevent SSRF.
	targetURL := &url.URL{
		Scheme:   parsed.Scheme,
		Host:     parsed.Host,
		Path:     parsed.Path,
		RawQuery: parsed.RawQuery,
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL.String(), http.NoBody)
	if err != nil {
		return nil, "", err
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return nil, "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	img, format, err := image.Decode(resp.Body)

	return img, format, err
}

func isPrivateOrLocal(host string) bool {
	h := host
	if strings.Contains(h, ":") {
		if parsedHost, _, err := net.SplitHostPort(h); err == nil {
			h = parsedHost
		}
	}

	if strings.EqualFold(h, "localhost") {
		return true
	}

	ip := net.ParseIP(h)
	if ip != nil {
		if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() {
			return true
		}

		if ip.String() == "169.254.169.254" {
			return true
		}
	}

	return false
}

func isAllowedDomain(host, scheme string) bool {
	if scheme != "http" && scheme != "https" {
		return false
	}

	if isPrivateOrLocal(host) {
		return false
	}

	// Check allowed domains list.
	for _, d := range imageConfig.AllowedDomains {
		clean := strings.TrimSpace(d)
		if clean != "" && (host == clean || strings.HasPrefix(host, clean+":")) {
			return true
		}
	}

	// Check remote patterns.
	for _, pattern := range imageConfig.RemotePatterns {
		if pattern.Protocol != "" && pattern.Protocol != scheme {
			continue
		}

		if pattern.Hostname != "" && !matchHostname(host, pattern.Hostname) {
			continue
		}

		return true
	}

	// Deny by default if not explicitly allowed.
	return false
}

func matchHostname(host, pattern string) bool {
	// Support wildcards like *.example.com.
	if strings.HasPrefix(pattern, "*.") {
		suffix := pattern[1:] // .example.com.

		return strings.HasSuffix(host, suffix)
	}

	return host == pattern
}

func errResponse(code int, msg string) events.APIGatewayV2HTTPResponse {
	return events.APIGatewayV2HTTPResponse{
		StatusCode: code,
		Headers: map[string]string{
			"Content-Type": "text/plain",
		},
		Body: msg,
	}
}

func main() {
	lambda.Start(handler)
}
