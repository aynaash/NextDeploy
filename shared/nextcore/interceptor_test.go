package nextcore

import (
	"os"
	"path/filepath"
	"testing"
)

// writeInterceptorTestFile creates path (and its parent directories) with
// the given contents, failing the test on any error.
func writeInterceptorTestFile(t *testing.T, path, contents string) {
	t.Helper()

	err := os.MkdirAll(filepath.Dir(path), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(path, []byte(contents), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

func TestParseMiddlewareAndProxy_SupportsSrcDirectory(t *testing.T) {
	t.Run("src/middleware.ts", func(t *testing.T) {
		dir := t.TempDir()

		middlewarePath := filepath.Join(dir, "src", "middleware.ts")
		writeInterceptorTestFile(t, middlewarePath, `export const config = { matcher: ['/dashboard/:path*'] };`)

		middleware, err := ParseMiddleware(dir)
		if err != nil {
			t.Fatalf("ParseMiddleware: %v", err)
		}

		if middleware == nil || middleware.Path != middlewarePath {
			t.Fatalf("expected middleware at %s, got %+v", middlewarePath, middleware)
		}

		if len(middleware.Matchers) != 1 || middleware.Matchers[0].Pathname != "/dashboard/:path*" {
			t.Errorf("unexpected matchers: %+v", middleware.Matchers)
		}
	})

	t.Run("src/proxy.ts", func(t *testing.T) {
		dir := t.TempDir()

		proxyPath := filepath.Join(dir, "src", "proxy.ts")
		writeInterceptorTestFile(t, proxyPath, `export const config = { matcher: ['/app/:path*'] };`)

		proxy, err := ParseProxy(dir)
		if err != nil {
			t.Fatalf("ParseProxy: %v", err)
		}

		if proxy == nil || proxy.Path != proxyPath {
			t.Fatalf("expected proxy at %s, got %+v", proxyPath, proxy)
		}
		// ParseMiddleware also falls back to src/proxy.ts when no middleware exists.
		middleware, err := ParseMiddleware(dir)
		if err != nil {
			t.Fatalf("ParseMiddleware fallback: %v", err)
		}

		if middleware == nil || middleware.Path != proxyPath {
			t.Fatalf("expected ParseMiddleware fallback to %s, got %+v", proxyPath, middleware)
		}
	})

	t.Run("root takes precedence over src", func(t *testing.T) {
		dir := t.TempDir()
		rootProxyPath := filepath.Join(dir, "proxy.ts")
		srcProxyPath := filepath.Join(dir, "src", "proxy.ts")

		writeInterceptorTestFile(t, rootProxyPath, `export default function proxy() {}`)
		writeInterceptorTestFile(t, srcProxyPath, `export default function proxy() {}`)

		proxy, err := ParseProxy(dir)
		if err != nil {
			t.Fatalf("ParseProxy: %v", err)
		}

		if proxy == nil || proxy.Path != rootProxyPath {
			t.Fatalf("expected root proxy %s to take precedence, got %+v", rootProxyPath, proxy)
		}
	})
}
