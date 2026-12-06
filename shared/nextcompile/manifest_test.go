package nextcompile

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestBuildManifest_MinimalPayload(t *testing.T) {
	payload := manifestTestPayload("demo")
	payload.BasePath = "/app"
	payload.OutputMode = "standalone"
	payload.BuildID = "build-123"
	payload.AssetVersion = "content-hash-123"
	payload.HasAppRouter = true
	payload.Routes.StaticRoutes = []string{"/", "/about"}
	payload.Routes.SSRRoutes = []string{"/dashboard"}
	payload.Routes.APIRoutes = []string{"/api/users"}
	payload.Routes.DynamicRoutes = []string{"/blog/[slug]"}
	payload.Routes.SSGRoutes = map[string]string{"/blog": "/blog.html"}
	payload.Routes.ISRRoutes = map[string]string{"/news": "/news.html"}
	payload.Routes.ISRDetail = []ISRRoute{{Path: "/news", Tags: []string{"news", "home"}, Revalidate: 60}}

	now := time.Date(2026, 4, 18, 12, 0, 0, 0, time.UTC)

	manifest := BuildManifest(&payload, manifestTestNext("14.2.3"), manifestTestReact("18.3.1"), nil, now)

	if manifest.SchemaVersion != manifestSchemaVersion {
		t.Errorf("schema version: got %s", manifest.SchemaVersion)
	}

	if manifest.AppName != "demo" {
		t.Error("app name lost")
	}

	if manifest.AssetVersion != "content-hash-123" {
		t.Errorf("asset version does not preserve the content fingerprint: %q", manifest.AssetVersion)
	}

	if manifest.GeneratedAt != "2026-04-18T12:00:00Z" {
		t.Errorf("generated at: %s", manifest.GeneratedAt)
	}

	if manifest.ISR.Intervals["/news"] != 60 {
		t.Error("interval missing")
	}

	if got := manifest.ISR.Tags["news"]; len(got) != 1 || got[0] != "/news" {
		t.Errorf("tag index: got %v", got)
	}

	if got := manifest.Routes.Static; len(got) != 2 || got[0] != "/" {
		t.Errorf("static routes: %v", got)
	}

	if !manifest.Features.ISR {
		t.Error("ISR feature should be detected from ISR routes")
	}
}

func TestBuildManifest_FallsBackToBuildIDAssetVersion(t *testing.T) {
	payload := manifestTestPayload("demo")
	payload.BuildID = "build-xyz"

	manifest := BuildManifest(&payload, manifestTestNext("15"), manifestTestReact("19"), nil, time.Unix(0, 0))

	if want := AssetVersionForBuild("build-xyz"); manifest.AssetVersion != want {
		t.Errorf("AssetVersion = %q, want build-ID fallback %q", manifest.AssetVersion, want)
	}

	if manifest.Middleware != nil || manifest.Proxy != nil || manifest.Images != nil || manifest.I18n != nil {
		t.Errorf("absent configs must stay nil: %+v", manifest)
	}
}

func TestAssetVersionForBuild(t *testing.T) {
	first := AssetVersionForBuild("build-123")
	if first == "" || first != AssetVersionForBuild("build-123") {
		t.Fatalf("asset version should be stable and non-empty, got %q", first)
	}

	if first == AssetVersionForBuild("build-456") {
		t.Fatal("different build IDs must get different asset versions")
	}

	if got := AssetVersionForBuild(""); got != "" {
		t.Fatalf("empty build ID asset version = %q, want empty", got)
	}
}

func TestBuildManifest_Deterministic(t *testing.T) {
	// Two identical payloads with keys inserted in different orders should
	// produce byte-identical JSON — guards the reproducible-build claim.
	base := manifestTestPayload("dup")
	base.Routes.StaticRoutes = []string{"/b", "/a", "/c"} // unsorted input.
	base.Routes.SSGRoutes = map[string]string{"/z": "z.html", "/a": "a.html"}

	next := manifestTestNext("14.0.0")
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	first := BuildManifest(&base, next, manifestTestReact(""), nil, now)
	second := BuildManifest(&base, next, manifestTestReact(""), nil, now)

	firstJSON, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}

	secondJSON, err := json.Marshal(second)
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(firstJSON, secondJSON) {
		t.Fatalf("not deterministic:\n%s\n%s", firstJSON, secondJSON)
	}

	// Also verify static routes are sorted in output.
	decoded := manifestTestEmpty()

	err = json.Unmarshal(firstJSON, &decoded)
	if err != nil {
		t.Fatal(err)
	}

	if decoded.Routes.Static[0] != "/a" || decoded.Routes.Static[2] != "/c" {
		t.Errorf("static not sorted: %v", decoded.Routes.Static)
	}
}

