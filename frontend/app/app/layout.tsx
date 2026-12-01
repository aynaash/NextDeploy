import type { Metadata } from "next";
import type { ReactNode } from "react";
import Link from "next/link";
import { logoutAction } from "@/app/login/actions";
import { getSessionUser } from "@/lib/lab/session";
import { buttonGhost } from "@/lib/lab/ui";

export const metadata: Metadata = {
  title: { default: "Full-stack lab", template: "%s · Full-stack lab" },
  robots: { index: false, follow: false },
};

const NAV = [
  { href: "/app", label: "Overview" },
  { href: "/app/notes", label: "D1 notes" },
  { href: "/app/files", label: "R2 files" },
  { href: "/app/ai", label: "Workers AI" },
  { href: "/app/jobs", label: "Queues + cron" },
];

// Everything under /app is guarded twice: NextDeploy's edge guard checks the
// session cookie before rendering (nextdeploy.yml protection.auth), and each
// page / action calls requireUser() so it also holds under plain `next dev`.
export default async function LabLayout({ children }: { children: ReactNode }) {
  const user = await getSessionUser().catch(() => null);

  return (
    <div className="min-h-screen bg-surface-950 nd-blueprint-grid">
      <div className="border-b border-surface-800/80 bg-surface-950/80">
        <div className="max-w-6xl mx-auto px-4 sm:px-6 h-12 flex items-center gap-4">
          <Link href="/app" className="shrink-0 text-[11px] font-mono uppercase tracking-wider text-brand-300">
            Full-stack lab
          </Link>
          <nav className="flex-1 flex items-center gap-1 overflow-x-auto">
            {NAV.map((item) => (
              <Link
                key={item.href}
                href={item.href}
                className="px-2.5 py-1.5 rounded-md text-xs text-surface-300 hover:text-white hover:bg-surface-800/70 whitespace-nowrap"
              >
                {item.label}
              </Link>
            ))}
          </nav>
          {user && (
            <form action={logoutAction} className="flex items-center gap-3 shrink-0">
              <span className="hidden sm:inline text-[11px] font-mono text-surface-400">{user.email}</span>
              <button type="submit" className={buttonGhost}>Sign out</button>
            </form>
          )}
        </div>
      </div>
      <main className="max-w-6xl mx-auto px-4 sm:px-6 py-8 sm:py-10">{children}</main>
    </div>
  );
}
