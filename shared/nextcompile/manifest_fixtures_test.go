package nextcompile

// manifestTestPayload returns a Payload with every field explicit and only
// AppName set. Tests assign the fields they vary afterwards.
func manifestTestPayload(appName string) Payload {
	routes := compilerTestRoutes(nil, nil)

	payload := compilerTestPayload(appName, false, &routes)
	payload.DistDir = ""

	return payload
}

// manifestTestNext builds a NextVersion carrying only the raw string, which
// is all BuildManifest reads.
func manifestTestNext(raw string) NextVersion {
	return NextVersion{Major: 0, Minor: 0, Patch: 0, Raw: raw}
}

// manifestTestReact builds a ReactVersion carrying only the raw string.
func manifestTestReact(raw string) ReactVersion {
	return ReactVersion{Major: 0, Minor: 0, Patch: 0, Raw: raw}
}

// manifestTestRef builds a ModuleRef of the given kind with every other
// field zero.
func manifestTestRef(kind RouteKind) ModuleRef {
	ref := compilerTestModuleRef("", nil)
	ref.RoutePath = ""
	ref.Kind = kind

	return ref
}

// manifestTestMiddleware builds a MiddlewareConfig with one matcher.
func manifestTestMiddleware(path string, matcher *MiddlewareMatcher) *MiddlewareConfig {
	return &MiddlewareConfig{
		Path:     path,
		Matchers: []MiddlewareMatcher{*matcher},
		Runtime:  "",
	}
}

// manifestTestNoFeatures returns a ManifestFeatures with every flag false.
func manifestTestNoFeatures() ManifestFeatures {
	return ManifestFeatures{
		RSC:           false,
		ServerActions: false,
		Middleware:    false,
		Proxy:         false,
		ISR:           false,
		ImageOptimize: false,
		I18n:          false,
		PPR:           false,
		After:         false,
	}
}

// manifestTestEmpty returns a zero Manifest with every field explicit.
func manifestTestEmpty() Manifest {
	routes := compilerTestRoutes(nil, nil)

	return Manifest{
		SchemaVersion: "",
		GeneratedAt:   "",
		PrerenderedAt: "",
		AppName:       "",
		BasePath:      "",
		AssetPrefix:   "",
		NextVersion:   "",
		ReactVersion:  "",
		BuildID:       "",
		AssetVersion:  "",
		CacheVersion:  "",
		GitCommit:     "",
		Routes:        buildManifestRoutes(&routes),
		ISR:           buildManifestISR(nil),
		Middleware:    nil,
		Proxy:         nil,
		Images:        nil,
		I18n:          nil,
		ServerActions: nil,
		HasAppRouter:  false,
		OutputMode:    "",
		Features:      manifestTestNoFeatures(),
		PublicFiles:   nil,

		TrailingSlash:             false,
		SkipTrailingSlashRedirect: false,
		PreviewModeID:             "",
	}
}
