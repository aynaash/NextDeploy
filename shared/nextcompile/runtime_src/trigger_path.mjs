// @ts-check

/**
 * Whether a path is a cron or queue trigger route, in any spelling that still
 * reaches the handler: under a basePath, percent-encoded, with repeated or
 * trailing slashes, in any letter case. The Worker entry templates (entry.go,
 * nextserver.go) carry the same function; trigger_guard_test.go compares them.
 * @param {string} pathname
 * @returns {boolean}
 */
export function isInternalTriggerPath(pathname) {
  let p;
  try {
    p = decodeURIComponent(pathname);
  } catch {
    return true; // malformed encoding: treat as protected
  }
  p = p.toLowerCase().replace(/\/{2,}/g, "/");
  return /(^|\/)api\/cron\/?$/.test(p) || /(^|\/)api\/queue(\/|$)/.test(p);
}
