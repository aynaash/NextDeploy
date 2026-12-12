import type { Metadata } from "next";
import Link from "next/link";
import { binding } from "@/lib/lab/env";
import { card, formatTime } from "@/lib/lab/ui";
import { requireDashboardUser } from "@/lib/dashboard/session";
import { CHECKS_PER_DAY, CHECKS_PER_MINUTE, usageFor } from "@/lib/dashboard/limits";
import Checker, { VerdictBadge } from "./checker";
import SignOutButton from "./sign-out-button";

export const metadata: Metadata = {
  title: "Test dashboard",
  robots: { index: false, follow: false },
};

export const dynamic = "force-dynamic";

interface CheckRow {
  id: string;
  question: string;
  verdict: "Supported" | "Not supported";
  created_at: number;
}

function Meter({ label, used, max }: { label: string; used: number; max: number }) {
  const pct = Math.min(100, Math.round((used / max) * 100));
  return (
    <div>
      <div className="flex items-baseline justify-between text-[11px] font-mono uppercase tracking-wider text-surface-400">
        <span>{label}</span>
        <span className="text-surface-200">
          {used} / {max}
        </span>
      </div>
      <div className="mt-1.5 h-1.5 rounded-full bg-surface-800 overflow-hidden">
        <div className={`h-full rounded-full ${pct >= 100 ? "bg-rose-400" : "bg-brand-400"}`} style={{ width: `${pct}%` }} />
      </div>
    </div>
  );
}

export default async function Dashboard() {
  const user = await requireDashboardUser();
  const [usage, recent] = await Promise.all([
    usageFor(user.id),
    binding("DB")
      .prepare(
        "SELECT id, question, verdict, created_at FROM dashboard_checks WHERE user_id = ? ORDER BY created_at DESC LIMIT 10",
      )
      .bind(user.id)
      .all<CheckRow>()
      .then((r) => r.results),
  ]);

  return (
    <div className="min-h-dvh bg-surface-950 nd-blueprint-grid">
      <header className="border-b border-surface-800/80 bg-surface-950/80">
        <div className="max-w-5xl mx-auto px-4 sm:px-6 h-12 flex items-center gap-3">
          <Link href="/dashboard" className="text-[11px] font-mono uppercase tracking-wider text-brand-300">
            Test dashboard
          </Link>
          <span className="flex-1 min-w-0 truncate text-right text-[11px] font-mono text-surface-400">{user.email}</span>
          <SignOutButton />
        </div>
      </header>

      <main className="max-w-5xl mx-auto px-4 sm:px-6 py-6 sm:py-10 grid gap-5 lg:grid-cols-[1fr_20rem]">
        <section className={`${card} space-y-4`}>
          <div>
            <h1 className="text-lg sm:text-xl font-bold text-white">Will it run on Cloudflare?</h1>
            <p className="mt-1 text-sm text-surface-400 leading-relaxed">
              Name a Next.js feature or library. The AI answers with one of two things, nothing else.
            </p>
          </div>
          <Checker />
        </section>

        <aside className="space-y-5">
          <section className={`${card} space-y-4`}>
            <h2 className="text-sm font-semibold text-white">Your limits</h2>
            <Meter label="This minute" used={usage.lastMinute} max={CHECKS_PER_MINUTE} />
            <Meter label="Last 24 hours" used={usage.lastDay} max={CHECKS_PER_DAY} />
            <p className="text-[11px] text-surface-500 leading-relaxed">
              Counted in D1 per account. The edge guard also caps every IP at 60 requests a minute.
            </p>
          </section>
        </aside>

        <section className={`${card} lg:col-span-2`}>
          <h2 className="text-sm font-semibold text-white mb-3">Recent checks</h2>
          {recent.length === 0 ? (
            <p className="text-sm text-surface-500">No checks yet.</p>
          ) : (
            <ul className="divide-y divide-surface-800">
              {recent.map((row) => (
                <li key={row.id} className="py-2.5 flex items-center gap-3">
                  <span className="flex-1 min-w-0">
                    <span className="block text-sm text-surface-100 truncate">{row.question}</span>
                    <span className="block text-[11px] font-mono text-surface-500">{formatTime(row.created_at)}</span>
                  </span>
                  <VerdictBadge verdict={row.verdict} />
                </li>
              ))}
            </ul>
          )}
        </section>
      </main>
    </div>
  );
}
