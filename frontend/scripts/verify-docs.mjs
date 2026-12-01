// Checks the docs against the code. Every check here is mechanical: the facts
// come from tools/docfacts (config keys from the Go structs, commands and flags
// from the cobra tree, MCP tool names from the MCP server), and the docs either
// match them or they don't.
//
//   npm run docs:verify              # human report, exits 1 on errors
//   npm run docs:verify -- --json    # machine-readable findings
//   npm run docs:verify -- --facts facts.json   # skip `go run` (e.g. in CI)
//
// What it checks:
//   config   nextdeploy.yml keys in YAML samples and in inline `a.b.c` code
//   command  `nextdeploy <sub>` commands and their --flags
//   mcp      nextdeploy_* MCP tool names
//   source   frontmatter sourceRef paths exist in the repo
//   link     /docs/... links point at a page that exists
//
// Claims that need reading the code (defaults, behaviour, numbers) are out of
// scope here and need checking by hand against the code.

import fs from "node:fs";
import path from "node:path";
import { execFileSync } from "node:child_process";
import { fileURLToPath } from "node:url";
import matter from "gray-matter";
import * as yaml from "js-yaml";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const frontendDir = path.resolve(__dirname, "..");
const repoRoot = path.resolve(frontendDir, "..");
const docsDir = path.join(frontendDir, "content", "docs");
const extraFiles = [path.join(frontendDir, "app", "docs", "page.tsx")];

const args = process.argv.slice(2);
const asJson = args.includes("--json");
const noFail = args.includes("--no-fail");
const factsArg = args.includes("--facts") ? args[args.indexOf("--facts") + 1] : null;

// ---------- facts ----------

function loadFacts() {
  const raw = factsArg
    ? fs.readFileSync(factsArg, "utf8")
    : execFileSync("go", ["run", "./tools/docfacts"], {
        cwd: repoRoot,
        encoding: "utf8",
        stdio: ["ignore", "pipe", "inherit"],
      });
  return JSON.parse(raw);
}

