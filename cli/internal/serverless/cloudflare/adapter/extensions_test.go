package adapter

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/shared/config"
	"github.com/aynaash/nextdeploy/shared/nextcore"
)

func buildMinimalNextServerFixture(t *testing.T, dir string) {
	t.Helper()
	writeTestFile(t, filepath.Join(dir, "package.json"), `{"name":"ext-app","dependencies":{"next":"16.4.6","react":"19.2.0"}}`)
	writeTestFile(t, filepath.Join(dir, "node_modules", "next", "package.json"), `{"name":"next","version":"16.4.6"}`)
	writeTestFile(t, filepath.Join(dir, "node_modules", "next", "dist", "server", "next-server.js"), `
class NextNodeServer {
  constructor(opts) { this.opts = opts; }
  getRequestHandler() {
    return async (req, res) => {
      let body = "";
      for await (const chunk of req) body += chunk.toString();
      if (req.url === "/api/cron") {
        res.statusCode = 200;
        res.setHeader("content-type", "application/json");
        res.end(JSON.stringify({ ok: true, cron: req.headers["x-cron-trigger"] }));
        return;
      }
      if (req.url === "/api/queue/jobs") {
        const parsed = JSON.parse(body || "{}");
        res.statusCode = 200;
        res.setHeader("content-type", "application/json");
        res.end(JSON.stringify({ ack: ["m1"], retry: [{ id: "m2", delaySeconds: 30 }] }));
        return;
      }
      if (req.url === "/api/queue/fail") {
        res.statusCode = 500;
        res.end("boom");
        return;
      }
      res.statusCode = 200;
      res.end("ok:" + req.url);
    };
  }
}
module.exports = NextNodeServer;
module.exports.default = NextNodeServer;
`)
	writeTestFile(t, filepath.Join(dir, "node_modules", "react", "package.json"), `{"name":"react","version":"19.2.0"}`)
	writeTestFile(t, filepath.Join(dir, "node_modules", "react", "index.js"), `module.exports = {};`)
	writeTestFile(t, filepath.Join(dir, ".next", "BUILD_ID"), "ext-build")
	writeTestFile(t, filepath.Join(dir, ".next", "required-server-files.json"), `{"config":{"output":"standalone"}}`)
	writeTestFile(t, filepath.Join(dir, ".next", "routes-manifest.json"), `{"version":3,"basePath":"","staticRoutes":[],"dynamicRoutes":[]}`)
	writeTestFile(t, filepath.Join(dir, ".next", "server", "app-paths-manifest.json"), `{"/page":"app/page.js"}`)
	writeTestFile(t, filepath.Join(dir, ".next", "server", "chunks", "[turbopack]_runtime.js"), `module.exports = {};`)
	writeTestFile(t, filepath.Join(dir, ".next", "server", "app", "page.js"), `module.exports = {};`)
}

