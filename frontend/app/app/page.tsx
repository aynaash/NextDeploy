import Link from "next/link";
import LabPageHeader from "@/components/lab/page-header";
import { binding, errorMessage, hasBinding, secret, type LabBindings } from "@/lib/lab/env";
import { requireUser } from "@/lib/lab/session";
import { card, formatTime } from "@/lib/lab/ui";

export const dynamic = "force-dynamic";
export const metadata = { title: "Overview" };

type Check = { name: string; kind: string; ok: boolean; detail: string };

async function probe<T>(fn: () => Promise<T>): Promise<{ ok: true; value: T } | { ok: false; error: string }> {
  try {
    return { ok: true, value: await fn() };
  } catch (err) {
    return { ok: false, error: errorMessage(err) };
  }
}

export default async function LabOverview() {
  const user = await requireUser("/app");

  // D1: live round trip + per-user counts in one batch.
  const d1 = await probe(async () => {
    const db = binding("DB");
    const [notes, files, jobs, cron] = await db.batch([
      db.prepare("SELECT COUNT(*) AS n FROM lab_notes WHERE user_id = ?").bind(user.sub),
      db.prepare("SELECT COUNT(*) AS n FROM lab_files WHERE user_id = ?").bind(user.sub),
      db.prepare("SELECT COUNT(*) AS n FROM lab_jobs WHERE user_id = ?").bind(user.sub),
      db.prepare("SELECT ran_at FROM lab_cron_runs ORDER BY id DESC LIMIT 1"),
    ]);
    const count = (r: { results: unknown[] }) => (r.results[0] as { n: number } | undefined)?.n ?? 0;
    return {
      notes: count(notes),
      files: count(files),
      jobs: count(jobs),
      lastCron: (cron.results[0] as { ran_at: number } | undefined)?.ran_at ?? null,
    };
  });

  // KV: per-user visit counter (read-modify-write; KV is eventually consistent).
  const kv = await probe(async () => {
    const store = binding("LAB_KV");
    const key = `visits:${user.sub}`;
    const visits = Number((await store.get(key)) ?? "0") + 1;
    await store.put(key, String(visits));
    return visits;
  });

  const bindingRow = (name: keyof LabBindings, kind: string, detail: string): Check => ({
    name,
    kind,
    ok: hasBinding(name),
    detail: hasBinding(name) ? detail : "not bound",
  });

  const checks: Check[] = [
    { name: "DB", kind: "D1", ok: d1.ok, detail: d1.ok ? "query round trip OK" : d1.error },
    { name: "LAB_KV", kind: "KV", ok: kv.ok, detail: kv.ok ? "read + write OK" : kv.error },
    bindingRow("UPLOADS", "R2", "bucket bound"),
    bindingRow("AI", "Workers AI", "binding present"),
    bindingRow("JOBS", "Queue producer", "binding present"),
    {
      name: "AUTH_SECRET",
      kind: "Secret",
      ok: Boolean(secret("AUTH_SECRET")),
      detail: secret("AUTH_SECRET") ? "set" : "missing",
    },
    {
      name: "LAB_INVITE_CODE",
      kind: "Secret",
      ok: Boolean(secret("LAB_INVITE_CODE")),
      detail: secret("LAB_INVITE_CODE") ? "set (sign-up enabled)" : "missing (sign-up disabled)",
    },
  ];

  const stats = d1.ok ? d1.value : null;
  const tiles = [
    { label: "Notes", value: stats?.notes ?? "-", href: "/app/notes" },
    { label: "Files", value: stats?.files ?? "-", href: "/app/files" },
    { label: "Jobs", value: stats?.jobs ?? "-", href: "/app/jobs" },
    { label: "Your visits (KV)", value: kv.ok ? kv.value : "-", href: "/app" },
  ];

  return (
    <>
      <LabPageHeader tag="/app · guarded by edge HMAC cookie" title={`Signed in as ${user.email}`}>
        This lab runs entirely on Cloudflare via NextDeploy: D1, R2, KV, Workers AI, Queues and a
        cron trigger, called from server components, server actions and route handlers.
      </LabPageHeader>

      <div className="grid grid-cols-2 lg:grid-cols-4 gap-3 mb-8">
        {tiles.map((t) => (
          <Link key={t.label} href={t.href} className={`${card} hover:border-surface-600 transition-colors`}>
            <div className="text-[11px] font-mono uppercase tracking-wider text-surface-400">{t.label}</div>
            <div className="mt-1 text-2xl font-bold text-white tabular-nums">{t.value}</div>
          </Link>
        ))}
      </div>

      <section className={card}>
        <div className="flex items-baseline justify-between mb-4">
          <h2 className="text-sm font-semibold text-white">Bindings and secrets</h2>
          <span className="text-[11px] font-mono text-surface-400">
            last cron run: {formatTime(stats?.lastCron)}
          </span>
        </div>
        <table className="w-full text-xs">
          <tbody className="divide-y divide-surface-800">
            {checks.map((c) => (
              <tr key={c.name}>
                <td className="py-2 pr-3 w-6">
                  <span
                    aria-label={c.ok ? "ok" : "failing"}
                    className={`inline-block w-2 h-2 rounded-full ${c.ok ? "bg-emerald-400" : "bg-rose-400"}`}
                  />
                </td>
                <td className="py-2 pr-3 font-mono text-white">{c.name}</td>
                <td className="py-2 pr-3 text-surface-400">{c.kind}</td>
                <td className={`py-2 font-mono break-all ${c.ok ? "text-surface-300" : "text-rose-300"}`}>
                  {c.detail}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </section>
    </>
  );
}
