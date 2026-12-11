import { readFileSync } from "node:fs";

// release.json is the one file the simulator rewrites between builds, so
// release N and N+1 differ in their build id, their client chunks and the
// text every page prints.
const { release } = JSON.parse(readFileSync(new URL("./release.json", import.meta.url), "utf8"));

/** @type {import('next').NextConfig} */
const nextConfig = {
  output: "standalone",
  poweredByHeader: false,
  generateBuildId: async () => `sim-${release}`,
};

export default nextConfig;
