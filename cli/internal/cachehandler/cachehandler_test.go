package cachehandler

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// cjsServerJS and esmServerJS are the two shapes of the standalone server.js
// Next 16 writes (next/dist/build/utils.js), trimmed to the lines that matter:
// the require of next must come after the handler line in both.
const cjsServerJS = `const path = require('path')

const dir = path.join(__dirname)
process.chdir(__dirname)
const nextConfig = {"distDir":"./.next"}

process.env.__NEXT_PRIVATE_STANDALONE_CONFIG = JSON.stringify(nextConfig)

require('next')
const { startServer } = require('next/dist/server/lib/start-server')
startServer()
`

const esmServerJS = `performance.mark('next-start');
import path from 'node:path'
import { fileURLToPath } from 'node:url'
import module from 'node:module'
const require = module.createRequire(import.meta.url)
const __dirname = fileURLToPath(new URL('.', import.meta.url))

const dir = path.join(__dirname)
const nextConfig = {"distDir":"./.next"}

process.env.__NEXT_PRIVATE_STANDALONE_CONFIG = JSON.stringify(nextConfig)

require('next')
const { startServer } = require('next/dist/server/lib/start-server')
startServer()
`

// fakeNext stands in for node_modules/next: it prints whether the handler
// was registered on Next's global hook by the time Next is loaded.
const fakeNext = `const h = globalThis[Symbol.for('@next/cache-handlers')];
console.log('FetchCache=' + (h && h.FetchCache ? h.FetchCache.name : 'none'));
`

const fakeStartServer = `module.exports = { startServer() {} };
`

func writeApp(t *testing.T, serverJS, pkgJSON string) string {
	t.Helper()

	dir := t.TempDir()
	files := map[string]string{
		"server.js":                      serverJS,
		"package.json":                   pkgJSON,
		"node_modules/next/package.json": `{"name":"next","main":"index.js"}`,
		"node_modules/next/index.js":     fakeNext,
		"node_modules/next/dist/server/lib/start-server.js": fakeStartServer,
	}

	for name, body := range files {
		path := filepath.Join(dir, name)

		err := os.MkdirAll(filepath.Dir(path), 0o750)
		if err != nil {
			t.Fatal(err)
		}

		err = os.WriteFile(path, []byte(body), 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}

	return dir
}

func readFile(t *testing.T, path string) string {
	t.Helper()

	raw, err := os.ReadFile(path) // #nosec G304 -- a test temp file.
	if err != nil {
		t.Fatal(err)
	}

	return string(raw)
}

func TestWireAddsOneLineBeforeNextAndIsIdempotent(t *testing.T) {
	dir := writeApp(t, cjsServerJS, `{}`)

	for range 3 {
		err := Wire(dir, "shop")
		if err != nil {
			t.Fatal(err)
		}
	}

	got := readFile(t, filepath.Join(dir, "server.js"))
	want := strings.Replace(cjsServerJS, "require('next')\n",
		"require('./nextdeploy-cache-handler.cjs').install({ namespace: \"shop\" }) // nextdeploy:shared-cache\n"+
			"require('next')\n", 1)

	if got != want {
		t.Fatalf("server.js after Wire:\n%s\nwant:\n%s", got, want)
	}

	if !IsWired(dir) {
		t.Fatal("IsWired = false after Wire")
	}

	if readFile(t, filepath.Join(dir, FileName)) != string(Source) {
		t.Fatal("the handler written into the release is not the embedded one")
	}
}

func TestWireRenamesTheNamespace(t *testing.T) {
	dir := writeApp(t, cjsServerJS, `{}`)

	err := Wire(dir, "old")
	if err != nil {
		t.Fatal(err)
	}

	err = Wire(dir, "new")
	if err != nil {
		t.Fatal(err)
	}

	got := readFile(t, filepath.Join(dir, "server.js"))
	if strings.Contains(got, `"old"`) || strings.Count(got, marker) != 1 {
		t.Fatalf("expected exactly one line, for the new namespace:\n%s", got)
	}
}

func TestUnwireRestoresServerJS(t *testing.T) {
	dir := writeApp(t, cjsServerJS, `{}`)

	err := Wire(dir, "shop")
	if err != nil {
		t.Fatal(err)
	}

	err = Unwire(dir)
	if err != nil {
		t.Fatal(err)
	}

	got := readFile(t, filepath.Join(dir, "server.js"))
	if got != cjsServerJS {
		t.Fatalf("server.js after Unwire:\n%s", got)
	}

	_, err = os.Stat(filepath.Join(dir, FileName))
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("handler file still there: %v", err)
	}

	if IsWired(dir) {
		t.Fatal("IsWired = true after Unwire")
	}

	// Unwire on a tree that was never wired changes nothing.
	err = Unwire(dir)
	if err != nil {
		t.Fatal(err)
	}
}

