// @ts-check
// Tests for App Router metadata resolution. Run with: node --test metadata.test.mjs
import { test } from "node:test";
import assert from "node:assert/strict";

import {
  resolveMetadata,
  mergeMetadata,
  titleText,
  renderMetadataTags,
  resolveMetadataURL,
} from "./metadata.mjs";

// --- resolution -------------------------------------------------------------

void test("resolveMetadata lets notFound() and redirect() from generateMetadata through", async () => {
  /** @param {string} digest */
  const throwing = (digest) => ({
    generateMetadata() {
      throw Object.assign(new Error(digest), { digest });
    },
  });
  await assert.rejects(() => resolveMetadata([throwing("NEXT_HTTP_ERROR_FALLBACK;404")]), /NEXT_HTTP_ERROR_FALLBACK/);
  await assert.rejects(() => resolveMetadata([throwing("NEXT_REDIRECT;replace;/login;307;")]), /NEXT_REDIRECT/);
  // forbidden() / unauthorized() are answers too (403 / 401), as in Next.
  await assert.rejects(() => resolveMetadata([throwing("NEXT_HTTP_ERROR_FALLBACK;403")]), /NEXT_HTTP_ERROR_FALLBACK;403/);
  await assert.rejects(() => resolveMetadata([throwing("NEXT_HTTP_ERROR_FALLBACK;401")]), /NEXT_HTTP_ERROR_FALLBACK;401/);
  // An ordinary failure is still logged and skipped.
  const got = await resolveMetadata([{ metadata: { title: "kept" } }, { generateMetadata: () => Promise.reject(new Error("cms down")) }]);
  assert.equal(got["title"], "kept");
});

void test("resolveMetadata reads a static metadata export", async () => {
  const got = await resolveMetadata([{ metadata: { title: "Home", description: "d" } }]);
  assert.deepStrictEqual(got, { title: "Home", description: "d" });
});

void test("resolveMetadata awaits generateMetadata and passes props", async () => {
  const mod = {
    /** @param {{ params: { id: string } }} props */
    generateMetadata({ params }) {
      return Promise.resolve({ title: `Post ${params.id}` });
    },
  };
  const got = await resolveMetadata([mod], { params: { id: "42" } });
  assert.strictEqual(got["title"], "Post 42");
});

void test("resolveMetadata prefers generateMetadata over a static export", async () => {
  const mod = { metadata: { title: "static" }, generateMetadata: () => ({ title: "dynamic" }) };
  assert.strictEqual((await resolveMetadata([mod]))["title"], "dynamic");
});

void test("resolveMetadata merges root to leaf, child winning", async () => {
  const got = await resolveMetadata([
    { metadata: { title: "Site", description: "site desc", robots: "index" } },
    { metadata: { description: "page desc" } },
  ]);
  assert.strictEqual(got["description"], "page desc");
  assert.strictEqual(got["robots"], "index", "unset child keys inherit");
});

// A throwing generateMetadata is common in real apps (a failed fetch). It must
// degrade to the inherited metadata, not 500 the page.
void test("resolveMetadata survives a throwing generateMetadata", async () => {
  const got = await resolveMetadata([
    { metadata: { title: "Root" } },
    {
      generateMetadata() {
        throw new Error("upstream down");
      },
    },
  ]);
  assert.strictEqual(got["title"], "Root");
});

void test("resolveMetadata ignores modules with no metadata at all", async () => {
  const got = await resolveMetadata([{ default: () => null }, null, undefined]);
  assert.deepStrictEqual(got, {});
});

void test("generateMetadata receives a parent promise resolving to metadata so far", async () => {
  /** @type {Record<string, unknown>[]} */
  const seen = [];
  await resolveMetadata([
    { metadata: { title: "Root", description: "rd" } },
    {
      /**
       * @param {unknown} _props
       * @param {Promise<Record<string, unknown>>} parent
       */
      async generateMetadata(_props, parent) {
        seen.push(await parent);
        return {};
      },
    },
  ]);
  assert.strictEqual(seen[0]?.["description"], "rd");
});

// --- title templates --------------------------------------------------------

void test("mergeMetadata applies a parent title template to a child string title", () => {
  const got = mergeMetadata({ title: { default: "Site", template: "%s | Site" } }, { title: "Blog" });
  assert.strictEqual(titleText(got["title"]), "Blog | Site");
});

