package nextcore

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// cspDefaultGolden is the exact fallback policy BuildCSP returned before the
// lint refactor; defaultCSP must keep producing these bytes.
const cspDefaultGolden = "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; object-src 'none'; base-uri 'self'; form-action 'self'; upgrade-insecure-requests;"

func TestDetectFeaturesNilConfig(t *testing.T) {
	t.Parallel()

	got := DetectFeatures(nil)
	if got.DistDir != ".next" || got.ExportDir != "out" {
		t.Fatalf("dirs = %q/%q, want .next/out", got.DistDir, got.ExportDir)
	}

	if got.HasYouTube || got.UserDefinedCSP || got.AllowedOrigins != nil || got.HasExternalImages != nil {
		t.Fatalf("nil config should yield no features, got %+v", got)
	}
}

func TestDetectFeaturesImagesFlagsAndDirs(t *testing.T) {
	t.Parallel()

	cfg := decodeNextConfigJSON(t, `{
		"distDir": "build",
		"images": {
			"domains": ["i.ytimg.com", "cdn.example.com"],
			"remotePatterns": [{"hostname": "JS.Stripe.com"}, {"hostname": "res.cloudinary.com"}]
		},
		"experimental": {"serverActions": true},
		"i18n": {"locales": ["en"]}
	}`)

	nextCfg, err := parseConfigObject(cfg)
	if err != nil {
		t.Fatal(err)
	}

	got := DetectFeatures(nextCfg)

	wantHosts := []string{"i.ytimg.com", "cdn.example.com", "JS.Stripe.com", "res.cloudinary.com"}
	if !slices.Equal(got.AllowedOrigins, wantHosts) || !slices.Equal(got.HasExternalImages, wantHosts) {
		t.Fatalf("hosts = %v / %v, want %v", got.AllowedOrigins, got.HasExternalImages, wantHosts)
	}

	if !got.HasYouTube || !got.HasStripe || !got.HasCloudinary || got.HasGoogleFonts || got.HasGoogleAnalytics {
		t.Fatalf("service flags wrong: %+v", got)
	}

	if !got.HasServerActions || !got.HasI18n || got.UserDefinedCSP {
		t.Fatalf("config flags wrong: %+v", got)
	}

	if got.DistDir != "build" || got.ExportDir != "out" {
		t.Fatalf("dirs = %q/%q, want build/out", got.DistDir, got.ExportDir)
	}
}

func TestDetectFeaturesEmptyConfigDefaults(t *testing.T) {
	t.Parallel()

	got := DetectFeatures(new(NextConfig))
	if got.DistDir != ".next" || got.ExportDir != "out" || got.HasServerActions || got.HasI18n {
		t.Fatalf("unexpected features for empty config: %+v", got)
	}
}

func TestDetectFeaturesUserDefinedCSP(t *testing.T) {
	t.Parallel()

	cfg := new(NextConfig)
	cfg.Headers = []any{
		map[string]any{"source": "/(.*)", "headers": []any{
			map[string]any{"key": "Content-Security-Policy", "value": "default-src 'none'"},
		}},
	}

	if !DetectFeatures(cfg).UserDefinedCSP {
		t.Fatal("expected UserDefinedCSP for a Content-Security-Policy header")
	}
}

func TestHeadersDefineCSP(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		headers []any
		want    bool
	}{
		{name: "nil", headers: nil, want: false},
		{name: "rule not an object", headers: []any{"x", 1}, want: false},
		{name: "headers not a list", headers: []any{map[string]any{"headers": "nope"}}, want: false},
		{name: "entry not an object", headers: []any{map[string]any{"headers": []any{"x"}}}, want: false},
		{name: "key not a string", headers: []any{map[string]any{"headers": []any{map[string]any{"key": 1}}}}, want: false},
		{
			name:    "other header",
			headers: []any{map[string]any{"headers": []any{map[string]any{"key": "X-Frame-Options"}}}},
			want:    false,
		},
		{
			name: "csp in second rule, lower case",
			headers: []any{
				map[string]any{"headers": []any{map[string]any{"key": "X-Frame-Options"}}},
				map[string]any{"headers": []any{map[string]any{"key": "content-security-policy"}}},
			},
			want: true,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			if got := headersDefineCSP(testCase.headers); got != testCase.want {
				t.Fatalf("headersDefineCSP = %v, want %v", got, testCase.want)
			}
		})
	}
}