func TestWireKeepsServerJSMode(t *testing.T) {
	dir := writeApp(t, cjsServerJS, `{}`)
	path := filepath.Join(dir, "server.js")

	// #nosec G302 -- the test needs a mode other than the 0600 writeApp used, and an owner who can still write.
	err := os.Chmod(path, 0o640)
	if err != nil {
		t.Fatal(err)
	}

	err = Wire(dir, "shop")
	if err != nil {
		t.Fatal(err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	if info.Mode().Perm() != 0o640 {
		t.Fatalf("mode = %v, want 0640", info.Mode().Perm())
	}
}

func TestWireRefusesAServerJSWithoutTheAnchor(t *testing.T) {
	dir := writeApp(t, "require('./custom-server')\n", `{}`)

	err := Wire(dir, "shop")
	if !errors.Is(err, ErrNoNextAnchor) {
		t.Fatalf("err = %v, want ErrNoNextAnchor", err)
	}

	_, statErr := os.Stat(filepath.Join(dir, FileName))
	if !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("a refused Wire must not leave the handler behind")
	}
}

func TestWireNeedsServerJS(t *testing.T) {
	err := Wire(t.TempDir(), "shop")
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("err = %v, want not-exist", err)
	}

	// Nothing to unwire without a server.js: not an error.
	err = Unwire(t.TempDir())
	if err != nil {
		t.Fatalf("Unwire without server.js = %v, want nil", err)
	}

	// A server.js that cannot be read is.
	dir := t.TempDir()

	err = os.Mkdir(filepath.Join(dir, "server.js"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = Unwire(dir)
	if err == nil {
		t.Fatal("Unwire with an unreadable server.js = nil, want an error")
	}
}

// TestWiredServerRegistersBeforeNextLoads runs the wired server.js in Node,
// both the CommonJS and the ESM ("type": "module") flavor, and checks Next
// sees the handler on its global hook when it loads, and does not without
// NEXTDEPLOY_REDIS_URL.
func TestWiredServerRegistersBeforeNextLoads(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}

	for _, tc := range []struct{ name, serverJS, pkg string }{
		{"commonjs", cjsServerJS, `{"name":"app"}`},
		{"esm", esmServerJS, `{"name":"app","type":"module"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeApp(t, tc.serverJS, tc.pkg)

			wireErr := Wire(dir, "shop")
			if wireErr != nil {
				t.Fatal(wireErr)
			}

			for _, run := range []struct{ env, want string }{
				{RedisURLEnv + "=redis://127.0.0.1:1", "FetchCache=NextDeployCacheHandler"},
				{RedisURLEnv + "=", "FetchCache=none"},
			} {
				cmd := exec.CommandContext(t.Context(), node, "server.js") // #nosec G204 -- node from PATH, fixed args.
				cmd.Dir = dir

				cmd.Env = append(os.Environ(), run.env)

				out, runErr := cmd.CombinedOutput()
				if runErr != nil {
					t.Fatalf("node server.js: %v\n%s", runErr, out)
				}

				if !strings.Contains(string(out), run.want) {
					t.Fatalf("%s: output %q, want %q", run.env, out, run.want)
				}
			}
		})
	}
}

// TestHandlerJS runs the handler's own tests (two handlers over one store,
// and the Redis client over a real socket) so `go test ./...` covers the
// JavaScript too.
func TestHandlerJS(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}

	cmd := exec.CommandContext(t.Context(), node, "--test", "nextdeploy-cache-handler.test.mjs") // #nosec G204 -- fixed args.

	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node --test failed: %v\n%s", err, out)
	}
}

func TestValidateRedisURL(t *testing.T) {
	for _, test := range []struct {
		raw string
		ok  bool
	}{
		{"redis://10.0.0.5:6379", true},
		{"rediss://user:p%40ss@cache.internal:6380/2", true},
		{"redis://[fd00::5]:6379", true},
		{"redis://cache", true},
		{"http://cache:6379", false},
		{"cache:6379", false},
		{"redis://:pw@/0", false},
		{"redis://cache:99999", false},
		{"redis://cache/x", false},
		{"", false},
	} {
		err := ValidateRedisURL(test.raw)
		if (err == nil) != test.ok {
			t.Errorf("ValidateRedisURL(%q) = %v, want ok=%v", test.raw, err, test.ok)
		}

		if err != nil && (!errors.Is(err, ErrRedisURL) || strings.Contains(err.Error(), "pw")) {
			t.Errorf("ValidateRedisURL(%q) error %q: want ErrRedisURL and no password", test.raw, err)
		}
	}
}

func TestSourceIsEmbedded(t *testing.T) {
	if !strings.Contains(string(Source), "Symbol.for('@next/cache-handlers')") {
		t.Fatal("embedded handler does not register on Next's cache-handler hook")
	}
}
