package nextcore

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParseConfigObjectProjectsImageQualitiesAndRemoteSearch(t *testing.T) {
	t.Parallel()

	config, err := parseConfigObject(map[string]any{
		"images": map[string]any{
			"qualities": []any{50, 75},
			"remotePatterns": []any{
				map[string]any{
					"protocol": "https",
					"hostname": "images.example.com",
					"pathname": "/assets/**",
					"search":   "?v=1",
				},
				map[string]any{
					"hostname": "cdn.example.com",
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	if config.Images == nil || len(config.Images.Qualities) != 2 ||
		config.Images.Qualities[0] != 50 || config.Images.Qualities[1] != 75 {
		t.Fatalf("image qualities = %#v", config.Images)
	}

	patterns := config.Images.RemotePatterns
	if len(patterns) != 2 {
		t.Fatalf("remote patterns = %#v", patterns)
	}

	if !patterns[0].SearchConfigured || patterns[0].Search != "?v=1" {
		t.Fatalf("configured search = %q, configured=%v", patterns[0].Search, patterns[0].SearchConfigured)
	}

	if patterns[1].SearchConfigured {
		t.Fatal("omitted remote pattern search was treated as explicitly configured")
	}
}

// decodeNextConfigJSON decodes a JSON object the way the JS-runtime bridge
// output reaches parseConfigObject (numbers as float64).
func decodeNextConfigJSON(t *testing.T, raw string) map[string]any {
	t.Helper()

	var obj map[string]any

	err := json.Unmarshal([]byte(raw), &obj)
	if err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}

	return obj
}

func TestParseConfigObjectProjectsTopLevelFields(t *testing.T) {
	t.Parallel()

	obj := decodeNextConfigJSON(t, `{
		"basePath": "/docs",
		"output": "standalone",
		"reactStrictMode": true,
		"poweredByHeader": true,
		"trailingSlash": true,
		"pageExtensions": ["tsx", 1, "mdx"],
		"assetPrefix": "https://cdn.example.com",
		"distDir": "build",
		"cleanDistDir": true,
		"generateBuildId": "abc",
		"onDemandEntries": {"maxInactiveAge": 1},
		"compileOptions": {"x": true},
		"skipMiddlewareUrlNormalize": true,
		"skipTrailingSlashRedirect": true,
		"webpack5": true,
		"analyticsId": "UA-1",
		"mdxRs": true,
		"edgeRuntime": "edge",
		"env": {"API": "https://api", "NUM": 3},
		"headers": [{"source": "/a"}],
		"redirects": [{"source": "/b"}],
		"rewrites": [{"source": "/c"}],
		"publicRuntimeConfig": {"p": 1},
		"serverRuntimeConfig": {"s": 2},
		"webpack": "fn",
		"turbopack": {"rules": {}}
	}`)

	cfg, err := parseConfigObject(obj)
	if err != nil {
		t.Fatal(err)
	}

	checks := []struct {
		name string
		got  any
		want any
	}{
		{"basePath", cfg.BasePath, "/docs"},
		{"output", cfg.Output, "standalone"},
		{"reactStrictMode", cfg.ReactStrictMode, true},
		{"poweredByHeader", cfg.PoweredByHeader, true},
		{"trailingSlash", cfg.TrailingSlash, true},
		{"pageExtensions", cfg.PageExtensions, []string{"tsx", "mdx"}},
		{"assetPrefix", cfg.AssetPrefix, "https://cdn.example.com"},
		{"distDir", cfg.DistDir, "build"},
		{"cleanDistDir", cfg.CleanDistDir, true},
		{"generateBuildId", cfg.GenerateBuildID, "abc"},
		{"onDemandEntries", cfg.OnDemandEntries, map[string]any{"maxInactiveAge": float64(1)}},
		{"compileOptions", cfg.CompileOptions, map[string]any{"x": true}},
		{"skipMiddlewareUrlNormalize", cfg.SkipMiddlewareURLNormalize, true},
		{"skipTrailingSlashRedirect", cfg.SkipTrailingSlashRedirect, true},
		{"webpack5", cfg.Webpack5, true},
		{"analyticsId", cfg.AnalyticsID, "UA-1"},
		{"mdxRs", cfg.MdxRs, true},
		{"edgeRuntime", cfg.EdgeRuntime, "edge"},
		{"env keeps only strings", cfg.Env, map[string]string{"API": "https://api"}},
		{"headers", len(cfg.Headers), 1},
		{"redirects", len(cfg.Redirects), 1},
		{"rewrites", len(cfg.Rewrites), 1},
		{"publicRuntimeConfig", cfg.PublicRuntimeConfig, map[string]any{"p": float64(1)}},
		{"serverRuntimeConfig", cfg.ServerRuntimeConfig, map[string]any{"s": float64(2)}},
		{"webpack", cfg.Webpack, "fn"},
		{"turbopack", cfg.Turbopack, map[string]any{"rules": map[string]any{}}},
	}
	for _, check := range checks {
		if !reflect.DeepEqual(check.got, check.want) {
			t.Errorf("%s = %#v, want %#v", check.name, check.got, check.want)
		}
	}
}

func TestParseConfigObjectEmptyConfigDefaults(t *testing.T) {
	t.Parallel()

	cfg, err := parseConfigObject(map[string]any{})
	if err != nil {
		t.Fatal(err)
	}

	if cfg.Images != nil || cfg.Experimental != nil || cfg.I18n != nil {
		t.Errorf("optional sections should be nil: images=%v exp=%v i18n=%v", cfg.Images, cfg.Experimental, cfg.I18n)
	}

	if cfg.GenerateBuildID != nil || cfg.Webpack != nil || cfg.Turbopack != nil {
		t.Error("absent passthrough keys should stay nil")
	}

	if cfg.Headers != nil || cfg.Redirects != nil || cfg.Rewrites != nil || cfg.PageExtensions != nil {
		t.Error("absent arrays should stay nil")
	}

	// These maps are always allocated so callers can range/index safely.
	if cfg.Env == nil || cfg.PublicRuntimeConfig == nil || cfg.ServerRuntimeConfig == nil ||
		cfg.OnDemandEntries == nil || cfg.CompileOptions == nil {
		t.Error("map fields should be non-nil empty maps")
	}
}

func TestParseConfigObjectProjectsExperimental(t *testing.T) {
	t.Parallel()

	obj := decodeNextConfigJSON(t, `{"experimental": {
		"appDir": true,
		"caseSensitiveRoutes": true,
		"deploymentId": "dpl_1",
		"serverComponents": true,
		"serverActions": true,
		"serverActionsBodySizeLimit": 2048,
		"optimizeCss": true,
		"clientRouterFilterAllowedRate": 0.5,
		"swcPlugins": [["plugin", {}]],
		"turbo": {"loaders": {}},
		"webVitalsAttribution": ["CLS"],
		"instrumentationHook": true
	}}`)

	cfg, err := parseConfigObject(obj)
	if err != nil {
		t.Fatal(err)
	}

	exp := cfg.Experimental
	if exp == nil {
		t.Fatal("experimental not parsed")
	}

	if !exp.AppDir || !exp.CaseSensitiveRoutes ||
		!exp.ServerComponents || !exp.ServerActions || !exp.OptimizeCSS {
		t.Errorf("bool flags not projected: %+v", exp)
	}

	if exp.DeploymentID != "dpl_1" || exp.ServerActionsBodySizeLimit != 2048 ||
		exp.ClientRouterFilterAllowedRate != 0.5 || !exp.InstrumentationHook {
		t.Errorf("scalar fields not projected: %+v", exp)
	}

	if len(exp.SwcPlugins) != 1 || len(exp.Turbo) != 1 || exp.Turbotrace == nil ||
		!reflect.DeepEqual(exp.WebVitalsAttribution, []string{"CLS"}) {
		t.Errorf("collection fields not projected: %+v", exp)
	}
}

func TestParseConfigObjectProjectsI18n(t *testing.T) {
	t.Parallel()

	obj := decodeNextConfigJSON(t, `{"i18n": {
		"locales": ["en", "fr"],
		"defaultLocale": "en",
		"localeDetection": true,
		"domains": [
			{"domain": "example.fr", "locales": ["fr"], "defaultLocale": "fr"},
			"not-an-object"
		]
	}}`)

	cfg, err := parseConfigObject(obj)
	if err != nil {
		t.Fatal(err)
	}

	want := &I18nConfig{
		Locales:         []string{"en", "fr"},
		DefaultLocale:   "en",
		LocaleDetection: true,
		Domains: []Domain{
			{Domain: "example.fr", Locales: []string{"fr"}, DefaultLocale: "fr"},
		},
	}
	if !reflect.DeepEqual(cfg.I18n, want) {
		t.Errorf("i18n = %#v, want %#v", cfg.I18n, want)
	}
}

func TestParseImageRemotePatternsSkipsNonObjects(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		raw  any
		want []ImageRemotePattern
	}{
		{name: "not a slice", raw: "nope", want: nil},
		{name: "empty slice", raw: []any{}, want: nil},
		{name: "only junk", raw: []any{"x", 1}, want: nil},
		{
			name: "explicit empty search is configured",
			raw:  []any{"junk", map[string]any{"hostname": "h", "port": "8080", "search": ""}},
			want: []ImageRemotePattern{{
				Protocol: "", Hostname: "h", Port: "8080", PortConfigured: true,
				Pathname: "", Search: "", SearchConfigured: true,
			}},
		},
		{
			name: "non-string search is configured but empty",
			raw:  []any{map[string]any{"search": 5}},
			want: []ImageRemotePattern{{
				Protocol: "", Hostname: "", Port: "", PortConfigured: false,
				Pathname: "", Search: "", SearchConfigured: true,
			}},
		},
		{
			// port "" means the default port only; an absent port means any.
			name: "explicit empty port is configured",
			raw:  []any{map[string]any{"hostname": "h", "port": ""}},
			want: []ImageRemotePattern{{
				Protocol: "", Hostname: "h", Port: "", PortConfigured: true,
				Pathname: "", Search: "", SearchConfigured: false,
			}},
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			got := parseImageRemotePatterns(testCase.raw)
			if !reflect.DeepEqual(got, testCase.want) {
				t.Errorf("got %#v, want %#v", got, testCase.want)
			}
		})
	}
}

func TestParseImageConfigFields(t *testing.T) {
	t.Parallel()

	if parseImageConfig(nil) != nil {
		t.Fatal("nil images should project to nil")
	}

	obj := decodeNextConfigJSON(t, `{
		"domains": ["a.com"], "formats": ["image/avif"], "deviceSizes": [640, 750],
		"imageSizes": [16], "path": "/_next/image", "loader": "custom", "loaderFile": "./l.js",
		"minimumCacheTTL": 60, "unoptimized": true, "dangerouslyAllowSVG": true,
		"contentSecurityPolicy": "default-src 'self'", "contentDispositionType": "inline"
	}`)

	got := parseImageConfig(obj)
	want := &ImageConfig{
		Domains:                []string{"a.com"},
		Formats:                []string{"image/avif"},
		DeviceSizes:            []int{640, 750},
		ImageSizes:             []int{16},
		Qualities:              nil,
		Path:                   "/_next/image",
		Loader:                 "custom",
		LoaderFile:             "./l.js",
		MinimumCacheTTL:        60,
		Unoptimized:            true,
		DangerouslyAllowSVG:    true,
		ContentSecurityPolicy:  "default-src 'self'",
		ContentDispositionType: "inline",
		RemotePatterns:         nil,
		// No localPatterns key: Next's version default applies at runtime.
		LocalPatterns:           nil,
		LocalPatternsConfigured: false,
	}

	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %#v, want %#v", got, want)
	}
}

// TestParseImageLocalPatterns: a declared list (even empty) is told apart
// from an absent one, and an entry's absent search from search "".
func TestParseImageLocalPatterns(t *testing.T) {
	t.Parallel()

	obj := decodeNextConfigJSON(t, `{
		"localPatterns": [{"pathname": "/assets/**", "search": ""}, {"pathname": "/cms/**"}, "junk"]
	}`)

	got := parseImageConfig(obj)
	want := []ImageLocalPattern{
		{Pathname: "/assets/**", Search: "", SearchConfigured: true},
		{Pathname: "/cms/**", Search: "", SearchConfigured: false},
	}

	if !got.LocalPatternsConfigured || !reflect.DeepEqual(got.LocalPatterns, want) {
		t.Errorf("localPatterns = %#v (configured %v), want %#v", got.LocalPatterns, got.LocalPatternsConfigured, want)
	}

	empty := parseImageConfig(decodeNextConfigJSON(t, `{"localPatterns": []}`))
	if !empty.LocalPatternsConfigured || len(empty.LocalPatterns) != 0 {
		t.Errorf("empty localPatterns: %#v configured %v, want declared and empty", empty.LocalPatterns, empty.LocalPatternsConfigured)
	}

	absent := parseImageConfig(decodeNextConfigJSON(t, `{"localPatterns": "nope"}`))
	if absent.LocalPatternsConfigured || absent.LocalPatterns != nil {
		t.Errorf("non-array localPatterns must count as absent: %#v", absent)
	}
}

func TestParseNextConfigEnv(t *testing.T) {
	t.Parallel()

	if got := parseNextConfigEnv("nope"); got == nil || len(got) != 0 {
		t.Errorf("non-map env = %#v, want empty non-nil map", got)
	}

	got := parseNextConfigEnv(map[string]any{"A": "1", "B": 2, "C": nil})
	if !reflect.DeepEqual(got, map[string]string{"A": "1"}) {
		t.Errorf("env = %#v", got)
	}
}

func TestGetIntFromMap(t *testing.T) {
	t.Parallel()

	values := map[string]any{
		"num":      json.Number("42"),
		"numFloat": json.Number("4.5"),
		"float":    float64(7.9),
		"int":      9,
		"string":   "10",
	}

	tests := map[string]int{"num": 42, "numFloat": 0, "float": 7, "int": 9, "string": 0, "missing": 0}
	for key, want := range tests {
		if got := getIntFromMap(values, key); got != want {
			t.Errorf("getIntFromMap(%q) = %d, want %d", key, got, want)
		}
	}
}

func TestGetFloat64FromMap(t *testing.T) {
	t.Parallel()

	values := map[string]any{
		"num":    json.Number("0.25"),
		"badNum": json.Number("x"),
		"float":  float64(1.5),
		"int":    3,
	}

	tests := map[string]float64{"num": 0.25, "badNum": 0, "float": 1.5, "int": 0, "missing": 0}
	for key, want := range tests {
		if got := getFloat64FromMap(values, key); got != want {
			t.Errorf("getFloat64FromMap(%q) = %v, want %v", key, got, want)
		}
	}
}

func TestGetIntSliceFromMap(t *testing.T) {
	t.Parallel()

	values := map[string]any{
		"mixed":    []any{json.Number("1"), json.Number("2.5"), 3, float64(4.7), "5", nil},
		"notSlice": "1,2",
	}

	if got := getIntSliceFromMap(values, "mixed"); !reflect.DeepEqual(got, []int{1, 3, 4}) {
		t.Errorf("mixed = %#v, want [1 3 4]", got)
	}

	if got := getIntSliceFromMap(values, "notSlice"); got != nil {
		t.Errorf("notSlice = %#v, want nil", got)
	}
}

func TestToMapAndToSlice(t *testing.T) {
	t.Parallel()

	if got := toMap("x"); got == nil || len(got) != 0 {
		t.Errorf("toMap(non-map) = %#v, want empty map", got)
	}

	if got := toSlice("x"); got != nil {
		t.Errorf("toSlice(non-slice) = %#v, want nil", got)
	}

	in := []any{1}
	if got := toSlice(in); len(got) != 1 {
		t.Errorf("toSlice(slice) = %#v", got)
	}
}

func TestNextConfigPathCandidates(t *testing.T) {
	t.Parallel()

	got := nextConfigPathCandidates("/app/next.config.mjs")

	want := []string{"/app/next.config.mjs", "/app/next.config.js", "/app/next.config.ts"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestFirstExistingNextConfigPath(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	tsPath := filepath.Join(dir, "next.config.ts")

	err := os.WriteFile(tsPath, []byte("export default {}"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	candidates := nextConfigPathCandidates(filepath.Join(dir, "next.config.mjs"))
	if got := firstExistingNextConfigPath(candidates); got != tsPath {
		t.Errorf("got %q, want %q", got, tsPath)
	}

	if got := firstExistingNextConfigPath([]string{filepath.Join(dir, "missing.js")}); got != "" {
		t.Errorf("got %q, want empty", got)
	}
}

func TestParseNextConfigFileMissing(t *testing.T) {
	t.Parallel()

	missing := filepath.Join(t.TempDir(), "next.config.mjs")

	_, err := ParseNextConfigFile(missing)
	if !errors.Is(err, errNextConfigNotFound) {
		t.Fatalf("err = %v, want errNextConfigNotFound", err)
	}

	// The text is user-facing; keep it identical to the pre-sentinel message.
	if want := "could not find next.config file at " + missing; err.Error() != want {
		t.Errorf("err = %q, want %q", err.Error(), want)
	}

	if !strings.Contains(err.Error(), missing) {
		t.Errorf("error should name the path, got %q", err)
	}
}

func TestBuildTagMap(t *testing.T) {
	t.Parallel()

	got := BuildTagMap([]ISRRoute{
		{Path: "/a", Tags: []string{"posts", "home"}, Revalidate: 60},
		{Path: "/b", Tags: []string{"posts"}, Revalidate: 0},
	})

	// A pure SSG page with tags (Revalidate 0) has no interval.
	want := TagPathMap{
		Tags:      map[string][]string{"posts": {"/a", "/b"}, "home": {"/a"}},
		Intervals: map[string]int{"/a": 60},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %#v, want %#v", got, want)
	}

	empty := BuildTagMap(nil)
	if empty.Tags == nil || empty.Intervals == nil {
		t.Error("BuildTagMap(nil) should return allocated, empty maps")
	}
}

func TestResolvedImageConfigReadsRequiredServerFiles(t *testing.T) {
	dist := t.TempDir()
	if ResolvedImageConfig(dist) != nil {
		t.Fatal("missing required-server-files.json should give nil")
	}

	doc := `{"config":{"images":{"deviceSizes":[640],"imageSizes":[32],"qualities":[75],` +
		`"minimumCacheTTL":14400,"localPatterns":[{"pathname":"**","search":""}]}}}`

	err := os.WriteFile(filepath.Join(dist, "required-server-files.json"), []byte(doc), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg := ResolvedImageConfig(dist)
	if cfg == nil || cfg.MinimumCacheTTL != 14400 || len(cfg.Qualities) != 1 || cfg.Qualities[0] != 75 ||
		!cfg.LocalPatternsConfigured || len(cfg.LocalPatterns) != 1 || !cfg.LocalPatterns[0].SearchConfigured ||
		cfg.LocalPatterns[0].Pathname != "**" || len(cfg.ImageSizes) != 1 {
		t.Fatalf("resolved = %+v", cfg)
	}

	err = os.WriteFile(filepath.Join(dist, "required-server-files.json"), []byte(`{"config":{}}`), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	if ResolvedImageConfig(dist) != nil {
		t.Fatal("config without images should give nil")
	}
}

// Next 14.2 moved deploymentId out of experimental (config-shared.ts
// NextConfig.deploymentId). Reading only experimental.deploymentId missed it.
func TestParseConfigObjectReadsTopLevelDeploymentID(t *testing.T) {
	t.Parallel()

	obj := decodeNextConfigJSON(t, `{"deploymentId": "dpl_top", "experimental": {"deploymentId": "dpl_old"}}`)

	cfg, err := parseConfigObject(obj)
	if err != nil {
		t.Fatal(err)
	}

	if cfg.DeploymentID != "dpl_top" {
		t.Errorf("DeploymentID = %q, want dpl_top", cfg.DeploymentID)
	}

	if cfg.Experimental == nil || cfg.Experimental.DeploymentID != "dpl_old" {
		t.Errorf("experimental.deploymentId not kept: %+v", cfg.Experimental)
	}
}

// experimental.instrumentationHook was a boolean flag (Next 13.2 to 14).
// Parsing it as a string always gave "" for `instrumentationHook: true`.
func TestParseConfigObjectReadsInstrumentationHookAsBool(t *testing.T) {
	t.Parallel()

	obj := decodeNextConfigJSON(t, `{"experimental": {"instrumentationHook": true}}`)

	cfg, err := parseConfigObject(obj)
	if err != nil {
		t.Fatal(err)
	}

	if cfg.Experimental == nil || !cfg.Experimental.InstrumentationHook {
		t.Errorf("instrumentationHook: true not read: %+v", cfg.Experimental)
	}
}

// experimental.useDeploymentId and useDeploymentIdServerActions were removed
// from Next in 14.2 (next.js 02a06175e3, which made deploymentId a
// top-level option): nothing reads them, so they are not projected.
func TestExperimentalConfigHasNoRemovedDeploymentIDFlags(t *testing.T) {
	t.Parallel()

	for field := range reflect.TypeFor[ExperimentalConfig]().Fields() {
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if name == "useDeploymentId" || name == "useDeploymentIdServerActions" {
			t.Errorf("ExperimentalConfig.%s still projects experimental.%s", field.Name, name)
		}
	}
}
