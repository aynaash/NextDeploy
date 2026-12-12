// @ts-check
// Reference side of the differential test: loaded with
//   NODE_OPTIONS="--import <this file>" next start
// it puts local stand-ins for the Cloudflare bindings on
// globalThis.__nextdeployEnv (the same slot NextDeploy's Worker runtime and
// `nextdeploy dev` fill), so the app's D1/R2/KV/AI/Queue code runs under
// plain Next. Never imported by the app, so never in its bundle.
//
// Environment:
//   DIFF_D1_PATH         SQLite file for the DB binding (created if missing)
//   DIFF_MIGRATIONS_DIR  *.sql applied in filename order on start
//   DIFF_SEED_SQL        optional SQL file applied after the migrations
//   DIFF_SELF_URL        this server's base URL, for queue delivery
import { readFileSync, readdirSync } from "node:fs";
import path from "node:path";
import { DatabaseSync } from "node:sqlite";
import { createAI, createD1, createKV, createQueue, createR2, splitSql } from "./bindings.mjs";

const g = /** @type {Record<string, unknown>} */ (/** @type {unknown} */ (globalThis));

if (!g["__nextdeployEnv"]) {
  const dbPath = process.env["DIFF_D1_PATH"] ?? ":memory:";
  const db = new DatabaseSync(dbPath);
  db.exec("PRAGMA foreign_keys = ON");

  /** @type {import("./bindings.mjs").SqlExec} */
  const exec = async (sql, params) => {
    const stmt = db.prepare(sql);
    const args = /** @type {import("node:sqlite").SQLInputValue[]} */ (params);
    const columns = stmt.columns().map((c) => c.name);
    if (columns.length > 0) {
      const rows = /** @type {Record<string, unknown>[]} */ (stmt.all(...args));
      return { rows: rows.map((r) => ({ ...r })), columns, changes: 0, lastRowId: 0 };
    }
    const out = stmt.run(...args);
    return { rows: [], columns, changes: Number(out.changes), lastRowId: Number(out.lastInsertRowid) };
  };

  const migrations = process.env["DIFF_MIGRATIONS_DIR"];
  if (migrations) {
    for (const f of readdirSync(migrations).filter((n) => n.endsWith(".sql")).sort()) {
      for (const s of splitSql(readFileSync(path.join(migrations, f), "utf8"))) db.exec(s);
    }
  }
  const seed = process.env["DIFF_SEED_SQL"];
  if (seed) for (const s of splitSql(readFileSync(seed, "utf8"))) db.exec(s);

  const selfURL = process.env["DIFF_SELF_URL"] ?? "http://127.0.0.1:3000";
  /** @type {import("./bindings.mjs").QueueDeliver} */
  const deliver = async (queue, messages) => {
    // What NextDeploy's Worker queue() handler does: POST the batch to the
    // app's consumer route with the internal header.
    const res = await fetch(`${selfURL}/api/queue/${encodeURIComponent(queue)}`, {
      method: "POST",
      headers: { "content-type": "application/json", "x-nextdeploy-internal": "reference" },
      body: JSON.stringify({ queue, messages: messages.map((m) => ({ ...m, timestamp: m.timestamp.toISOString() })) }),
    });
    if (!res.ok) throw new Error(`consumer answered ${String(res.status)}`);
    return /** @type {{ ack: string[], retry: Array<{ id: string, delaySeconds?: number }> }} */ (await res.json());
  };

  g["__nextdeployEnv"] = {
    ...process.env,
    DB: createD1(exec),
    ASSETS: createR2(),
    UPLOADS: createR2(),
    AI: createAI(),
    RATE_LIMIT: createKV(),
    LAB_KV: createKV(),
    JOBS: createQueue("nextdeploy-frontend-jobs", deliver),
  };
}
