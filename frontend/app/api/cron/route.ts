// Cron trigger target. NextDeploy's Worker `scheduled()` handler POSTs here
// with { cron, scheduledTime } and an internal token; external requests to
// /api/cron are rejected with 403 by the Worker. A non-2xx response marks the
// cron run as failed in Cloudflare.

import { binding } from "@/lib/lab/env";

export const dynamic = "force-dynamic";

const JOB_RETENTION_MS = 7 * 24 * 60 * 60 * 1000;

export async function POST(request: Request) {
  if (!request.headers.get("x-nextdeploy-internal")) {
    return new Response("Forbidden", { status: 403 });
  }

  const { cron } = (await request.json().catch(() => ({}))) as { cron?: string };
  const now = Date.now();
  const db = binding("DB");

  const pruned = await db
    .prepare("DELETE FROM lab_jobs WHERE status != 'queued' AND created_at < ?")
    .bind(now - JOB_RETENTION_MS)
    .run();
  const jobsPruned = Number(pruned.meta?.changes ?? 0);

  await db
    .prepare("INSERT INTO lab_cron_runs (cron, ran_at, jobs_pruned) VALUES (?, ?, ?)")
    .bind(cron ?? null, now, jobsPruned)
    .run();
  // Keep only the latest 200 run records.
  await db
    .prepare("DELETE FROM lab_cron_runs WHERE id NOT IN (SELECT id FROM lab_cron_runs ORDER BY id DESC LIMIT 200)")
    .run();

  return Response.json({ ok: true, cron, jobsPruned });
}
