// @ts-check
// App Router metadata → <head> tags.
//
// Why this exists: rsc.mjs composes the layout chain by hand rather than going
// through Next's app-render, so Next's metadata pipeline never executes. Every
// `export const metadata` and `export async function generateMetadata` in the
// app is simply absent from the response — pages ship with no <title>, no
// description, and no Open Graph tags at all.
//
// This resolves the chain the same way Next does (root → leaf, child wins) and
// renders the result as markup, which ssr.mjs splices into <head>.
//
// COVERAGE is a documented subset — the fields that affect SEO, link unfurling,
// and the browser tab, including `metadataBase` resolution for og/twitter image
// and canonical URLs. Not covered: file-convention metadata (opengraph-image.tsx
// et al, which needs a build-time scan), `alternates.languages`, `manifest`,
// `appleWebApp`, verification tokens. Unhandled keys are ignored, never crash.
//
// Every value here is app-authored and routinely interpolates user data (post
// titles, product names), so nothing is trusted: values of an unexpected type
// are skipped, and every string is HTML-escaped where it is written into the
// markup (escapeText / escapeAttr below).

import { nextHttpErrorStatus, parseNextRedirect } from "./errors.mjs";

/**
 * A metadata object as an app exports it. Keys and value shapes are Next's
 * `Metadata` type, but nothing guarantees them at runtime, so values are
 * `unknown` and narrowed where they are read.
 *
 * @typedef {Record<string, unknown>} Metadata
 */

/**
 * The props Next passes to generateMetadata.
 *
 * @typedef {object} MetadataProps
 * @property {unknown} [params]
 * @property {unknown} [searchParams]
 */

/**
 * @param {unknown} v
 * @returns {v is Record<string, unknown>}
 */
function isRecord(v) {
  return typeof v === "object" && v !== null;
}

/**
 * A metadata leaf value as text: strings as-is, finite numbers (image
 * width/height) and URL objects stringified. Anything else (objects, arrays,
 * booleans) has no sensible text form and is skipped.
 *
 * @param {unknown} v
 * @returns {string | undefined}
 */
function textOf(v) {
  if (typeof v === "string") return v;
  if (typeof v === "number" && Number.isFinite(v)) return String(v);
  if (v instanceof URL) return v.href;
  return undefined;
}

/**
 * @param {unknown} v
 * @returns {unknown[]}  v itself when it is an array, [] for null/undefined, else [v].
 */
function asList(v) {
  if (v === undefined || v === null) return [];
  return Array.isArray(v) ? v : [v];
}

/**
 * Walk the layout chain and the page, resolving each module's metadata and
 * merging root → leaf.
 *
 * @param {readonly unknown[]} modules  layout modules root→leaf, page module LAST
 * @param {MetadataProps} [props]
 * @returns {Promise<Metadata>} the merged metadata object
 */
export async function resolveMetadata(modules, props = {}) {
  /** @type {Metadata} */
  let merged = {};
  for (const mod of modules) {
    if (!isRecord(mod)) continue;
    let own;
    try {
      own = await readModuleMetadata(mod, props, merged);
    } catch (err) {
      // notFound() / forbidden() / unauthorized() / redirect() are answers,
      // not failures: Next acts on them from generateMetadata exactly as from
      // the page. The caller maps them.
      if (nextHttpErrorStatus(err) !== null || parseNextRedirect(err)) throw err;
      // A throwing generateMetadata must not take the page down; Next would
      // surface it as an error boundary, and we have no equivalent yet. Log
      // it so the missing tags are traceable in Workers tail logs.
      console.error("[nextcompile metadata] generateMetadata threw:", err);
      continue;
    }
    if (isRecord(own)) merged = mergeMetadata(merged, own);
  }
  return merged;
}

/**
 * @param {Record<string, unknown>} mod
 * @param {MetadataProps} props
 * @param {Metadata} parentSoFar
 * @returns {Promise<unknown>}
 */
async function readModuleMetadata(mod, props, parentSoFar) {
  const generate = mod["generateMetadata"];
  if (typeof generate === "function") {
    // Next passes a `parent` promise as the 2nd arg; callers commonly await it
    // to extend inherited values. Resolved-so-far is the closest honest answer.
    /** @type {unknown} */
    const result = await Reflect.apply(generate, mod, [props, Promise.resolve(parentSoFar)]);
    return result;
  }
  const metadata = mod["metadata"];
  if (isRecord(metadata)) return metadata;
  return null;
}