func TestEmitManifest_WritesValidJSON(t *testing.T) {
	dir := t.TempDir()
	payload := manifestTestPayload("t")
	payload.Routes.StaticRoutes = []string{"/"}

	manifest := BuildManifest(&payload, manifestTestNext("14.2.0"), manifestTestReact("18.3.1"), nil, time.Now())

	path, err := EmitManifest(&manifest, dir)
	if err != nil {
		t.Fatalf("EmitManifest: %v", err)
	}

	if exp := filepath.Join(dir, "_nextdeploy", "manifest.json"); path != exp {
		t.Errorf("path: got %s, want %s", path, exp)
	}

	buf, err := os.ReadFile(path) // #nosec G304 -- path is under t.TempDir.
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	back := manifestTestEmpty()

	err = json.Unmarshal(buf, &back)
	if err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, buf)
	}

	if back.AppName != "t" {
		t.Error("round trip lost appName")
	}

	if back.SchemaVersion != manifestSchemaVersion {
		t.Error("schema version lost in round trip")
	}
	// Trailing newline for clean diffs.
	if len(buf) == 0 || buf[len(buf)-1] != '\n' {
		t.Error("missing trailing newline")
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	if perm := info.Mode().Perm(); perm != compilerOutputFilePerm {
		t.Errorf("manifest perm = %o, want %o", perm, compilerOutputFilePerm)
	}
}

func TestEmitManifest_Errors(t *testing.T) {
	manifest := manifestTestEmpty()

	t.Run("out dir is a file", func(t *testing.T) {
		outFile := filepath.Join(t.TempDir(), "file")

		err := os.WriteFile(outFile, []byte("x"), 0o600)
		if err != nil {
			t.Fatal(err)
		}

		_, err = EmitManifest(&manifest, outFile)
		if err == nil {
			t.Fatal("expected mkdir error when outDir is a regular file")
		}
	})

	t.Run("manifest path is a directory", func(t *testing.T) {
		outDir := t.TempDir()

		err := os.MkdirAll(filepath.Join(outDir, "_nextdeploy", "manifest.json"), 0o750)
		if err != nil {
			t.Fatal(err)
		}

		_, err = EmitManifest(&manifest, outDir)
		if err == nil {
			t.Fatal("expected write error when manifest.json is a directory")
		}
	})
}

func TestBuildManifest_NextConfigProjection(t *testing.T) {
	payload := manifestTestPayload("app")
	payload.BasePath = "/docs"
	payload.AssetPrefix = "https://cdn.x"
	payload.I18n = &I18nConfig{Locales: []string{"fr", "en"}, DefaultLocale: "en", LocaleDetection: true}
	payload.ImageConfig = &ImageConfig{
		RemotePatterns: []ImageRemotePattern{{Protocol: "https", Hostname: "img.x", Port: "", Pathname: "/**"}},
		Domains:        []string{"img.x"},
		Formats:        []string{"image/webp", "image/avif"},
		Unoptimized:    false,
	}

	manifest := BuildManifest(&payload, manifestTestNext("15.0.0"), manifestTestReact("19.0.0"), nil, time.Unix(0, 0))

	if manifest.BasePath != "/docs" {
		t.Errorf("basePath = %q, want /docs", manifest.BasePath)
	}

	if manifest.AssetPrefix != "https://cdn.x" {
		t.Errorf("assetPrefix = %q, want https://cdn.x", manifest.AssetPrefix)
	}

	if manifest.I18n == nil || manifest.I18n.DefaultLocale != "en" || !manifest.I18n.LocaleDetection {
		t.Fatalf("i18n not carried: %+v", manifest.I18n)
	}
	// Locales are sorted for byte-identical output.
	if manifest.I18n.Locales[0] != "en" {
		t.Errorf("locales not sorted: %v", manifest.I18n.Locales)
	}

	if manifest.Images == nil || len(manifest.Images.Domains) != 1 {
		t.Fatalf("images not carried: %+v", manifest.Images)
	}

	if got := manifest.Images.Formats; !reflect.DeepEqual(got, []string{"image/avif", "image/webp"}) {
		t.Errorf("formats not sorted: %v", got)
	}

	wantPattern := []ManifestImagePat{{Protocol: "https", Hostname: "img.x", Port: "", Pathname: "/**"}}
	if !reflect.DeepEqual(manifest.Images.RemotePatterns, wantPattern) {
		t.Errorf("remote patterns = %+v, want %+v", manifest.Images.RemotePatterns, wantPattern)
	}

	if !manifest.Features.ImageOptimize || !manifest.Features.I18n {
		t.Errorf("image/i18n features not detected: %+v", manifest.Features)
	}
}