func TestIsCSPHeaderEntry(t *testing.T) {
	t.Parallel()

	if isCSPHeaderEntry("content-security-policy") {
		t.Fatal("a bare string is not a header entry")
	}

	if !isCSPHeaderEntry(map[string]any{"key": "CONTENT-SECURITY-POLICY"}) {
		t.Fatal("key match must be case-insensitive")
	}
}

// serviceFlagNames lists the well-known-service flags set on features, so
// tests can compare them without building full DetectedFeatures literals.
func serviceFlagNames(features *DetectedFeatures) []string {
	var names []string

	for _, flag := range []struct {
		name string
		set  bool
	}{
		{name: "youtube", set: features.HasYouTube},
		{name: "fonts", set: features.HasGoogleFonts},
		{name: "analytics", set: features.HasGoogleAnalytics},
		{name: "stripe", set: features.HasStripe},
		{name: "cloudinary", set: features.HasCloudinary},
	} {
		if flag.set {
			names = append(names, flag.name)
		}
	}

	return names
}

func TestDetectWellKnownService(t *testing.T) {
	t.Parallel()

	cases := []struct {
		host string
		want []string
	}{
		{host: "www.YouTube.com", want: []string{"youtube"}},
		{host: "youtu.be", want: []string{"youtube"}},
		{host: "fonts.gstatic.com", want: []string{"fonts"}},
		{host: "fonts.google.com", want: []string{"fonts"}},
		{host: "www.googletagmanager.com", want: []string{"analytics"}},
		{host: "m.stripe.network", want: []string{"stripe"}},
		{host: "res.cloudinary.com", want: []string{"cloudinary"}},
		{host: "cdn.example.com", want: nil},
		// First matching rule wins: a youtube needle beats a later stripe one.
		{host: "youtube.com.stripe.com", want: []string{"youtube"}},
	}

	for _, testCase := range cases {
		t.Run(testCase.host, func(t *testing.T) {
			t.Parallel()

			var got DetectedFeatures

			detectWellKnownService(&got, testCase.host)

			if names := serviceFlagNames(&got); !slices.Equal(names, testCase.want) {
				t.Fatalf("detectWellKnownService(%q) set %v, want %v", testCase.host, names, testCase.want)
			}
		})
	}
}

func TestBuildCSPNilAndUserDefined(t *testing.T) {
	t.Parallel()

	if got := BuildCSP(nil); got != cspDefaultGolden {
		t.Fatalf("BuildCSP(nil) = %s", got)
	}

	var userDefined DetectedFeatures

	userDefined.UserDefinedCSP = true
	userDefined.HasYouTube = true

	if got := BuildCSP(&userDefined); got != cspDefaultGolden {
		t.Fatalf("BuildCSP(user defined) = %s", got)
	}
}

