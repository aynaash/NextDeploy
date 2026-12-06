package adapter

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/shared"
	"github.com/aynaash/nextdeploy/shared/config"
	"github.com/aynaash/nextdeploy/shared/nextcore"
)

// TestWorkerCompatibilityLab runs an end-to-end compatibility matrix against a
// compiled NextServer/Turbopack worker.mjs executed in Node ESM, exercising:
//  1. SSR HTML + multi-Set-Cookie + custom headers + 307 redirects
//  2. Streaming progressive responses via http_bridge
//  3. Next.js 16 RSC segment prefetches (/_tree) served via CloudflareCacheHandler + R2 + VFS .meta
//  4. ISR cache persistence + revalidateTag invalidation
//  5. Edge protection guard interception (public vs protected routes)
//  6. Static & dynamic Node built-in parity (node:process, node:url, node:stream/promises, timers/promises, VFS fs)
//  7. Percent-encoded file:// URL dynamic chunk loading ([...slug])
func TestWorkerCompatibilityLab(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not on PATH; skipping Worker Compatibility Lab execution")
	}

	dir := t.TempDir()

	writeTestFile(t, filepath.Join(dir, "package.json"), `{
		"name": "worker-compat-lab",
		"dependencies": {"next":"16.4.6","react":"19.2.0"}
	}`)
	writeTestFile(t, filepath.Join(dir, ".next", "BUILD_ID"), `compat-lab-v1`)
	writeTestFile(t, filepath.Join(dir, ".next", "routes-manifest.json"), `{"version":3,"basePath":""}`)
	writeTestFile(t, filepath.Join(dir, ".next", "required-server-files.json"), `{"config":{"poweredByHeader":false}}`)
	writeTestFile(t, filepath.Join(dir, ".next", "server", "app", "docs", "intro.meta"), `{
		"segmentPaths": ["/_tree", "/docs/__PAGE__"],
		"headers": {"x-next-meta": "from-vfs"}
	}`)

	// Turbopack runtime with dynamic externalRequire + chunk loading.
	writeTestFile(t, filepath.Join(dir, ".next", "server", "chunks", "ssr", "[turbopack]_runtime.js"), `
exports.externalRequire = function(id) {
  return require(id);
};
exports.loadChunk = function(p) {
  return require(p);
};
`)

	// Dynamic catch-all route module exercising static + dynamic node:* requires.
	writeTestFile(t, filepath.Join(dir, ".next", "server", "app", "docs", "[...slug]", "page.js"), `
const rt = require("../../../chunks/ssr/[turbopack]_runtime.js");
const staticProc = require("node:process");
const staticURL = require("node:url");
exports.render = async function(slug) {
  const sp = rt.externalRequire("node:stream/promises");
  const tp = rt.externalRequire("timers/promises");
  const fsSync = rt.externalRequire("node:fs");
  const buildId = fsSync.readFileSync(".next/BUILD_ID", "utf8").trim();
  const procOk = typeof (staticProc.cwd || staticProc.default?.cwd) === "function";
  const urlOk = typeof (staticURL.URL || staticURL.default?.URL) === "function";
  return {
    slug,
    buildId,
    procOk,
    urlOk,
    hasPipeline: typeof sp?.pipeline === "function",
    hasTimersPromises: typeof tp?.setTimeout === "function",
  };
};
`)

	// Synthetic NextNodeServer implementing SSR, cookies, redirects, streaming,
	// RSC segment prefetch via the registered CloudflareCacheHandler, and dynamic
	// file:// URL chunk loading.
	writeTestFile(t, filepath.Join(dir, "node_modules", "next", "dist", "server", "require.js"), `
exports.loadMod = function(spec) { return require(spec); };
`)
	writeTestFile(t, filepath.Join(dir, "node_modules", "next", "dist", "server", "next-server.js"), `
const { loadMod } = require("./require.js");
class NextNodeServer {
  async prepare() {}
  getRequestHandler() {
    const CacheHandler = globalThis[Symbol.for("@next/cache-handlers")]?.FetchCache;
    const cache = CacheHandler ? new CacheHandler() : null;
    return async (req, res) => {
      const u = new URL(req.url, "https://lab.example.com");

      // 1. SSR + multi Set-Cookie + custom header
      if (u.pathname === "/ssr-cookies") {
        res.statusCode = 200;
        res.setHeader("content-type", "text/html; charset=utf-8");
        res.setHeader("x-lab-cookie-in", req.headers.cookie || "");
        res.appendHeader("set-cookie", "a=1; Path=/; HttpOnly");
        res.appendHeader("set-cookie", "b=2; Path=/; Secure");
        res.end("<h1>SSR OK</h1>");
        return;
      }

      // 2. Redirect
      if (u.pathname === "/old-path") {
        res.writeHead(307, { location: "/new-path" });
        res.end();
        return;
      }

      // 3. Progressive streaming
      if (u.pathname === "/stream") {
        res.writeHead(200, { "content-type": "text/plain; charset=utf-8" });
        res.write("chunk-1:");
        await new Promise((r) => setTimeout(r, 5));
        res.write("chunk-2:");
        res.end("done");
        return;
      }

      // 4. RSC segment prefetch backed by CloudflareCacheHandler + VFS .meta + R2
      if (u.pathname === "/docs/intro" && req.headers["rsc"] === "1") {
        const segKey = req.headers["next-router-segment-prefetch"];
        const hit = cache ? await cache.get("/docs/intro", { kind: "APP_PAGE" }) : null;
        const segBuf = hit?.value?.segmentData?.get(segKey);
        if (!segBuf) {
          res.writeHead(404, { "content-type": "text/plain" });
          res.end("missing segment");
          return;
        }
        res.writeHead(200, {
          "content-type": "text/x-component",
          "x-meta-header": hit.value.headers["x-next-meta"] || "",
        });
        res.end(segBuf);
        return;
      }

      // 5. ISR cache set / get / revalidateTag
      if (u.pathname === "/isr-set") {
        await cache.set("/isr-item", { kind: "APP_PAGE", html: "v=" + u.searchParams.get("v") }, { tags: ["posts"] });
        res.writeHead(200, { "content-type": "application/json" });
        res.end(JSON.stringify({ ok: true }));
        return;
      }
      if (u.pathname === "/isr-get") {
        const hit = await cache.get("/isr-item", { kind: "APP_PAGE" });
        res.writeHead(200, { "content-type": "application/json" });
        res.end(JSON.stringify({ hit: hit?.value?.html || null }));
        return;
      }
      if (u.pathname === "/isr-revalidate") {
        await cache.revalidateTag("posts");
        res.writeHead(200, { "content-type": "application/json" });
        res.end(JSON.stringify({ revalidated: true }));
        return;
      }

      // 6. Dynamic catch-all loaded via percent-encoded file:// URL + node:* parity
      if (u.pathname === "/lab-builtins") {
        const page = loadMod("file:///.next/server/app/docs/%5B...slug%5D/page.js?v=1");
        const data = await page.render("concepts/metadata");
        res.writeHead(200, { "content-type": "application/json" });
        res.end(JSON.stringify(data));
        return;
      }

      res.writeHead(404, { "content-type": "text/plain" });
      res.end("not found");
    };
  }
}
module.exports = NextNodeServer;
`)

	meta := &nextcore.NextCorePayload{
		AppName:    "worker-compat-lab",
		DistDir:    ".next",
		OutputMode: nextcore.OutputModeStandalone,
		NextBuildMetadata: nextcore.NextBuildMetadata{
			BuildID:      "compat-lab-v1",
			HasAppRouter: true,
		},
	}
	cfg := &config.NextDeployConfig{
		Serverless: &config.ServerlessConfig{
			Provider: "cloudflare",
			Cloudflare: &config.CloudflareConfig{
				CompatibilityDate:  "2026-05-01",
				CompatibilityFlags: []string{"nodejs_compat"},
				Protection: &config.CFProtection{
					Enabled:     true,
					PublicPaths: []string{"/ssr-cookies", "/old-path", "/stream", "/docs/*", "/isr-*", "/lab-builtins", "/login"},
					Auth: &config.CFAuth{
						SecretEnv:      "AUTH_SECRET",
						ProtectedPaths: []string{"/admin/*"},
						LoginPath:      "/login",
					},
				},
			},
		},
	}

	log := shared.PackageLogger("compat-lab", "LAB")

	workerOut, err := BuildWorkerBundle(context.Background(), dir, meta, cfg, log)
	if err != nil {
		t.Fatalf("BuildWorkerBundle: %v", err)
	}

	script := `
import worker from "` + filepath.ToSlash(workerOut) + `";
import assert from "node:assert/strict";

const r2 = new Map();
const kv = new Map();
const env = {
  AUTH_SECRET: "super-secret-lab-key",
  ASSETS: {
    get: async (k) => {
      if (!r2.has(k)) return null;
      const body = r2.get(k);
      return {
        body,
        text: async () => body,
        json: async () => JSON.parse(body),
        arrayBuffer: async () => Buffer.from(body, "utf8"),
      };
    },
    put: async (k, v) => { r2.set(k, String(v)); },
  },
  NEXTCOMPILE_CACHE: {
    get: async (k) => kv.get(k) ?? null,
    put: async (k, v) => { kv.set(k, String(v)); },
  },
};

const pending = [];
const ctx = { waitUntil: (p) => pending.push(p) };
const flush = async () => { await Promise.all(pending.splice(0)); };

// Seed build-time prerendered release assets for /docs/intro (with Next.js 16 segment).
const manifestMod = await import("` + filepath.ToSlash(filepath.Join(filepath.Dir(workerOut), "_nextdeploy", "manifest.json")) + `", { with: { type: "json" } });
const assetVer = manifestMod.default.assetVersion;
const rel = (p) => assetVer ? ("_nextdeploy/releases/" + assetVer + "/" + p) : p;
r2.set(rel("docs/intro.html"), "<h1>Intro HTML</h1>");
r2.set(rel("docs/intro.rsc"), "0:[\"$\",\"h1\",null,{\"children\":\"Intro\"}]\n");
r2.set(rel("docs/intro.segments/_tree.segment.rsc"), "tree-segment-ok");

// 1. SSR + Cookies + Headers
{
  const res = await worker.fetch(new Request("https://lab.example.com/ssr-cookies", {
    headers: { cookie: "session=xyz" },
  }), env, ctx);
  assert.equal(res.status, 200);
  assert.equal(res.headers.get("x-lab-cookie-in"), "session=xyz");
  const cookies = res.headers.getSetCookie();
  assert.equal(cookies.length, 2);
  assert.ok(cookies.includes("a=1; Path=/; HttpOnly"));
  assert.ok(cookies.includes("b=2; Path=/; Secure"));
  assert.equal(await res.text(), "<h1>SSR OK</h1>");
}

// 2. Redirect
{
  const res = await worker.fetch(new Request("https://lab.example.com/old-path"), env, ctx);
  assert.equal(res.status, 307);
  assert.equal(res.headers.get("location"), "/new-path");
}

// 3. Streaming response
{
  const res = await worker.fetch(new Request("https://lab.example.com/stream"), env, ctx);
  assert.equal(res.status, 200);
  assert.equal(await res.text(), "chunk-1:chunk-2:done");
}

// 4. Next.js 16 RSC segment prefetch (/_tree)
{
  const res = await worker.fetch(new Request("https://lab.example.com/docs/intro?_rsc=abc", {
    headers: {
      "rsc": "1",
      "next-router-prefetch": "1",
      "next-router-segment-prefetch": "/_tree",
    },
  }), env, ctx);
  assert.equal(res.status, 200);
  assert.equal(res.headers.get("content-type"), "text/x-component");
  assert.equal(res.headers.get("x-meta-header"), "from-vfs");
  assert.equal(await res.text(), "tree-segment-ok");
}

// 5. ISR cache set -> hit -> revalidateTag -> miss
{
  const setRes = await worker.fetch(new Request("https://lab.example.com/isr-set?v=1"), env, ctx);
  assert.equal(setRes.status, 200);
  await flush();

  const hitRes = await worker.fetch(new Request("https://lab.example.com/isr-get"), env, ctx);
  assert.deepEqual(await hitRes.json(), { hit: "v=1" });

  await new Promise((r) => setTimeout(r, 5));
  const revRes = await worker.fetch(new Request("https://lab.example.com/isr-revalidate"), env, ctx);
  assert.equal(revRes.status, 200);
  await flush();

  const missRes = await worker.fetch(new Request("https://lab.example.com/isr-get"), env, ctx);
  assert.deepEqual(await missRes.json(), { hit: null });
}

// 6. Edge protection guard blocks unauthenticated /admin/* (401 for API, 302 redirect for browser HTML)
{
  const apiRes = await worker.fetch(new Request("https://lab.example.com/admin/dashboard"), env, ctx);
  assert.equal(apiRes.status, 401);

  const htmlRes = await worker.fetch(new Request("https://lab.example.com/admin/dashboard", {
    headers: { accept: "text/html" },
  }), env, ctx);
  assert.equal(htmlRes.status, 302);
  assert.ok((htmlRes.headers.get("location") || "").includes("/login"));
}

// 7. Dynamic file:// URL chunk loading + static/dynamic node:* built-in parity
{
  const res = await worker.fetch(new Request("https://lab.example.com/lab-builtins"), env, ctx);
  assert.equal(res.status, 200);
  const body = await res.json();
  assert.deepEqual(body, {
    slug: "concepts/metadata",
    buildId: "compat-lab-v1",
    procOk: true,
    urlOk: true,
    hasPipeline: true,
    hasTimersPromises: true,
  });
}

console.log("COMPAT_LAB_ALL_7_SCENARIOS_PASSED");
`

	cmd := exec.CommandContext(t.Context(), nodeBin, "--input-type=module", "-e", script) // #nosec G204

	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Worker Compatibility Lab failed: %v\noutput:\n%s", err, string(out))
	}

	if !strings.Contains(string(out), "COMPAT_LAB_ALL_7_SCENARIOS_PASSED") {
		t.Fatalf("unexpected lab output:\n%s", string(out))
	}
}