void test("a child title.absolute bypasses the parent template", () => {
  const got = mergeMetadata(
    { title: { template: "%s | Site" } },
    { title: { absolute: "Standalone" } },
  );
  assert.strictEqual(titleText(got["title"]), "Standalone");
});

void test("a child with no title falls back to the parent default", () => {
  const got = mergeMetadata({ title: { default: "Site", template: "%s | Site" } }, {});
  assert.strictEqual(titleText(got["title"]), "Site");
});

void test("a template without %s replaces the title wholesale", () => {
  const got = mergeMetadata({ title: { template: "Fixed" } }, { title: "ignored" });
  assert.strictEqual(titleText(got["title"]), "Fixed");
});

void test("titleText handles every title shape", () => {
  assert.strictEqual(titleText("plain"), "plain");
  assert.strictEqual(titleText({ absolute: "abs" }), "abs");
  assert.strictEqual(titleText({ default: "def" }), "def");
  assert.strictEqual(titleText(undefined), null);
  assert.strictEqual(titleText({ template: "%s" }), null);
});

// Next replaces a top-level key wholesale rather than deep-merging it.
void test("mergeMetadata replaces openGraph rather than blending it", () => {
  const got = mergeMetadata(
    { openGraph: { title: "p", description: "pd", siteName: "S" } },
    { openGraph: { title: "c" } },
  );
  assert.deepStrictEqual(got["openGraph"], { title: "c" });
});

// --- rendering --------------------------------------------------------------

void test("renderMetadataTags emits title first, then description", () => {
  const out = renderMetadataTags({ title: "T", description: "D" });
  assert.strictEqual(out, '<title>T</title><meta name="description" content="D">');
});

void test("renderMetadataTags returns empty for absent/empty metadata", () => {
  assert.strictEqual(renderMetadataTags({}), "");
  assert.strictEqual(renderMetadataTags(null), "");
  assert.strictEqual(renderMetadataTags(undefined), "");
});

// Metadata routinely interpolates user data — a post title, a product name.
void test("renderMetadataTags escapes a </title> break-out", () => {
  const out = renderMetadataTags({ title: "</title><script>alert(1)</script>" });
  assert.ok(!out.includes("<script>"), out);
  assert.ok(out.includes("&lt;/title&gt;"), out);
});

void test("renderMetadataTags escapes a quote break-out in an attribute", () => {
  const out = renderMetadataTags({ description: '"><script>alert(1)</script>' });
  assert.ok(!out.includes("<script>"), out);
  assert.ok(out.includes("&quot;"), out);
});

void test("renderMetadataTags joins keyword arrays", () => {
  assert.ok(renderMetadataTags({ keywords: ["a", "b"] }).includes('content="a, b"'));
  assert.ok(renderMetadataTags({ keywords: "solo" }).includes('content="solo"'));
});

void test("renderMetadataTags emits canonical from alternates", () => {
  const out = renderMetadataTags({ alternates: { canonical: "https://x.io/p" } });
  assert.strictEqual(out, '<link rel="canonical" href="https://x.io/p">');
});

void test("renderMetadataTags emits Open Graph as property= not name=", () => {
  const out = renderMetadataTags({ openGraph: { title: "T", type: "website" } });
  assert.ok(out.includes('<meta property="og:title" content="T">'), out);
  assert.ok(out.includes('<meta property="og:type" content="website">'), out);
});

void test("renderMetadataTags handles every openGraph image shape", () => {
  const str = renderMetadataTags({ openGraph: { images: "https://x/i.png" } });
  assert.ok(str.includes('property="og:image" content="https://x/i.png"'), str);

  const rich = renderMetadataTags({
    openGraph: { images: [{ url: "https://x/a.png", width: 1200, height: 630, alt: "A" }] },
  });
  assert.ok(rich.includes('property="og:image:width" content="1200"'), rich);
  assert.ok(rich.includes('property="og:image:alt" content="A"'), rich);
});

void test("renderMetadataTags emits Twitter card tags as name=", () => {
  const out = renderMetadataTags({
    twitter: { card: "summary", title: "T", images: ["https://x/i.png"] },
  });
  assert.ok(out.includes('<meta name="twitter:card" content="summary">'), out);
  assert.ok(out.includes('<meta name="twitter:image" content="https://x/i.png">'), out);
});