func TestBuildWorkerBundle_ExtensionsExportAndTriggerSemantics(t *testing.T) {
	root := t.TempDir()
	standaloneDir := filepath.Join(root, ".next", "standalone")
	buildMinimalNextServerFixture(t, standaloneDir)
	writeTestFile(t, filepath.Join(root, "package.json"), `{"name":"ext-app"}`)
	writeTestFile(t, filepath.Join(root, "cf-worker", "index.ts"), `
export class CourseAuthoringDO {
  fetch() { return new Response("do-ok"); }
}
export class IngestWorkflow {
  run() { return "wf-ok"; }
}
`)

	cfg := &config.NextDeployConfig{
		App: config.AppConfig{Name: "ext-app"},
		Serverless: &config.ServerlessConfig{
			Provider: "cloudflare",
			Cloudflare: &config.CloudflareConfig{
				Extensions: []string{"cf-worker/index.ts"},
				Protection: &config.CFProtection{
					Enabled: true,
					Allow:   []string{"2001:db8::/32"},
				},
				Bindings: &config.CFBindings{
					DurableObjects: []config.CFDOBinding{
						{Name: "COURSE_DO", ClassName: "CourseAuthoringDO"},
					},
					Workflows: []config.CFWorkflowBinding{
						{Name: "ingest-wf", Binding: "INGEST_WF", ClassName: "IngestWorkflow"},
					},
				},
			},
		},
	}

	workerOut, err := BuildWorkerBundle(context.Background(), standaloneDir, &nextcore.NextCorePayload{AppName: "ext-app"}, cfg, nil)
	if err != nil {
		t.Fatalf("BuildWorkerBundle with extensions failed: %v", err)
	}

	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not on PATH")
	}

	script := `
import { pathToFileURL } from "node:url";
const mod = await import(pathToFileURL(process.argv[1]).href);
if (typeof mod.CourseAuthoringDO !== "function") throw new Error("CourseAuthoringDO export missing");
if (typeof mod.IngestWorkflow !== "function") throw new Error("IngestWorkflow export missing");
const w = mod.default;

// 1. External fetch to /api/cron or /api/queue/* must be rejected with 403.
const spoofCron = await w.fetch(new Request("https://example.com/api/cron", { method: "POST", headers: { "cf-connecting-ip": "2001:db8::1" } }), {}, {});
if (spoofCron.status !== 403) throw new Error("expected 403 for external /api/cron, got " + spoofCron.status);
const spoofQ = await w.fetch(new Request("https://example.com/api/queue/jobs", { method: "POST", headers: { "cf-connecting-ip": "2001:db8::1" } }), {}, {});
if (spoofQ.status !== 403) throw new Error("expected 403 for external /api/queue/jobs, got " + spoofQ.status);

// 2. IPv6 CIDR allowlist works for allowed vs blocked addresses.
const okV6 = await w.fetch(new Request("https://example.com/hello", { headers: { "cf-connecting-ip": "2001:0db8:0000::42" } }), {}, {});
if (okV6.status !== 200) throw new Error("expected 200 for allowed IPv6, got " + okV6.status);
const deniedV6 = await w.fetch(new Request("https://example.com/hello", { headers: { "cf-connecting-ip": "2001:db9::1" } }), {}, {});
if (deniedV6.status !== 403) throw new Error("expected 403 for denied IPv6, got " + deniedV6.status);

// 3. Internal scheduled() bypasses IP allowlist and awaits completion.
await w.scheduled({ cron: "*/5 * * * *", scheduledTime: Date.now() }, {}, {});

// 4. Internal queue() bypasses IP allowlist and applies granular ack/retry.
let m1Ack = false, m2RetryDelay = 0;
await w.queue({
  queue: "jobs",
  messages: [
    { id: "m1", timestamp: new Date(), attempts: 1, body: "a", ack() { m1Ack = true; }, retry() {} },
    { id: "m2", timestamp: new Date(), attempts: 2, body: "b", ack() {}, retry(o) { m2RetryDelay = o?.delaySeconds || -1; } },
  ],
  ackAll() { throw new Error("ackAll should not be called for granular response"); },
  retryAll() { throw new Error("retryAll should not be called on 200"); },
}, {}, {});
if (!m1Ack || m2RetryDelay !== 30) throw new Error("granular ack/retry mismatch: m1Ack=" + m1Ack + " delay=" + m2RetryDelay);

// 5. Failing queue() calls retryAll() and throws so CF retries/DLQ triggers.
let retriedAll = false, threw = false;
try {
  await w.queue({
    queue: "fail",
    messages: [],
    ackAll() {},
    retryAll() { retriedAll = true; },
  }, {}, {});
} catch {
  threw = true;
}
if (!retriedAll || !threw) throw new Error("expected retryAll + throw on 500 queue handler");
console.log("PHASE2_OK");
`
	cmd := exec.Command(nodeBin, "--input-type=module", "-e", script, workerOut)

	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node verification failed: %v\n%s", err, out)
	}

	if !strings.Contains(string(out), "PHASE2_OK") {
		t.Fatalf("unexpected output: %s", out)
	}
}

func TestBuildWorkerBundle_MissingExtensionClassFailsFast(t *testing.T) {
	dir := t.TempDir()
	buildMinimalNextServerFixture(t, dir)

	cfg := &config.NextDeployConfig{
		App: config.AppConfig{Name: "missing-do"},
		Serverless: &config.ServerlessConfig{
			Provider: "cloudflare",
			Cloudflare: &config.CloudflareConfig{
				Bindings: &config.CFBindings{
					DurableObjects: []config.CFDOBinding{
						{Name: "MISSING", ClassName: "MissingDurableObject"},
					},
				},
			},
		},
	}

	_, err := BuildWorkerBundle(context.Background(), dir, &nextcore.NextCorePayload{AppName: "missing-do"}, cfg, nil)
	if err == nil || !strings.Contains(err.Error(), "MissingDurableObject") || !strings.Contains(err.Error(), "extensions") {
		t.Fatalf("expected missing DO class export error pointing to extensions, got %v", err)
	}
}

func TestBuildWorkerBundle_GzipSizeGateFailsFast(t *testing.T) {
	dir := t.TempDir()
	buildMinimalNextServerFixture(t, dir)

	cfg := &config.NextDeployConfig{
		App: config.AppConfig{Name: "size-gate"},
		Serverless: &config.ServerlessConfig{
			Provider: "cloudflare",
			Cloudflare: &config.CloudflareConfig{
				Bundle: &config.CFBundleConfig{
					MaxGzipMB: 0.0001, // ~100 bytes — guaranteed to trigger.
				},
			},
		},
	}

	_, err := BuildWorkerBundle(context.Background(), dir, &nextcore.NextCorePayload{AppName: "size-gate"}, cfg, nil)
	if err == nil || !strings.Contains(err.Error(), "exceeds limit") {
		t.Fatalf("expected gzip size gate error, got %v", err)
	}
}
