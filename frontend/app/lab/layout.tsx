import type { Metadata } from "next";
import type { ReactNode } from "react";
import { notFound } from "next/navigation";
import { labRoutesEnabled } from "@/lib/lab/flag";

export const metadata: Metadata = {
  title: { default: "Proxy lab", template: "%s · Proxy lab" },
  robots: { index: false, follow: false },
};

// Off unless NEXTDEPLOY_LAB=1 (see lib/lab/flag.ts). Every page below is
// force-dynamic, so the check runs per request and never gets baked into a
// prerendered page at build time.
export default function ProxyLabLayout({ children }: { children: ReactNode }) {
  if (!labRoutesEnabled()) notFound();
  return <main className="max-w-3xl mx-auto px-4 sm:px-6 py-10 font-mono text-sm text-surface-200">{children}</main>;
}