/**
 * Merge a child's metadata over a parent's.
 *
 * Next's rule is per-top-level-key replacement, not a deep merge — a child
 * `openGraph` replaces the parent's wholesale rather than blending fields.
 * Title is the exception, because a parent's `template` has to be applied to
 * the child's string title.
 *
 * @param {Metadata} parent
 * @param {Metadata} child
 * @returns {Metadata}
 */
export function mergeMetadata(parent, child) {
  /** @type {Metadata} */
  const out = { ...parent, ...child };
  const title = mergeTitle(parent["title"], child["title"]);
  if (title === undefined) delete out["title"];
  else out["title"] = title;
  return out;
}

/**
 * @param {unknown} parentTitle
 * @param {unknown} childTitle
 * @returns {unknown}
 */
function mergeTitle(parentTitle, childTitle) {
  // No child title: inherit the parent's as-is (its `default` applies).
  if (childTitle === undefined || childTitle === null) return parentTitle;
  // An object title (`absolute` opts out of the parent template entirely) is
  // taken as-is too.
  if (typeof childTitle !== "string") return childTitle;
  const template = isRecord(parentTitle) ? parentTitle["template"] : undefined;
  if (typeof template === "string") {
    // A function replacer: a string replacement would expand `$&`, `$'`, `$$`
    // in the user's title ("Save $$" → "Save $").
    return template.includes("%s") ? template.replace("%s", () => childTitle) : template;
  }
  return childTitle;
}

/**
 * Flatten a resolved title (string | {default,template,absolute}) to text.
 *
 * @param {unknown} title
 * @returns {string | null}
 */
export function titleText(title) {
  if (typeof title === "string") return title;
  if (isRecord(title)) {
    const absolute = title["absolute"];
    if (typeof absolute === "string") return absolute;
    const def = title["default"];
    if (typeof def === "string") return def;
  }
  return null;
}

// --- rendering --------------------------------------------------------------

/**
 * Escape text for an element body (<title> is RCDATA: `<` must not survive).
 *
 * @param {string} s
 */
const escapeText = (s) =>
  s.replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;");

/**
 * Escape text for a double-quoted attribute value.
 *
 * @param {string} s
 */
