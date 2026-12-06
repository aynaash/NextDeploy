// @ts-check
// Tests for the next/cache shim: it must expose the runtime's cache API, so
// `import { revalidatePath } from "next/cache"` records into the active request.
import { test } from "node:test";
import assert from "node:assert/strict";

import { revalidatePath, revalidateTag, unstable_cache } from "./cache.mjs";
import * as runtimeCache from "../cache.mjs";
import { runWithContext, createRequestContext } from "../context.mjs";

void test("next/cache re-exports the runtime cache API", () => {
  assert.equal(revalidatePath, runtimeCache.revalidatePath);
  assert.equal(revalidateTag, runtimeCache.revalidateTag);
  assert.equal(unstable_cache, runtimeCache.unstable_cache);
});

void test("revalidatePath via next/cache records the path on the active request", async () => {
  const req = new Request("https://a.example/");
  const ctx = createRequestContext(req, {}, new URL(req.url), {}, null);
  await runWithContext(ctx, () => revalidatePath("/shim-cache-test"));
  assert.deepEqual(ctx.revalidatedPaths, ["/shim-cache-test"]);
});
