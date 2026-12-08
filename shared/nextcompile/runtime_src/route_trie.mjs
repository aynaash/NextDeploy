// @ts-check
// Segment-trie router for dynamic routes in dispatcher.mjs.
//
// Replaces the O(routes) linear regex scan in route_match.mjs with a
// radix/segment trie keyed on path parts, so matching is
// O(path depth × local branching). route_trie.test.mjs proves it returns
// the same { entry, params } as matchDynamic across an unambiguous corpus.
//
// Priority at each node mirrors build-time specificity ordering:
//   literal  >  [dyn]  >  [...catchAll]  >  [[...optCatchAll]]
// Depth-first with backtracking returns the first full match in that order,
// which equals the specificity-sorted linear scan's winner. Where two routes
// genuinely overlap (a tie the linear scan resolves by unstable sort), the
// trie's order is the canonical, deterministic tie-break.

import { decodeSegment } from "./route_match.mjs";

/** @typedef {import("./route_match.mjs").RouteParams} RouteParams */
/** @typedef {string | readonly string[] | undefined} Capture  one param's decoded value(s); a catch-all captures its segments. */

const DYN = 1; // [slug]        — one non-empty segment
const CATCH = 2; // [...slug]   — one or more remaining segments
const OPT = 3; // [[...slug]]   — zero or more remaining segments

/**
 * The fields of a dynamicTable entry the trie reads. Real entries carry more
 * (kind, load, pattern…); the trie hands the same object back untouched.
 * @typedef {object} TrieRouteEntry
 * @property {string} route                  Next route pattern, e.g. "/blog/[slug]".
 * @property {readonly string[]} paramNames  Param names in route order.
 */

/**
 * @template {TrieRouteEntry} E
 * @typedef {object} TrieNode
 * @property {Map<string, TrieNode<E>>} literals  segment string -> node
 * @property {TrieNode<E> | null} dyn  node reached by consuming one dynamic segment
 * @property {E | null} catchAll       terminal entry for [...x]
 * @property {E | null} optCatchAll    terminal entry for [[...x]]
 * @property {E | null} entry          terminal entry for a route ending exactly here
 */

/**
 * @template {TrieRouteEntry} E
 * @typedef {{ entry: E, params: RouteParams }} TrieMatch
 */

/**
 * Split a route pattern or pathname into segments, mirroring the regex's
 * optional trailing slash (`\/?$`) and leading-slash anchor.
 * @param {string} p
 * @returns {string[]}
 */
function segments(p) {
  let s = p;
  if (s.length > 1 && s.endsWith("/")) s = s.slice(0, -1); // optional trailing /
  if (s.startsWith("/")) s = s.slice(1);
  return s === "" ? [] : s.split("/");
}

/**
 * @param {string} seg
 * @returns {number} 0 for a literal, else DYN, CATCH or OPT.
 */
function classify(seg) {
  if (seg.startsWith("[[...") && seg.endsWith("]]")) return OPT;
  if (seg.startsWith("[...") && seg.endsWith("]")) return CATCH;
  if (seg.startsWith("[") && seg.endsWith("]")) return DYN;
  return 0; // literal
}

/**
 * @template {TrieRouteEntry} E
 * @returns {TrieNode<E>}
 */
function newNode() {
  return {
    literals: new Map(),
    dyn: null,
    catchAll: null,
    optCatchAll: null,
    entry: null,
  };
}

/**
 * Build a trie from a dynamicTable (the array emitted into dispatch.mjs).
 * Only entry.route and entry.paramNames are read; the RegExp is ignored.
 * @template {TrieRouteEntry} E
 * @param {readonly E[]} dynamicTable
 * @returns {TrieNode<E>}
 */