void test("renderMetadataTags supports icon shorthand and the rel map", () => {
  assert.strictEqual(
    renderMetadataTags({ icons: "/favicon.ico" }),
    '<link rel="icon" href="/favicon.ico">',
  );
  const full = renderMetadataTags({
    icons: { icon: "/i.png", shortcut: "/s.ico", apple: [{ url: "/a.png" }] },
  });
  assert.ok(full.includes('<link rel="icon" href="/i.png">'), full);
  assert.ok(full.includes('<link rel="shortcut icon" href="/s.ico">'), full);
  assert.ok(full.includes('<link rel="apple-touch-icon" href="/a.png">'), full);
});

void test("renderMetadataTags skips empty-string and null values", () => {
  assert.strictEqual(renderMetadataTags({ description: "", robots: null }), "");
});

void test("end to end: chain resolves and renders", async () => {
  const resolved = await resolveMetadata(
    [
      { metadata: { title: { default: "Acme", template: "%s | Acme" }, description: "root" } },
      {
        /** @param {{ params: { slug: string } }} props */
        generateMetadata({ params }) {
          return Promise.resolve({ title: `Post ${params.slug}`, openGraph: { title: "OG" } });
        },
      },
    ],
    { params: { slug: "hello" } },
  );
  const out = renderMetadataTags(resolved);
  assert.ok(out.startsWith("<title>Post hello | Acme</title>"), out);
  assert.ok(out.includes('content="root"'), out);
  assert.ok(out.includes('property="og:title" content="OG"'), out);
});

// --- metadataBase -----------------------------------------------------------

void test("resolveMetadataURL makes a relative URL absolute against the base", () => {
  assert.strictEqual(
    resolveMetadataURL("/og.png", "https://acme.com"),
    "https://acme.com/og.png",
  );
  assert.strictEqual(
    resolveMetadataURL("og.png", "https://acme.com/blog/"),
    "https://acme.com/blog/og.png",
  );
});

void test("resolveMetadataURL leaves already-absolute URLs alone", () => {
  for (const abs of ["https://cdn.io/a.png", "http://x/a.png", "//cdn.io/a.png", "data:image/png;base64,x"]) {
    assert.strictEqual(resolveMetadataURL(abs, "https://acme.com"), abs);
  }
});

void test("resolveMetadataURL is a no-op without a base", () => {
  assert.strictEqual(resolveMetadataURL("/og.png", undefined), "/og.png");
});

void test("resolveMetadataURL accepts URL objects for value and base", () => {
  assert.strictEqual(
    resolveMetadataURL("/a.png", new URL("https://acme.com")),
    "https://acme.com/a.png",
  );
  assert.strictEqual(
    resolveMetadataURL(new URL("https://x.io/a.png"), "https://acme.com"),
    "https://x.io/a.png",
  );
});

// A bad base must not silently drop the image entirely.
void test("resolveMetadataURL falls back to the raw value on a malformed base", () => {
  assert.strictEqual(resolveMetadataURL("/og.png", "not a url"), "/og.png");
});

void test("renderMetadataTags resolves og/twitter images and canonical against metadataBase", () => {
  const out = renderMetadataTags({
    metadataBase: "https://acme.com",
    alternates: { canonical: "/post/1" },
    openGraph: { url: "/post/1", images: ["/og.png"] },
    twitter: { images: [{ url: "/tw.png" }] },
  });
  assert.ok(out.includes('href="https://acme.com/post/1"'), out);
  assert.ok(out.includes('property="og:url" content="https://acme.com/post/1"'), out);
  assert.ok(out.includes('property="og:image" content="https://acme.com/og.png"'), out);
  assert.ok(out.includes('name="twitter:image" content="https://acme.com/tw.png"'), out);
});

void test("renderMetadataTags leaves relative URLs relative when no metadataBase is set", () => {
  const out = renderMetadataTags({ openGraph: { images: ["/og.png"] } });
  assert.ok(out.includes('content="/og.png"'), out);
});

// --- bugs and hardening ------------------------------------------------------

