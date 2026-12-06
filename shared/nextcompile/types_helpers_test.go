package nextcompile

import "testing"

// nopLogger must satisfy Logger and silently accept every call.
func TestNopLoggerDiscards(_ *testing.T) {
	var logger Logger = nopLogger{}

	logger.Info("info %d", 1)
	logger.Warn("warn %s", "x")
	logger.Debug("debug")
}

func TestRoutePathFromCompiled_MoreShapes(t *testing.T) {
	cases := map[string]string{
		"server/proxy.mjs":             "/_proxy",
		"server/middleware.mjs":        "/_middleware",
		"server/pages/blog/index.js":   "/blog",
		"server/app/blog/loading.js":   "/blog/_loading",
		"server/chunks/webpack-123.js": "",
	}
	for in, want := range cases {
		if got := routePathFromCompiled(in); got != want {
			t.Errorf("routePathFromCompiled(%q) = %q, want %q", in, got, want)
		}
	}
}
