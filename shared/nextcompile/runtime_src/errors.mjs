// Error responses. Kept deliberately tiny so they're always reachable
// even when downstream modules throw at module-init time.
//
// Phase 2 will honor Next's app/not-found.js / app/error.js — for now,
// we return plain text responses so operators can grep logs.

export function notFound() {
  return new Response("Not Found", {
    status: 404,
    headers: { "content-type": "text/plain; charset=utf-8" },
  });
}

// serverError logs the full error server-side and returns a generic 500.
// The stack used to be sent in the response body, exposing file paths,
// dependency versions and code to any visitor who could trigger an error.
// The error id ties the client-visible response to the log line.
export function serverError(err, context = "nextcompile") {
  const errorId =
    typeof crypto !== "undefined" && typeof crypto.randomUUID === "function"
      ? crypto.randomUUID()
      : Date.now().toString(36) + Math.random().toString(36).slice(2);
  console.error(`[${context}] error ${errorId}:`, err?.stack || String(err));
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
