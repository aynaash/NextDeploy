import type { Metadata } from "next";
import Link from "next/link";
import Logo from "@/components/logo";
import { safeNext } from "@/lib/lab/session";
import { card } from "@/lib/lab/ui";
import LoginForm from "./login-form";

export const metadata: Metadata = {
  title: "Sign In",
  description: "Sign in to the NextDeploy full-stack lab.",
  robots: {
    index: false,
    follow: false,
  },
};

// Accounts live in D1 (lab_users) with PBKDF2 password hashes. A successful
// sign-in issues the HMAC session cookie that NextDeploy's edge guard verifies
// before any /app/* route renders (see lib/lab/session.ts).
export default async function Login({
  searchParams,
}: {
  searchParams: Promise<{ next?: string }>;
}) {
  const { next } = await searchParams;

  return (
    <div className="min-h-screen flex items-center justify-center bg-surface-950 nd-blueprint-grid px-4">
      <main className={`${card} w-full max-w-sm p-6 sm:p-7`}>
        <div className="flex justify-center mb-5">
          <Logo variant="horizontal" size="md" />
        </div>
        <h1 className="text-xl font-bold text-white text-center">Full-stack lab</h1>
        <p className="mt-1.5 mb-6 text-xs text-surface-400 text-center leading-relaxed">
          D1 accounts, an HMAC session cookie checked at the Cloudflare edge, and
          everything behind <code className="text-brand-300">/app</code>.
        </p>
        <LoginForm next={safeNext(next)} />
        <div className="mt-5 text-center">
          <Link href="/" className="text-xs font-mono text-surface-400 hover:text-brand-300">
            ← Back to home
          </Link>
        </div>
      </main>
    </div>
  );
}
