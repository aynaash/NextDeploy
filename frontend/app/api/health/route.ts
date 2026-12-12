import { NextResponse } from "next/server";
import { version as reactVersion } from "react";
import nextPackage from "next/package.json";
import buildMetadata from "@/lib/build-metadata.json";

export const dynamic = "force-dynamic";

// The build stamp says which code is answering. scripts/sync-metadata.mjs
// writes the git commit into lib/build-metadata.json right before
// `next build`, so it is baked into this build. The differential test reads
// it to prove the reference server and the Worker run the same commit; in
// production it tells you which release is live.
export async function GET() {
  // workerd sets this user agent; Node's is "Node.js/<version>".
  const onWorkers = globalThis.navigator?.userAgent === "Cloudflare-Workers";

  return NextResponse.json(
    {
      status: "healthy",
      timestamp: new Date().toISOString(),
      app: "nextdeploy-frontend",
      platform: onWorkers ? "Cloudflare Workers" : "Node.js",
      framework: `Next.js ${nextPackage.version} (React ${reactVersion})`,
      next: nextPackage.version,
      react: reactVersion,
      commit: buildMetadata.git_commit,
      dirty: buildMetadata.git_dirty,
      uptime: process.uptime ? Math.floor(process.uptime()) : 0,
    },
    { headers: { "cache-control": "no-store" } },
  );
}
