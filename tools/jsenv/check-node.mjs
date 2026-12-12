// @ts-check
import { isMain } from "./is-main.mjs";
// The one place that says which Node the JS tooling needs. Keep in step with
// package.json "engines", .nvmrc, the CI setup-node version and
// config.LatestLambdaNodeRuntime in shared/config/versions.go.
export const REQUIRED_NODE = "26.14.0";

/**
 * Compare dotted versions numerically.
 * @param {string} a
 * @param {string} b
 * @returns {number} <0 when a is older than b, 0 when equal, >0 when newer
 */
export function compareVersions(a, b) {
  const pa = a.replace(/^v/, "").split(".").map(Number);
  const pb = b.replace(/^v/, "").split(".").map(Number);
  for (let i = 0; i < Math.max(pa.length, pb.length); i++) {
    const d = (pa[i] ?? 0) - (pb[i] ?? 0);
    if (d !== 0) return d;
  }
  return 0;
}

/**
 * Print a loud banner and return 1 when current is older than REQUIRED_NODE.
 * @param {string} current process.versions.node
 * @param {(s: string) => void} write
 * @returns {number} exit code
 */
export function checkNode(current, write) {
  if (compareVersions(current, REQUIRED_NODE) >= 0) return 0;
  const bar = "=".repeat(72);
  write(
    [
      "",
      bar,
      `  OUTDATED NODE: you are on v${current}; NextDeploy needs v${REQUIRED_NODE} or newer.`,
      "  The JS runtime is linted, type-checked and tested on that version, and the",
      "  Lambda bridge ships on it. Results on older Node are not trustworthy.",
      "",
      `  Fix:  nvm install ${REQUIRED_NODE}   (or: fnm use / volta install node@${REQUIRED_NODE})`,
      `        npx -y node@${REQUIRED_NODE} <command>   for a one-off run`,
      bar,
      "",
    ].join("\n") + "\n",
  );
  return 1;
}

if (isMain(import.meta.url)) {
  process.exitCode = checkNode(process.versions.node, (s) => process.stderr.write(s));
}