// Bug: template.replace("%s", title) expanded `$&`, `$'` and `$$` in the
// user's title, so "Save $$ now" rendered as "Save $ now".
void test("a parent template inserts a title containing $ patterns verbatim", () => {
  const parent = { title: { template: "%s | Shop" } };
  for (const t of ["Save $$ now", "$& and $' and $`", "$1"]) {
    assert.strictEqual(titleText(mergeMetadata(parent, { title: t })["title"]), `${t} | Shop`);
  }
});

// generateMetadata failures used to vanish without a trace.
void test("resolveMetadata logs a throwing generateMetadata", async () => {
  /** @type {unknown[][]} */
  const logged = [];
  const orig = console.error;
  console.error = (/** @type {unknown[]} */ ...args) => {
    logged.push(args);
  };
  try {
    await resolveMetadata([
      {
        generateMetadata() {
          throw new RangeError("upstream down");
        },
      },
    ]);
  } finally {
    console.error = orig;
  }
  assert.strictEqual(logged.length, 1);
  assert.ok(logged[0]?.some((a) => a instanceof RangeError));
});

// Next types images and icons as string | URL; URL objects used to be dropped.
void test("renderMetadataTags renders URL objects for images, icons and canonical", () => {
  const out = renderMetadataTags({
    alternates: { canonical: new URL("https://acme.com/c") },
    openGraph: { images: new URL("https://acme.com/og.png") },
    twitter: { images: [new URL("https://acme.com/tw.png")] },
    icons: new URL("https://acme.com/favicon.ico"),
  });
  assert.ok(out.includes('<link rel="canonical" href="https://acme.com/c">'), out);
  assert.ok(out.includes('property="og:image" content="https://acme.com/og.png"'), out);
  assert.ok(out.includes('name="twitter:image" content="https://acme.com/tw.png"'), out);
  assert.ok(out.includes('<link rel="icon" href="https://acme.com/favicon.ico">'), out);
});

// Values of the wrong type used to render as content="[object Object]".
void test("renderMetadataTags skips values with no text form", () => {
  const out = renderMetadataTags({
    description: { nested: true },
    themeColor: [{ media: "(prefers-color-scheme: dark)", color: "#000" }],
    openGraph: { title: ["a"], type: true },
  });
  assert.strictEqual(out, "");
});

// Every attribute that carries app/user data must be escaped where it is
// written, not only <title> and description.
void test("renderMetadataTags escapes quote break-outs in every attribute", () => {
  const evil = 'x"><script>alert(1)</script>';
  const out = renderMetadataTags({
    title: evil,
    keywords: [evil],
    authors: [{ name: evil }],
    alternates: { canonical: `https://a.io/${evil}` },
    openGraph: { title: evil, siteName: evil, images: [{ url: `https://a.io/${evil}`, alt: evil }] },
    twitter: { title: evil, site: evil, images: [`https://a.io/${evil}`] },
    icons: { icon: `/${evil}`, apple: [{ url: `/${evil}` }] },
  });
  assert.ok(!out.includes("<script"), out);
  // A raw quote after the payload's "x" is fine only in <title> text; in an
  // attribute it would end the value.
  assert.strictEqual(out.split('x"').length - 1, 1, out);
  assert.ok(out.startsWith('<title>x"&gt;&lt;script'), out);
  assert.strictEqual(out.split("x&quot;&gt;&lt;script").length - 1, 12, out);
});

void test("renderMetadataTags renders authors as a single object or a list", () => {
  assert.strictEqual(
    renderMetadataTags({ authors: { name: "Ada" } }),
    '<meta name="author" content="Ada">',
  );
  assert.strictEqual(
    renderMetadataTags({ authors: [{ name: "Ada" }, "not-an-object", { url: "x" }] }),
    '<meta name="author" content="Ada">',
  );
});

void test("resolveMetadataURL returns undefined for missing or non-text values", () => {
  assert.strictEqual(resolveMetadataURL(undefined, "https://a.io"), undefined);
  assert.strictEqual(resolveMetadataURL(null, "https://a.io"), undefined);
  assert.strictEqual(resolveMetadataURL({ url: "/x" }, "https://a.io"), undefined);
});

void test("resolveMetadata skips non-object modules and non-object metadata", async () => {
  const got = await resolveMetadata(["str", 1, { metadata: "nope" }, { generateMetadata: () => 5 }]);
  assert.deepStrictEqual(got, {});
});