func TestBuildCSPGolden(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		setup func(features *DetectedFeatures)
		want  string
	}{
		{
			name:  "baseline",
			setup: func(*DetectedFeatures) {},
			want:  "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; frame-src 'self'; connect-src 'self'; font-src 'self'; media-src 'self'; object-src 'none'; base-uri 'self'; form-action 'self'; upgrade-insecure-requests;",
		},
		{
			name: "every service plus external images",
			setup: func(features *DetectedFeatures) {
				features.HasYouTube = true
				features.HasGoogleFonts = true
				features.HasGoogleAnalytics = true
				features.HasStripe = true
				features.HasCloudinary = true
				features.HasExternalImages = []string{"res.cloudinary.com", "cdn.example.com"}
			},
			want: "default-src 'self'; script-src 'self' 'unsafe-inline' https://www.youtube.com https://www.googletagmanager.com https://www.google-analytics.com https://js.stripe.com; style-src 'self' 'unsafe-inline' https://fonts.googleapis.com; img-src 'self' data: https://i.ytimg.com https://img.youtube.com https://www.google-analytics.com https://res.cloudinary.com https://cdn.example.com; frame-src 'self' https://www.youtube.com https://www.youtube-nocookie.com https://js.stripe.com https://hooks.stripe.com; connect-src 'self' https://www.youtube.com https://www.google-analytics.com https://analytics.google.com https://api.stripe.com https://res.cloudinary.com https://cdn.example.com; font-src 'self' https://fonts.gstatic.com; media-src 'self' https://www.youtube.com; object-src 'none'; base-uri 'self'; form-action 'self'; upgrade-insecure-requests;",
		},
		{
			name: "duplicate external images are added once",
			setup: func(features *DetectedFeatures) {
				features.HasExternalImages = []string{"a.example", "a.example"}
			},
			want: "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self' data: https://a.example; frame-src 'self'; connect-src 'self' https://a.example; font-src 'self'; media-src 'self'; object-src 'none'; base-uri 'self'; form-action 'self'; upgrade-insecure-requests;",
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			var features DetectedFeatures

			testCase.setup(&features)

			if got := BuildCSP(&features); got != testCase.want {
				t.Fatalf("BuildCSP mismatch\n got: %s\nwant: %s", got, testCase.want)
			}
		})
	}
}

func TestDefaultCSPBytesUnchanged(t *testing.T) {
	t.Parallel()

	if got := defaultCSP(); got != cspDefaultGolden {
		t.Fatalf("defaultCSP changed\n got: %s\nwant: %s", got, cspDefaultGolden)
	}
}

func TestCSPSourcesAllowHelpers(t *testing.T) {
	t.Parallel()

	sources := newBaseCSPSources()
	sources.allowGoogleFonts()

	if !slices.Equal(sources.styleSrc, []string{"'self'", "'unsafe-inline'", "https://fonts.googleapis.com"}) {
		t.Fatalf("styleSrc = %v", sources.styleSrc)
	}

	if !slices.Equal(sources.fontSrc, []string{"'self'", "https://fonts.gstatic.com"}) {
		t.Fatalf("fontSrc = %v", sources.fontSrc)
	}

	sources.allowCloudinary()
	sources.allowExternalImages([]string{"res.cloudinary.com"})

	if !slices.Equal(sources.connectSrc, []string{"'self'", "https://res.cloudinary.com"}) {
		t.Fatalf("external image already in img-src must not be re-added: %v", sources.connectSrc)
	}
}

func TestContains(t *testing.T) {
	t.Parallel()

	if !contains([]string{"a", "b"}, "b") || contains(nil, "a") {
		t.Fatal("contains wrong")
	}
}

func TestBuildHasServerActions(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name     string
		distDir  string
		manifest string
		want     bool
	}{
		{name: "node action", distDir: "", manifest: `{"node":{"7f00aa":{"workers":{}}},"edge":{}}`, want: true},
		{name: "edge action", distDir: "build", manifest: `{"node":{},"edge":{"7f00bb":{}}}`, want: true},
		{name: "app router without actions", distDir: "", manifest: `{"node":{},"edge":{},"encryptionKey":"x"}`, want: false},
		{name: "no manifest (pages router)", distDir: "", manifest: "", want: false},
		{name: "unreadable JSON", distDir: "", manifest: `{"node":`, want: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			cwd := t.TempDir()

			if test.manifest != "" {
				dist := test.distDir
				if dist == "" {
					dist = nextBuildDistDirDefault
				}

				dir := filepath.Join(cwd, dist, "server")

				err := os.MkdirAll(dir, 0o750)
				if err != nil {
					t.Fatal(err)
				}

				err = os.WriteFile(filepath.Join(dir, serverReferenceManifestName), []byte(test.manifest), 0o600)
				if err != nil {
					t.Fatal(err)
				}
			}

			if got := buildHasServerActions(cwd, test.distDir); got != test.want {
				t.Errorf("buildHasServerActions = %v, want %v", got, test.want)
			}
		})
	}
}
