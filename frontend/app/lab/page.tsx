import Link from "next/link";

export const dynamic = "force-dynamic";
export const metadata = { title: "Rules" };

const RULES: Array<{ path: string; rule: string }> = [
  { path: "/lab/redirect", rule: "307 redirect to /lab/target" },
  { path: "/lab/redirect-permanent", rule: "308 redirect to /lab/target" },
  { path: "/lab/rewrite", rule: "rewrite to /lab/target (URL stays)" },
  { path: "/lab/has-header", rule: "rewrite when header x-lab-flag: on" },
  { path: "/lab/has-cookie", rule: "rewrite when cookie lab-flag=on" },
  { path: "/lab/has-query?flag=on", rule: "rewrite when query flag=on" },
  { path: "/lab/missing-cookie", rule: "redirect when cookie lab-consent is missing" },
  { path: "/lab/header", rule: "response header x-lab-header on this path only" },
  { path: "/lab/request-header", rule: "proxy adds request header x-lab-from-proxy" },
  { path: "/lab/excluded", rule: "excluded by the matcher: the proxy never runs" },
  { path: "/lab/tagged", rule: "unstable_cache data tagged lab-tag" },
];

export default function ProxyLabIndex() {
  return (
    <>
      <h1 className="text-lg text-white mb-4">Proxy lab</h1>
      <ul className="space-y-2">
        {RULES.map((r) => (
          <li key={r.path}>
            <Link href={r.path} className="text-brand-300">{r.path}</Link> {r.rule}
          </li>
        ))}
      </ul>
    </>
  );
}
