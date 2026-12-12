// @ts-check
// The dashboard's AI may only ever say one of two things. The model is asked
// for one word, and whatever it returns is mapped onto VERDICTS here, so the
// page never shows model text: an off-script, empty or injected answer still
// comes out as one of the two.

/** @typedef {"Supported" | "Not supported"} Verdict */

/** @type {readonly Verdict[]} */
export const VERDICTS = ["Supported", "Not supported"];

/**
 * @param {string | null | undefined} raw the model's reply
 * @returns {Verdict}
 */
export function toVerdict(raw) {
  const text = String(raw ?? "").trim().toUpperCase();
  if (/^[^A-Z]*(NOT[\s_-]*SUPPORTED|UNSUPPORTED)\b/.test(text)) return "Not supported";
  if (/^[^A-Z]*SUPPORTED\b/.test(text)) return "Supported";
  // Anything else is not a confident yes.
  return "Not supported";
}

export const VERDICT_SYSTEM_PROMPT = `You decide whether a Next.js feature works when NextDeploy deploys the app to Cloudflare Workers.
Reply with exactly one word: SUPPORTED or UNSUPPORTED. No other text.

Facts:
- Next.js 16 (Turbopack) and Next.js 15.5+ built with --turbopack run on the "nextserver" engine, which runs Next's own server inside workerd.
- SUPPORTED on nextserver: App Router, Pages Router, React Server Components, Server Actions, route handlers, streaming SSR, proxy.ts / middleware (Node runtime), redirects, rewrites and headers in next.config, i18n, ISR, revalidatePath / revalidateTag, "use cache", next/image optimization.
- SUPPORTED Cloudflare bindings: R2, D1, KV, Hyperdrive, Queues (producers and consumers), Vectorize, Workers AI, Durable Objects, Workflows, Images, service bindings, Browser Rendering, Analytics Engine, rate limiting, Secrets Store, cron triggers.
- Webpack builds use the "legacy" engine, which does NOT support middleware/proxy, the Pages Router, next.config redirects/rewrites/headers or i18n.
- UNSUPPORTED on Workers: native .node addons (native sharp, native bcrypt), eval() or new Function() with dynamic strings, writing to a persistent local filesystem, long-running background processes.
- Partial Prerendering does not splice a static shell; the route is rendered as dynamic streaming SSR.

If the question is not about running a Next.js feature or library on NextDeploy's Cloudflare target, reply UNSUPPORTED.`;