const escapeAttr = (s) =>
  s
    .replace(/&/g, "&amp;")
    .replace(/"/g, "&quot;")
    .replace(/</g, "&lt;")
    .replace(/>/g, "&gt;");

/**
 * Resolve a possibly-relative URL against `metadataBase`.
 *
 * Next requires absolute URLs for og:image / twitter:image / canonical — most
 * link unfurlers (Slack, iMessage, Twitter) reject relative ones outright, so a
 * page with `images: ['/og.png']` and no resolution unfurls with no image at
 * all. `metadataBase` is what turns those into absolute URLs.
 *
 * Returns the input unchanged when there's no base or it's already absolute,
 * so this is safe to apply unconditionally.
 *
 * @param {unknown} value  string | URL; anything else without a text form yields undefined.
 * @param {unknown} base  metadata.metadataBase (string | URL)
 * @returns {string | undefined}
 */
export function resolveMetadataURL(value, base) {
  const str = textOf(value);
  if (str === undefined) return undefined;
  const baseStr = textOf(base);
  if (!baseStr) return str;
  // Already absolute (has a scheme, or protocol-relative) — leave it alone.
  if (/^[a-z][a-z0-9+.-]*:/i.test(str) || str.startsWith("//")) return str;
  try {
    return new URL(str, baseStr).href;
  } catch {
    // A malformed base must not lose the URL entirely.
    return str;
  }
}

/**
 * @param {string} name
 * @param {unknown} content
 */
const metaName = (name, content) => {
  const text = textOf(content);
  return text === undefined || text === ""
    ? ""
    : `<meta name="${escapeAttr(name)}" content="${escapeAttr(text)}">`;
};

/**
 * @param {string} prop
 * @param {unknown} content
 */
const metaProp = (prop, content) => {
  const text = textOf(content);
  return text === undefined || text === ""
    ? ""
    : `<meta property="${escapeAttr(prop)}" content="${escapeAttr(text)}">`;
};

/**
 * The URL of an image/icon entry: a bare string/URL or an object with `url`.
 *
 * @param {unknown} entry
 * @returns {unknown}
 */
function entryURL(entry) {
  return isRecord(entry) && !(entry instanceof URL) ? entry["url"] : entry;
}

/**
 * Render resolved metadata to head markup.
 *
 * Output order mirrors Next's: title first, then description and the rest.
 * Everything is escaped for its context — metadata is app-authored but
 * routinely interpolates user data (post titles, product names).
 *
 * @param {unknown} metadata
 * @returns {string} markup, or "" when there is nothing to emit
 */
export function renderMetadataTags(metadata) {
  if (!isRecord(metadata)) return "";
  const base = metadata["metadataBase"];
  const out = [];

  const title = titleText(metadata["title"]);
  if (title) out.push(`<title>${escapeText(title)}</title>`);

  out.push(metaName("description", metadata["description"]));

  const keywords = metadata["keywords"];
  if (Array.isArray(keywords)) {
    out.push(metaName("keywords", keywords.map((k) => textOf(k) ?? "").filter(Boolean).join(", ")));
  } else {
    out.push(metaName("keywords", keywords));
  }

  if (typeof metadata["robots"] === "string") out.push(metaName("robots", metadata["robots"]));
  for (const a of asList(metadata["authors"])) {
    if (isRecord(a)) out.push(metaName("author", a["name"]));
  }
  out.push(metaName("theme-color", metadata["themeColor"]));

  const alternates = metadata["alternates"];
  const canonical = isRecord(alternates) ? resolveMetadataURL(alternates["canonical"], base) : undefined;
  if (canonical) out.push(`<link rel="canonical" href="${escapeAttr(canonical)}">`);

  out.push(renderOpenGraph(metadata["openGraph"], base));
  out.push(renderTwitter(metadata["twitter"], base));
  out.push(renderIcons(metadata["icons"]));

  return out.filter(Boolean).join("");
}

/**
 * @param {unknown} og
 * @param {unknown} base
 * @returns {string}
 */
function renderOpenGraph(og, base) {
  if (!isRecord(og)) return "";
  const out = [
    metaProp("og:title", titleText(og["title"])),
    metaProp("og:description", og["description"]),
    metaProp("og:url", resolveMetadataURL(og["url"], base)),
    metaProp("og:site_name", og["siteName"]),
    metaProp("og:type", og["type"]),
    metaProp("og:locale", og["locale"]),
  ];
  // images: string | URL | {url,...} | array of either
  for (const img of asList(og["images"])) {
    const url = resolveMetadataURL(entryURL(img), base);
    if (!url) continue;
    out.push(metaProp("og:image", url));
    if (isRecord(img) && !(img instanceof URL)) {
      out.push(metaProp("og:image:width", img["width"]));
      out.push(metaProp("og:image:height", img["height"]));
      out.push(metaProp("og:image:alt", img["alt"]));
    }
  }
  return out.filter(Boolean).join("");
}

/**
 * @param {unknown} tw
 * @param {unknown} base
 * @returns {string}
 */
function renderTwitter(tw, base) {
  if (!isRecord(tw)) return "";
  const out = [
    metaName("twitter:card", tw["card"]),
    metaName("twitter:title", titleText(tw["title"])),
    metaName("twitter:description", tw["description"]),
    metaName("twitter:site", tw["site"]),
    metaName("twitter:creator", tw["creator"]),
  ];
  for (const img of asList(tw["images"])) {
    const url = resolveMetadataURL(entryURL(img), base);
    if (url) out.push(metaName("twitter:image", url));
  }
  return out.filter(Boolean).join("");
}

/**
 * @param {string} rel  a constant from the rel map below, never user data
 * @param {unknown} entry
 * @returns {string}
 */
function iconLink(rel, entry) {
  const url = textOf(entryURL(entry));
  return url ? `<link rel="${rel}" href="${escapeAttr(url)}">` : "";
}

/**
 * @param {unknown} icons
 * @returns {string}
 */
function renderIcons(icons) {
  // Shorthand: a bare string/URL or an array is the favicon.
  if (typeof icons === "string" || icons instanceof URL || Array.isArray(icons)) {
    return asList(icons)
      .map((i) => iconLink("icon", i))
      .join("");
  }
  if (!isRecord(icons)) return "";
  /** @type {[string, string][]} */
  const rels = [
    ["icon", "icon"],
    ["shortcut", "shortcut icon"],
    ["apple", "apple-touch-icon"],
  ];
  const out = [];
  for (const [key, rel] of rels) {
    for (const i of asList(icons[key])) out.push(iconLink(rel, i));
  }
  return out.join("");
}
