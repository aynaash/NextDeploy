// @ts-check
// Shim for Next.js internal async storages (work, action, request).
// Bridges Next's internal storage accessors to nextcompile's ALS context.
//
// The AsyncLocalStorage instances are created at module scope on purpose:
// constructing one does no I/O, timers or randomness, so it is allowed in
// workerd's global scope. Their stores are per async context, never shared
// between concurrent requests.
import { AsyncLocalStorage } from "node:async_hooks";
import { getContext } from "../context.mjs";

/** @type {AsyncLocalStorage<unknown>} */
export const workAsyncStorage = new AsyncLocalStorage();
/** @type {AsyncLocalStorage<unknown>} */
export const actionAsyncStorage = new AsyncLocalStorage();

/**
 * The slice of Next's request store this shim can answer from the active
 * RequestContext.
 *
 * @typedef {object} RequestStoreView
 * @property {Headers} headers  The response headers being built.
 * @property {string} cookies  The raw Cookie request header ("" when absent).
 * @property {string[]} mutableCookies  Set-Cookie values queued for the response.
 * @property {{ enabled: boolean }} draftMode
 */

export const requestAsyncStorage = {
  /**
   * The active request's store, or undefined outside a request scope
   * (Next's storages return undefined there too, never throw).
   *
   * @returns {RequestStoreView | undefined}
   */
  getStore() {
    let ctx;
    try {
      ctx = getContext();
    } catch {
      return undefined;
    }
    return {
      headers: ctx.responseHeaders,
      cookies: ctx.request.headers.get("cookie") ?? "",
      mutableCookies: ctx.setCookies,
      draftMode: ctx.draft,
    };
  },
  /**
   * The store is derived from the RequestContext that runWithContext set,
   * so `store` is not used: fn runs in the caller's context.
   *
   * @template T
   * @param {unknown} _store
   * @param {() => T} fn
   * @returns {T}
   */
  run(_store, fn) {
    return fn();
  },
};

/** @type {AsyncLocalStorage<unknown>} */
export const afterTaskAsyncStorage = new AsyncLocalStorage();
