import type { Metadata } from "next";
import Link from "next/link";
import { redirect } from "next/navigation";
import Logo from "@/components/logo";
import { googleCredentials } from "@/lib/dashboard/auth";
import { getDashboardUser } from "@/lib/dashboard/session";
import { card } from "@/lib/lab/ui";
import SignInForm from "./sign-in-form";

export const metadata: Metadata = {
  title: "Sign in",
  description: "Sign in to the NextDeploy test dashboard.",
  robots: { index: false, follow: false },
};

export const dynamic = "force-dynamic";

export default async function DashboardSignIn() {
  if (await getDashboardUser().catch(() => null)) redirect("/dashboard");

  return (
    <div className="min-h-dvh flex items-center justify-center bg-surface-950 nd-blueprint-grid px-4 py-10">
      <main className={`${card} w-full max-w-sm p-6 sm:p-7`}>
        <div className="flex justify-center mb-5">
          <Logo variant="horizontal" size="md" />
        </div>
        <h1 className="text-xl font-bold text-white text-center">Test dashboard</h1>
        <p className="mt-1.5 mb-6 text-xs text-surface-400 text-center leading-relaxed">
          Better Auth on D1, rate limited at the edge, and an AI that only ever answers{" "}
          <span className="text-emerald-300">Supported</span> or{" "}
          <span className="text-rose-300">Not supported</span>.
        </p>
        <SignInForm googleEnabled={googleCredentials() !== null} />
        <div className="mt-5 text-center">
          <Link href="/" className="text-xs font-mono text-surface-400 hover:text-brand-300">
            ← Back to home
          </Link>
        </div>
      </main>
    </div>
  );
}