func TestBuildManifest_MiddlewareConditions(t *testing.T) {
	payload := manifestTestPayload("app")
	payload.Middleware = manifestTestMiddleware("middleware.ts", &MiddlewareMatcher{
		Pathname: "/app/:path*",
		Pattern:  "^/app/.*",
		Has:      []MiddlewareCondition{{Type: "cookie", Key: "session", Value: ""}},
		Missing:  []MiddlewareCondition{{Type: "header", Key: "x-skip", Value: ""}},
	})

	manifest := BuildManifest(&payload, manifestTestNext("15"), manifestTestReact("19"), nil, time.Unix(0, 0))
	if manifest.Middleware == nil || len(manifest.Middleware.Matchers) != 1 {
		t.Fatalf("middleware not carried: %+v", manifest.Middleware)
	}

	got := manifest.Middleware.Matchers[0]
	if len(got.Has) != 1 || got.Has[0].Key != "session" || got.Has[0].Type != "cookie" {
		t.Fatalf("has not carried: %+v", got.Has)
	}

	if len(got.Missing) != 1 || got.Missing[0].Type != "header" {
		t.Fatalf("missing not carried: %+v", got.Missing)
	}
	// The conditions must survive to the emitted JSON the runtime reads.
	encoded, err := json.Marshal(manifest.Middleware)
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Contains(encoded, []byte(`"has":[{"type":"cookie","key":"session"}]`)) {
		t.Errorf("has conditions missing from manifest JSON: %s", encoded)
	}
}

func TestBuildManifest_MiddlewareWithoutConditionsOmitsKeys(t *testing.T) {
	payload := manifestTestPayload("app")
	payload.Middleware = manifestTestMiddleware("middleware.ts", &MiddlewareMatcher{
		Pathname: "/app/:path*",
		Pattern:  "",
		Has:      nil,
		Missing:  nil,
	})

	manifest := BuildManifest(&payload, manifestTestNext("15"), manifestTestReact("19"), nil, time.Unix(0, 0))

	encoded, err := json.Marshal(manifest.Middleware)
	if err != nil {
		t.Fatal(err)
	}

	if bytes.Contains(encoded, []byte(`"has"`)) || bytes.Contains(encoded, []byte(`"missing"`)) {
		t.Errorf("empty conditions must be omitted, got: %s", encoded)
	}
}

func TestConvertMiddlewareConfig(t *testing.T) {
	if convertMiddlewareConfig(nil) != nil {
		t.Fatal("nil config must stay nil")
	}

	config := manifestTestMiddleware("proxy.ts", &MiddlewareMatcher{
		Pathname: "/p", Pattern: "^/p$", Has: nil, Missing: nil,
	})
	config.Runtime = "nodejs"

	got := convertMiddlewareConfig(config)
	want := &ManifestMiddle{
		Path:     "proxy.ts",
		Matchers: []ManifestMiddleMat{{Pathname: "/p", Pattern: "^/p$", Has: nil, Missing: nil}},
		Runtime:  "nodejs",
	}

	if !reflect.DeepEqual(got, want) {
		t.Errorf("convertMiddlewareConfig = %+v, want %+v", got, want)
	}
}

func TestConvertImageConfig(t *testing.T) {
	if convertImageConfig(nil) != nil {
		t.Fatal("nil config must stay nil")
	}

	got := convertImageConfig(&ImageConfig{
		RemotePatterns: nil,
		Domains:        []string{"b.x", "a.x"},
		Formats:        nil,
		Unoptimized:    true,
	})
	want := &ManifestImages{RemotePatterns: nil, Domains: []string{"a.x", "b.x"}, Formats: nil, Unoptimized: true}

	if !reflect.DeepEqual(got, want) {
		t.Errorf("convertImageConfig = %+v, want %+v", got, want)
	}
}

func TestConvertI18nConfig(t *testing.T) {
	if convertI18nConfig(nil) != nil {
		t.Fatal("nil config must stay nil")
	}

	got := convertI18nConfig(&I18nConfig{Locales: []string{"sv", "de"}, DefaultLocale: "de", LocaleDetection: false})
	want := &ManifestI18n{Locales: []string{"de", "sv"}, DefaultLocale: "de", LocaleDetection: false}

	if !reflect.DeepEqual(got, want) {
		t.Errorf("convertI18nConfig = %+v, want %+v", got, want)
	}
}

func TestBuildManifest_ProxyCarried(t *testing.T) {
	payload := manifestTestPayload("app")
	payload.Proxy = manifestTestMiddleware("proxy.ts", &MiddlewareMatcher{
		Pathname: "/", Pattern: "", Has: nil, Missing: nil,
	})

	manifest := BuildManifest(&payload, manifestTestNext("16"), manifestTestReact("19"), nil, time.Unix(0, 0))

	if manifest.Proxy == nil || manifest.Proxy.Path != "proxy.ts" {
		t.Fatalf("proxy not carried: %+v", manifest.Proxy)
	}
}

