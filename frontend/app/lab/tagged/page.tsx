import { unstable_cache } from "next/cache";

export const dynamic = "force-dynamic";
export const metadata = { title: "Tagged cache" };

const LAB_TAG = "lab-tag";

// Cached data, not a cached page: the layout's NEXTDEPLOY_LAB check must run
// per request, so the page is dynamic and the data cache entry is what
// revalidateTag("lab-tag") clears (through the Cloudflare cache handler on
// Workers, the file system cache under next start).
const stamp = unstable_cache(async () => ({ at: new Date().toISOString(), nonce: crypto.randomUUID() }), ["lab-tagged"], {
  tags: [LAB_TAG],
  revalidate: 3600,
});

export default async function LabTaggedPage() {
  const data = await stamp();
  return (
    <>
      <h1 className="text-lg text-white mb-4">tagged data</h1>
      <p data-lab="stamp">{data.nonce}</p>
      <p data-lab="at">{data.at}</p>
    </>
  );
}
