// @ts-check
import { realpathSync } from "node:fs";
import { fileURLToPath } from "node:url";

/**
 * Report whether the module at moduleUrl is the script node was started with.
 * Comparing import.meta.url with `file://${process.argv[1]}` is false when the
 * path has a space (the URL has %20) or goes through a symlink, and the tool
 * then silently does nothing and exits 0. This compares real file paths.
 * import.meta.main would do it too, but check-node.mjs must still run on the
 * older Node it warns about.
 * @param {string} moduleUrl the caller's import.meta.url
 * @param {string | undefined} [argv1] defaults to process.argv[1]
 * @returns {boolean}
 */
export function isMain(moduleUrl, argv1 = process.argv[1]) {
  if (!argv1) return false;
  try {
    return realpathSync(fileURLToPath(moduleUrl)) === realpathSync(argv1);
  } catch {
    return false;
  }
}
