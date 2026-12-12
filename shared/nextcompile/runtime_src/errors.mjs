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
 * A plain-text 400, what Next answers a path it cannot decode (an invalid
 * percent-escape: its DecodeError renders the error page with status 400).
 * @returns {Response}
 */
export function badRequest() {
  return new Response("Bad Request", {
    status: 400,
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

// ── Next's control-flow errors ────────────────────────────────────────────────
//
// notFound() and redirect() throw an Error whose `digest` (or, in older
// builds, message) encodes what to do:
//   NEXT_HTTP_ERROR_FALLBACK;<404|403|401>  (notFound / forbidden / unauthorized)
//   NEXT_REDIRECT;<push|replace>;<url>;<status>;

/**
 * The control-flow marker of a thrown value: its digest, else its message
 * (or the string thrown). Also the digest Next sends the client for it.
 * @param {unknown} err
 * @returns {string}
 */
export function controlFlowText(err) {
  if (typeof err === "object" && err !== null && "digest" in err && typeof err.digest === "string" && err.digest) {
    return err.digest;
  }
  if (err instanceof Error) return err.message;
  return typeof err === "string" ? err : "";
}

/**
 * Whether `err` is what notFound() throws.
 * @param {unknown} err
 * @returns {boolean}
 */
export function isNextNotFound(err) {
  return nextHttpErrorStatus(err) === 404;
}

/**
 * The status notFound() (404), forbidden() (403) or unauthorized() (401)
 * asked for, or null for any other value. All three throw
 * NEXT_HTTP_ERROR_FALLBACK;<status>; Next accepts only these three.
 * @param {unknown} err
 * @returns {404 | 403 | 401 | null}
 */
export function nextHttpErrorStatus(err) {
  const m = /NEXT_HTTP_ERROR_FALLBACK;(\d{3})/.exec(controlFlowText(err));
  const status = Number(m?.[1]);
  return status === 404 || status === 403 || status === 401 ? status : null;
}

/**
 * The plain-text response for a notFound() / forbidden() / unauthorized().
 * @param {404 | 403 | 401} status
 * @returns {Response}
 */
export function httpErrorResponse(status) {
  const text = status === 404 ? "Not Found" : status === 403 ? "Forbidden" : "Unauthorized";
  return new Response(text, {
    status,
    headers: { "content-type": "text/plain; charset=utf-8", "cache-control": "no-store" },
  });
}

const REDIRECT_STATUSES = new Set([301, 302, 303, 307, 308]);

/**
 * @typedef {object} NextRedirect
 * @property {string} url  The target as written ("" means "/").
 * @property {"push" | "replace"} type
 * @property {301 | 302 | 303 | 307 | 308} status  307 when the digest names another status.
 */

/**
 * What redirect() / permanentRedirect() threw, or null for any other value.
 * @param {unknown} err
 * @returns {NextRedirect | null}
 */
export function parseNextRedirect(err) {
  const text = controlFlowText(err);
  if (!text.startsWith("NEXT_REDIRECT")) return null;
  // NEXT_REDIRECT;<type>;<url>;<status>; — the URL itself may contain ";",
  // so take it the way Next does: everything between the type and the last
  // two fields (status and the trailing empty one).
  const parts = text.split(";");
  const status = Number.parseInt(parts.at(-2) ?? "", 10);
  const url = parts.length >= 5 ? parts.slice(2, -2).join(";") : (parts[2] ?? "");
  return {
    url: url === "" ? "/" : url,
    type: parts[1] === "replace" ? "replace" : "push",
    status: REDIRECT_STATUSES.has(status) ? /** @type {301 | 302 | 303 | 307 | 308} */ (status) : 307,
  };
}

/**
 * Next's string-hash (djb2, xor variant, unsigned 32-bit): what app-render
 * hashes an error into for its digest.
 *
 * @param {string} text
 * @returns {number}
 */
function stringHash(text) {
  let hash = 5381;
  for (let i = text.length; i > 0; ) hash = (hash * 33) ^ text.charCodeAt(--i);
  return hash >>> 0;
}

// Digests of Next's own non-error signals, sent to the client as is.
const SIGNAL_DIGEST = /^(?:BAILOUT_TO_CLIENT_SIDE_RENDERING|DYNAMIC_SERVER_USAGE|NEXT_PRERENDER_INTERRUPTED)/;

/**
 * The Flight renderer's onError, as Next's createReactServerErrorHandler:
 * React sends the returned digest to the client in place of the error.
 * notFound() / redirect() and Next's other signals keep their digest and are
 * not logged. A client disconnect is ignored. Any other error is logged with
 * its digest (the one it carries, else Next's hash of message + stack, or of
 * the string thrown), so the error boundary's error.digest names a log line.
 * The message itself never reaches the client.
 *
 * @param {unknown} err
 * @param {string} [context]  Log prefix naming the failing layer.
 * @returns {string | undefined}
 */
export function flightErrorDigest(err, context = "nextcompile") {
  if (nextHttpErrorStatus(err) !== null || parseNextRedirect(err)) return controlFlowText(err);
  const own = typeof err === "object" && err !== null && "digest" in err && typeof err.digest === "string" ? err.digest : "";
  if (SIGNAL_DIGEST.test(own)) return own;
  if (err instanceof Error && (err.name === "AbortError" || err.name === "ResponseAborted")) return undefined;
  let digest = own;
  if (digest === "") {
    const text = err instanceof Error ? err.message + (err.stack ?? "") : describeError(err);
    digest = String(stringHash(text));
  }
  console.error(`[${context}] digest ${digest}:`, describeError(err));
  return digest;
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
