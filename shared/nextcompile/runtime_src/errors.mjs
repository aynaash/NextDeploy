// @ts-check
// Error responses. Kept deliberately tiny so they're always reachable
// even when downstream modules throw at module-init time.
//
// Phase 2 will honor Next's app/not-found.js / app/error.js — for now,
// we return plain text responses so operators can grep logs.

/** @returns {Response} a plain-text 404. */
export function notFound() {
  return new Response("Not Found", {
    status: 404,
    headers: { "content-type": "text/plain; charset=utf-8" },
  });
}

/**
 * The log text for a thrown value: the stack when it has one (Error), else
 * its string form. Never throws, whatever was thrown.
 *
 * @param {unknown} err
 * @returns {string}
 */
function describeError(err) {
  if (err instanceof Error && err.stack) return err.stack;
  try {
    return String(err);
  } catch {
    // e.g. Object.create(null), or a toString that throws.
    return Object.prototype.toString.call(err);
  }
}

/**
 * serverError logs the full error server-side and returns a generic 500.
 * The stack used to be sent in the response body, exposing file paths,
 * dependency versions and code to any visitor who could trigger an error.
 * The error id ties the client-visible response to the log line.
 *
 * Only call it while handling a request: crypto.randomUUID is disallowed in
 * workerd's global scope.
 *
 * @param {unknown} err  Whatever was thrown.
 * @param {string} [context]  Log prefix naming the failing layer.
 * @returns {Response}
 */
export function serverError(err, context = "nextcompile") {
  const errorId = crypto.randomUUID();
  console.error(`[${context}] error ${errorId}:`, describeError(err));
  return new Response("Internal Server Error", {
    status: 500,
    headers: {
      "content-type": "text/plain; charset=utf-8",
      // Never cache errors — stale 500s are worse than recomputing them.
      "cache-control": "no-store",
      "x-nextdeploy-error-id": errorId,
    },
  });
}