export function buildRouteTrie(dynamicTable) {
  /** @type {TrieNode<E>} */
  const root = newNode();
  for (const entry of dynamicTable) {
    let node = root;
    const segs = segments(entry.route);
    for (const [i, seg] of segs.entries()) {
      const kind = classify(seg);
      const last = i === segs.length - 1;
      if (kind === CATCH) {
        node.catchAll = entry; // catch-alls are always the final segment
        break;
      }
      if (kind === OPT) {
        node.optCatchAll = entry;
        break;
      }
      if (kind === DYN) {
        node.dyn ??= newNode();
        node = node.dyn;
      } else {
        let next = node.literals.get(seg);
        if (!next) {
          next = newNode();
          node.literals.set(seg, next);
        }
        node = next;
      }
      if (last) node.entry = entry;
    }
    if (segs.length === 0) root.entry = entry; // "/" route (rare for dynamics)
  }
  return root;
}

/**
 * Match a pathname against the trie. Returns { entry, params } like
 * matchDynamic, or null. The path is split on "/" first and each segment
 * decoded on its own (so %2F stays inside its segment), and the route's
 * literal segments are compared with the decoded text: "/caf%C3%A9/x" is
 * route "/café/[id]", as in Next. `params` zips the positionally collected
 * captures against entry.paramNames, like route_match.mjs's paramsFromMatch.
 * Throws PathDecodeError for a malformed escape, as Next's matcher does.
 * @template {TrieRouteEntry} E
 * @param {string} pathname  as requested (percent-encoded)
 * @param {TrieNode<E>} root
 * @returns {TrieMatch<E> | null}
 */
export function matchTrie(pathname, root) {
  const segs = segments(pathname).map(decodeSegment);
  const hit = walk(root, segs, 0, []);
  if (!hit) return null;
  return { entry: hit.entry, params: zipParams(hit.captures, hit.entry.paramNames) };
}

/**
 * Depth-first, priority-ordered, backtracking. Returns { entry, captures } or null.
 * @template {TrieRouteEntry} E
 * @param {TrieNode<E>} node
 * @param {readonly string[]} segs
 * @param {number} idx
 * @param {readonly Capture[]} captures
 * @returns {{ entry: E, captures: readonly Capture[] } | null}
 */
function walk(node, segs, idx, captures) {
  const seg = segs[idx];
  if (seg === undefined) {
    // Exact end wins over an optional catch-all matching zero segments.
    if (node.entry) return { entry: node.entry, captures };
    if (node.optCatchAll) {
      return { entry: node.optCatchAll, captures: [...captures, undefined] };
    }
    return null;
  }

  // 1. literal — most specific
  if (seg.length > 0) {
    const child = node.literals.get(seg);
    if (child) {
      const r = walk(child, segs, idx + 1, captures);
      if (r) return r;
    }
  }

  // 2. single dynamic segment ([^/]+ — non-empty)
  if (node.dyn && seg.length > 0) {
    const r = walk(node.dyn, segs, idx + 1, [...captures, seg]);
    if (r) return r;
  }

  // 3. required catch-all — one or more remaining segments, kept apart so
  //    the param is an array of segments, like Next's.
  if (node.catchAll) {
    return { entry: node.catchAll, captures: [...captures, segs.slice(idx)] };
  }

  // 4. optional catch-all — consumes the remainder (here, one or more)
  if (node.optCatchAll) {
    return { entry: node.optCatchAll, captures: [...captures, segs.slice(idx)] };
  }

  return null;
}

/**
 * Name each capture: a single segment's string, a catch-all's segments as an
 * array (each was decoded on its own, so %2F stayed inside it).
 * @param {readonly Capture[]} rawValues
 * @param {readonly string[]} names
 * @returns {RouteParams}
 */
function zipParams(rawValues, names) {
  /** @type {RouteParams} */
  const out = {};
  for (const [i, name] of names.entries()) {
    const raw = rawValues[i];
    if (raw === undefined) continue;
    out[name] = typeof raw === "string" ? raw : [...raw];
  }
  return out;
}
