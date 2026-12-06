// @ts-check
// Entry module of the workerd harness Worker.
//
// all_imports.mjs is generated per run and statically imports EVERY shipped
// runtime_src module at top level, exactly as a deployed Worker bundle does.
// A module that starts a timer, draws random numbers, does I/O or uses eval at
// module scope makes workerd refuse to start this Worker, which the runner
// reports with workerd's stderr.
import "./all_imports.mjs";
import { runAll } from "./t.mjs";
import "./tests/imports.mjs";
import "./tests/context.mjs";
import "./tests/vfs.mjs";
import "./tests/node_bridge.mjs";
import "./tests/streams.mjs";
import "./tests/web_api.mjs";
import "./tests/cache.mjs";
import "./tests/nextserver.mjs";

export default {
  /**
   * @param {Request} request
   * @param {unknown} _env
   * @param {import("./t.mjs").WorkerCtx} ctx
   */
  async fetch(request, _env, ctx) {
    const url = new URL(request.url);
    if (url.pathname === "/run") return Response.json(await runAll(ctx));
    if (url.pathname === "/health") return new Response("ok");
    return new Response("not found", { status: 404 });
  },
};
