// @ts-check
// Tests for the next/headers shim: it must expose context.mjs's accessors,
// so `import { cookies } from "next/headers"` reads the active request.
import { test } from "node:test";
import assert from "node:assert/strict";

import { cookies, headers, draftMode } from "./headers.mjs";
import * as context from "../context.mjs";

void test("next/headers re-exports the context accessors", () => {
  assert.equal(cookies, context.cookies);
  assert.equal(headers, context.headers);
  assert.equal(draftMode, context.draftMode);
});

void test("next/headers accessors read the active request", async () => {
  const req = new Request("https://a.example/", { headers: { cookie: "a=1", "x-h": "v" } });
  const ctx = context.createRequestContext(req, {}, new URL(req.url), {}, null);
  const got = await context.runWithContext(ctx, async () => ({
    cookie: (await cookies()).get("a")?.value,
    header: (await headers()).get("x-h"),
    draft: (await draftMode()).isEnabled,
  }));
  assert.deepEqual(got, { cookie: "1", header: "v", draft: false });
});
