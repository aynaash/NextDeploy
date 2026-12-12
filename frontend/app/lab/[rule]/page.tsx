import { headers } from "next/headers";

export const dynamic = "force-dynamic";

// Every /lab/<rule> path the proxy lets through lands here. The page prints
// what it saw, so a test can tell "rule matched" (rewritten to /lab/target)
// from "rule did not match" (this page) and see headers the proxy added.
export default async function LabRulePage({
  params,
  searchParams,
}: {
  params: Promise<{ rule: string }>;
  searchParams: Promise<Record<string, string | string[] | undefined>>;
}) {
  const { rule } = await params;
  const query = await searchParams;
  const fromProxy = (await headers()).get("x-lab-from-proxy");

  return (
    <>
      <h1 className="text-lg text-white mb-4">no rewrite: {rule}</h1>
      <p data-lab="rule">{rule}</p>
      <p data-lab="query">{JSON.stringify(query)}</p>
      <p data-lab="from-proxy">{fromProxy ?? "(none)"}</p>
    </>
  );
}