func TestBuildFeatures(t *testing.T) {
	withFlags := func(kind RouteKind, mutate func(ref *ModuleRef)) ModuleRef {
		ref := manifestTestRef(kind)
		mutate(&ref)

		return ref
	}
	noop := func(*ModuleRef) {}

	cases := []struct {
		name  string
		refs  []ModuleRef
		check func(features ManifestFeatures) bool
	}{
		{"middleware", []ModuleRef{manifestTestRef(RouteKindMiddleware)}, func(f ManifestFeatures) bool { return f.Middleware }},
		{"proxy", []ModuleRef{manifestTestRef(RouteKindProxy)}, func(f ManifestFeatures) bool { return f.Proxy }},
		{
			"rsc",
			[]ModuleRef{withFlags(RouteKindPage, func(ref *ModuleRef) { ref.UsesRSC = true })},
			func(f ManifestFeatures) bool { return f.RSC },
		},
		{
			"actions",
			[]ModuleRef{withFlags(RouteKindPage, func(ref *ModuleRef) { ref.HasActions = true })},
			func(f ManifestFeatures) bool { return f.ServerActions },
		},
		{
			"ppr",
			[]ModuleRef{withFlags(RouteKindPage, func(ref *ModuleRef) { ref.PPREnabled = true })},
			func(f ManifestFeatures) bool { return f.PPR },
		},
		{
			"after",
			[]ModuleRef{withFlags(RouteKindPage, func(ref *ModuleRef) { ref.UsesAfter = true })},
			func(f ManifestFeatures) bool { return f.After },
		},
		{
			"flag survives later refs",
			[]ModuleRef{manifestTestRef(RouteKindMiddleware), withFlags(RouteKindPage, noop)},
			func(f ManifestFeatures) bool { return f.Middleware },
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			payload := manifestTestPayload("app")
			if !testCase.check(buildFeatures(&payload, testCase.refs)) {
				t.Errorf("feature %q not detected", testCase.name)
			}
		})
	}

	t.Run("no evidence means all false", func(t *testing.T) {
		payload := manifestTestPayload("app")
		payload.ImageConfig = &ImageConfig{RemotePatterns: nil, Domains: nil, Formats: nil, Unoptimized: true}
		payload.I18n = &I18nConfig{Locales: nil, DefaultLocale: "", LocaleDetection: false}

		got := buildFeatures(&payload, []ModuleRef{manifestTestRef(RouteKindPage), manifestTestRef(RouteKindAPI)})
		if got != manifestTestNoFeatures() {
			t.Errorf("features = %+v, want all false", got)
		}
	})
}

func TestMergeModuleRefFeatures_NeverClearsFlags(t *testing.T) {
	features := manifestTestNoFeatures()
	features.RSC = true
	features.Middleware = true

	ref := manifestTestRef(RouteKindPage)
	mergeModuleRefFeatures(&features, &ref)

	if !features.RSC || !features.Middleware {
		t.Errorf("merge cleared an existing flag: %+v", features)
	}
}

func TestBuildManifestISR_SortsTagPathsAndSkipsZeroIntervals(t *testing.T) {
	got := buildManifestISR([]ISRRoute{
		{Path: "/z", Tags: []string{"t"}, Revalidate: 0},
		{Path: "/a", Tags: []string{"t"}, Revalidate: 30},
	})

	if !reflect.DeepEqual(got.Tags["t"], []string{"/a", "/z"}) {
		t.Errorf("tag paths not sorted: %v", got.Tags["t"])
	}

	if _, ok := got.Intervals["/z"]; ok {
		t.Error("zero revalidate must not produce an interval")
	}

	if got.Intervals["/a"] != 30 {
		t.Errorf("interval /a = %d, want 30", got.Intervals["/a"])
	}
}

func TestSortedCopyAndCopyMap(t *testing.T) {
	if sortedCopy(nil) != nil {
		t.Error("sortedCopy(nil) must be nil so omitempty drops the key")
	}

	input := []string{"b", "a"}
	got := sortedCopy(input)

	if !reflect.DeepEqual(got, []string{"a", "b"}) || input[0] != "b" {
		t.Errorf("sortedCopy = %v (input %v); want sorted copy, input untouched", got, input)
	}

	if empty := copyMap(nil); empty == nil || len(empty) != 0 {
		t.Errorf("copyMap(nil) = %#v, want non-nil empty map (encodes as {})", empty)
	}

	source := map[string]string{"k": "v"}
	copied := copyMap(source)
	copied["k"] = "changed"

	if source["k"] != "v" {
		t.Error("copyMap must not alias the source map")
	}
}

func TestConvertSlices_EmptyInputIsNil(t *testing.T) {
	if convertMatchers(nil) != nil || convertConds(nil) != nil || convertRemotePatterns(nil) != nil {
		t.Error("empty inputs must convert to nil so omitempty drops the JSON key")
	}
}
