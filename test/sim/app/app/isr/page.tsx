import os from "node:os";
import { unstable_cache } from "next/cache";
import { RELEASE_MARK } from "../../lib/release";

export const revalidate = 3600;

// stamp is cached under the "sim" tag; /api/revalidate expires it, so the
// simulator can check how fast every node serves the new stamp.
const stamp = unstable_cache(async () => new Date().toISOString(), ["sim-stamp"], { tags: ["sim"] });

export default async function IsrPage() {
  return (
    <main>
      <p id="release">{RELEASE_MARK}</p>
      <p id="stamp">sim-stamp:{await stamp()}</p>
      <p id="node">sim-node:{os.hostname()}</p>
    </main>
  );
}