const facts = loadFacts();
const configKeys = new Set(facts.configKeys);
const openKeys = facts.openKeys;
const configRoots = new Set(facts.configKeys.map((k) => k.split(/[.[]/)[0]));
const mcpTools = new Set(facts.mcpTools);
const commands = new Map(facts.commands.map((c) => [c.path, c]));

// "serverless.cloudflare.environments.staging.domain" -> matches
// "serverless.cloudflare.environments.*.domain"
function configKeyExists(key) {
  if (configKeys.has(key)) return true;
  const parts = key.split(".");
  // try replacing segments with "*" (map keys), left to right
  const tryMatch = (i, acc) => {
    if (i === parts.length) return configKeys.has(acc.join("."));
    return (
      tryMatch(i + 1, [...acc, parts[i]]) ||
      (i > 0 && tryMatch(i + 1, [...acc, "*" + (parts[i].endsWith("[]") ? "[]" : "")]))
    );
  };
  if (parts.length <= 8 && tryMatch(0, [])) return true;
  // anything below an open (free-form map) key is allowed
  const norm = key.replace(/\.[^.[\]]+/g, (m) => m); // keep as is
  return openKeys.some((o) => norm === o || norm.startsWith(o + ".") || norm.startsWith(o + "["));
}

// ---------- findings ----------

const findings = [];
function report(file, line, kind, severity, message) {
  findings.push({ file: path.relative(repoRoot, file), line, kind, severity, message });
}

// ---------- doc slugs ----------

function listDocs(dir) {
  const out = [];
  for (const e of fs.readdirSync(dir, { withFileTypes: true })) {
    const p = path.join(dir, e.name);
    if (e.isDirectory()) out.push(...listDocs(p));
    else if (e.name.endsWith(".md")) out.push(p);
  }
  return out;
}
const docFiles = listDocs(docsDir);
const docSlugs = new Set(
  docFiles.map((f) => "/docs/" + path.relative(docsDir, f).replace(/\.md$/, "").split(path.sep).join("/")),
);
docSlugs.add("/docs");

function appRouteExists(href) {
  const seg = href.split(/[?#]/)[0].replace(/\/$/, "");
  if (seg === "" || seg === "/") return true;
  const dir = path.join(frontendDir, "app", ...seg.split("/").filter(Boolean));
  return ["page.tsx", "page.ts", "page.mdx", "route.ts"].some((f) => fs.existsSync(path.join(dir, f)));
}

function checkLink(file, line, href) {
  const clean = href.split(/[?#]/)[0].replace(/\/$/, "");
  if (clean.startsWith("/docs")) {
    if (!docSlugs.has(clean) && !appRouteExists(clean)) report(file, line, "link", "error", `Link to ${href} goes nowhere: there is no page at ${clean}.`);
  }
}

// ---------- config keys ----------

function flatten(node, prefix, out) {
  if (Array.isArray(node)) {
    for (const item of node) flatten(item, prefix + "[]", out);
  } else if (node && typeof node === "object") {
    for (const [k, v] of Object.entries(node)) {
      const p = prefix ? `${prefix}.${k}` : k;
      out.push(p);
      flatten(v, p, out);
    }
  }
  return out;
}

// A YAML snippet may be a whole nextdeploy.yml or a piece of one (e.g. starting
// at `cloudflare:`). Find the prefix that places its top-level keys inside the
// config; if none does, it's some other YAML (GitHub Actions, compose, ...).
function placeSnippet(doc) {
  const top = Object.keys(doc);
  const rootHits = top.filter((k) => configRoots.has(k)).length;
  if (rootHits > 0 && rootHits >= top.length / 2) return "";
  const prefixes = new Map();
  for (const k of facts.configKeys) {
    for (const t of top) {
      if (k.endsWith("." + t)) {
        const pre = k.slice(0, -(t.length + 1));
        prefixes.set(pre, (prefixes.get(pre) || new Set()).add(t));
      }
    }
  }
  let best = null;
  for (const [pre, hits] of prefixes) {
    if (hits.size >= Math.max(1, top.length / 2) && (!best || hits.size > best.hits)) best = { pre, hits: hits.size };
  }
  return best ? best.pre : null;
}

function checkYamlBlock(file, startLine, body) {
  if (/\{\{/.test(body)) return; // a Go/Helm template, not literal YAML (${VAR} values are fine)
  let doc;
  try {
    doc = yaml.load(body);
  } catch {
    return;
  }
  if (!doc || typeof doc !== "object" || Array.isArray(doc)) return;
  const prefix = placeSnippet(doc);
  if (prefix === null) return;
  const lines = body.split("\n");
  for (const rel of flatten(doc, "", [])) {
    const key = prefix ? `${prefix}.${rel}` : rel;
    if (configKeyExists(key)) continue;
    const last = rel.split(".").pop().replace(/\[\]$/, "");
    // only report the first unknown segment, not everything under it
    const parent = key.slice(0, key.lastIndexOf("."));
    if (parent && !configKeyExists(parent) && parent.includes(".")) continue;
    const idx = lines.findIndex((l) => new RegExp(`^\\s*-?\\s*${last.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")}\\s*:`).test(l));
    report(file, startLine + 1 + Math.max(0, idx), "config", "error", `\`${key}\` is not a nextdeploy.yml key (checked against shared/config/types.go).`);
  }
}

const inlineKeyRe = /`([a-z_]+(?:\[\])?(?:\.[A-Za-z0-9_*<>-]+(?:\[\])?)+)`/g;
function checkInlineKeys(file, lineNo, text) {
  for (const m of text.matchAll(inlineKeyRe)) {
    const key = m[1].replace(/<[^>]+>/g, "*");
    const root = key.split(/[.[]/)[0];
    if (!configRoots.has(root)) continue;
    if (/\.(json|ya?ml|ts|tsx|js|mjs|md|go|sh|env|lock)$/.test(key)) continue; // a file name
    if (/\.(com|org|net|io|dev|app|co|sh|xyz)$|example/.test(key)) continue; // a hostname
    if (key.endsWith(".*")) continue; // a "section" heading like `serverless.*`
    if (!configKeyExists(key)) report(file, lineNo, "config", "error", `\`${m[1]}\` is not a nextdeploy.yml key (checked against shared/config/types.go).`);
  }
}

// ---------- CLI commands ----------

function childOf(parentPath, word) {
  for (const c of commands.values()) {
    const parts = c.path.split(" ");
    const name = parts.pop();
    if (parts.join(" ") !== parentPath) continue;
    if (name === word || (c.aliases || []).includes(word)) return c;
  }
  return null;
}

function checkCommand(file, lineNo, segment, strict = true) {
  const words = segment.trim().split(/\s+/);
  if (words[0] !== "nextdeploy") return;
  let cur = commands.get("nextdeploy");
  let i = 1;
  for (; i < words.length; i++) {
    const w = words[i];
    if (w.startsWith("-") || /[<>[\]{}$"'`/|]/.test(w)) break; // flags, placeholders, "set/get/list" shorthand
    const next = childOf(cur.path, w);
    if (next) {
      cur = next;
      continue;
    }
    if (cur.hasSubs && !cur.runnable) {
      report(file, lineNo, "command", "error", `\`${cur.path} ${w}\` is not a command. \`${cur.path}\` has no subcommand "${w}".`);
      return;
    }
    if (cur.path === "nextdeploy") {
      if (!strict) return;
      report(file, lineNo, "command", "error", `\`nextdeploy ${w}\` is not a command.`);
      return;
    }
    break; // a positional argument
  }
  const known = new Set(cur.flags);
  for (const w of words.slice(i)) {
    if (w === "--") break;
    if (!/^--?[A-Za-z]/.test(w)) continue;
    const flag = w.split("=")[0].replace(/[,.;:)]+$/, "");
    if (!known.has(flag)) report(file, lineNo, "command", "error", `\`${cur.path}\` has no flag \`${flag}\`.`);
  }
}

function checkCommandsInLine(file, lineNo, text, inCode) {
  if (/^\s*[-*] \[ \]/.test(text)) return; // an unchecked roadmap item describes a command that doesn't exist yet
  const candidates = [];
  if (inCode) candidates.push(text.replace(/^\s*(\$|>|#)\s+/, ""));
  for (const m of text.matchAll(/`(nextdeploy [^`]+)`/g)) candidates.push(m[1]);
  for (const c of candidates) {
    for (const seg of c.split(/&&|\|\||;|\|/)) {
      const s = seg.replace(/#.*$/, "").trim();
      if (s.startsWith("nextdeploy ")) checkCommand(file, lineNo, s, file.endsWith(".md"));
    }
  }
}

// ---------- MCP tools ----------

// Only prose mentions in inline code count as MCP tool claims. Code samples
// also contain Prometheus metric names and event types with the same prefix.
function checkMcp(file, lineNo, text) {
  if (/metric|prometheus|# (HELP|TYPE)/i.test(text)) return;
  if (!file.endsWith(".md") && !/mcp|tool/i.test(text)) return;
  for (const m of text.matchAll(/`(nextdeploy_[a-z_]+)`|\b(nextdeploy_[a-z_]+)\b(?=[^`]*\btool)/g)) {
    const name = m[1] || m[2];
    if (!mcpTools.has(name)) report(file, lineNo, "mcp", "error", `MCP tool \`${name}\` does not exist. The server registers: ${[...mcpTools].join(", ")}.`);
  }
}

// ---------- per file ----------

function checkFile(file) {
  const raw = fs.readFileSync(file, "utf8");
  const lines = raw.split("\n");
  const isMd = file.endsWith(".md");

  if (isMd) {
    const fm = matter(raw).data || {};
    if (fm.sourceRef) {
      for (const ref of String(fm.sourceRef).split(",").map((s) => s.trim()).filter(Boolean)) {
        const p = ref.replace(/[*].*$/, "").replace(/#.*$/, "");
        if (!fs.existsSync(path.join(repoRoot, p))) report(file, 1, "source", "error", `sourceRef \`${ref}\` does not exist in the repo.`);
      }
    }
    for (const r of fm.related || []) if (r && r.href) checkLink(file, 1, r.href);
  }

  let fence = null; // { lang, start, body: [] }
  let inFrontmatter = isMd && lines[0] === "---";
  lines.forEach((line, idx) => {
    const lineNo = idx + 1;
    if (inFrontmatter) {
      if (idx > 0 && line === "---") inFrontmatter = false;
      return;
    }
    const fenceMatch = line.match(/^\s*```(\w*)/);
    if (fenceMatch) {
      if (!fence) {
        fence = { lang: fenceMatch[1].toLowerCase(), start: lineNo, body: [] };
      } else {
        if (fence.lang === "yaml" || fence.lang === "yml") checkYamlBlock(file, fence.start, fence.body.join("\n"));
        fence = null;
      }
      return;
    }
    if (fence) {
      fence.body.push(line);
      if (fence.lang !== "mermaid") checkCommandsInLine(file, lineNo, line, ["bash", "sh", "shell", "console", "zsh", ""].includes(fence.lang));
      return;
    }
    checkInlineKeys(file, lineNo, line);
    checkCommandsInLine(file, lineNo, line, !isMd && /^\s*(\$ )?nextdeploy /.test(line));
    checkMcp(file, lineNo, line);
    for (const m of line.matchAll(/\]\((\/docs[^)\s]*)\)|href=["'{`]+(\/docs[^"'`}\s]*)/g)) checkLink(file, lineNo, m[1] || m[2]);
  });
}

for (const f of [...docFiles, ...extraFiles]) if (fs.existsSync(f)) checkFile(f);

// ---------- output ----------

const errors = findings.filter((f) => f.severity === "error");
if (asJson) {
  process.stdout.write(JSON.stringify({ findings, facts: { configKeys: configKeys.size, commands: commands.size, mcpTools: mcpTools.size } }, null, 2) + "\n");
} else {
  const byFile = new Map();
  for (const f of findings) byFile.set(f.file, [...(byFile.get(f.file) || []), f]);
  for (const [file, list] of [...byFile].sort()) {
    console.log(`\n${file}`);
    for (const f of list.sort((a, b) => a.line - b.line)) console.log(`  ${String(f.line).padStart(4)}  ${f.kind.padEnd(7)} ${f.message}`);
  }
  const kinds = {};
  for (const f of findings) kinds[f.kind] = (kinds[f.kind] || 0) + 1;
  console.log(
    `\nChecked ${docFiles.length + extraFiles.length} files against ${configKeys.size} config keys, ${commands.size} commands and ${mcpTools.size} MCP tools.`,
  );
  console.log(findings.length ? `${findings.length} problems: ${Object.entries(kinds).map(([k, n]) => `${n} ${k}`).join(", ")}.` : "No problems found.");
}
process.exit(errors.length && !noFail ? 1 : 0);
