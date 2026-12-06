#!/usr/bin/env node
// Review every line of code changed today, in the browser.
//
//   node scripts/review-today.mjs              # changes since midnight, opens the page
//   node scripts/review-today.mjs --since "2 days ago"
//   node scripts/review-today.mjs --out review.html --no-open
//
// "Changed today" = the diff from the last commit before --since (midnight by
// default) to the working tree, so it covers today's commits plus staged and
// unstaged edits, plus untracked files modified since then. Nothing leaves your
// machine: the page is one static HTML file written to your temp folder.

import { execFileSync, spawn } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";

const args = process.argv.slice(2);
const opt = (name, fallback) => (args.includes(name) ? args[args.indexOf(name) + 1] : fallback);
const since = opt("--since", "midnight");
const noOpen = args.includes("--no-open");

const git = (...a) => execFileSync("git", a, { encoding: "utf8", maxBuffer: 512 * 1024 * 1024 });
const root = git("rev-parse", "--show-toplevel").trim();
process.chdir(root);

// ---------- what changed ----------

const EMPTY_TREE = "4b825dc642cb6eb9a060e54bf8d69288fbee4904";
let base = git("rev-list", "-1", `--before=${since}`, "HEAD").trim();
const commits = git("log", `--since=${since}`, "--format=%h%x09%an%x09%ar%x09%s")
  .split("\n").filter(Boolean)
  .map((l) => { const [hash, author, when, subject] = l.split("\t"); return { hash, author, when, subject }; });
if (!base) base = commits.length ? EMPTY_TREE : "HEAD";

const sinceMs = (() => {
  if (since === "midnight") { const d = new Date(); d.setHours(0, 0, 0, 0); return d.getTime(); }
  const t = Date.parse(since);
  return Number.isNaN(t) ? 0 : t;
})();

const MAX_LINE = 2000; // characters shown per line; minified files get cut

function parseDiff(text) {
  const files = [];
  let f = null, h = null, oldNo = 0, newNo = 0;
  for (const line of text.split("\n")) {
    if (line.startsWith("diff --git ")) {
      const m = line.match(/^diff --git a\/(.*) b\/(.*)$/);
      f = { path: m ? m[2] : line, oldPath: m ? m[1] : null, status: "modified", binary: false, hunks: [], add: 0, del: 0 };
      files.push(f); h = null; continue;
    }
    if (!f) continue;
    if (line.startsWith("new file mode")) f.status = "added";
    else if (line.startsWith("deleted file mode")) f.status = "deleted";
    else if (line.startsWith("rename from ")) f.status = "renamed";
    else if (line.startsWith("Binary files ")) f.binary = true;
    else if (line.startsWith("@@")) {
      const m = line.match(/^@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@(.*)$/);
      oldNo = +m[1]; newNo = +m[2];
      h = { header: line, context: (m[3] || "").trim(), lines: [] };
      f.hunks.push(h);
    } else if (h) {
      // "--- a/x" / "+++ b/x" headers only come before a file's first hunk
      // (h is reset at each "diff --git"), so inside a hunk every line is content.
      const c = line[0];
      const text = line.slice(1, MAX_LINE + 1) + (line.length > MAX_LINE + 1 ? " …" : "");
      if (c === "+") { h.lines.push(["+", null, newNo++, text]); f.add++; }
      else if (c === "-") { h.lines.push(["-", oldNo++, null, text]); f.del++; }
      else if (c === " ") h.lines.push([" ", oldNo++, newNo++, text]);
      else if (c === "\\") h.lines.push(["\\", null, null, line]);
    }
  }
  return files;
}

const files = parseDiff(git("diff", "--no-color", "--find-renames", "-U3", base, "--"));

// untracked files touched since `since`
for (const p of git("ls-files", "--others", "--exclude-standard").split("\n").filter(Boolean)) {
  let st;
  try { st = fs.statSync(p); } catch { continue; }
  if (!st.isFile() || st.mtimeMs < sinceMs) continue;
  const f = { path: p, oldPath: null, status: "added", binary: false, untracked: true, hunks: [], add: 0, del: 0 };
  const buf = fs.readFileSync(p);
  if (buf.length > 2 * 1024 * 1024 || buf.subarray(0, 8000).includes(0)) f.binary = true;
  else {
    const lines = buf.toString("utf8").replace(/\n$/, "").split("\n");
    f.hunks.push({ header: `@@ -0,0 +1,${lines.length} @@`, context: "new file", lines: lines.map((t, i) => ["+", null, i + 1, t.length > MAX_LINE ? t.slice(0, MAX_LINE) + " …" : t]) });
    f.add = lines.length;
  }
  files.push(f);
}

files.sort((a, b) => a.path.localeCompare(b.path));
// a cheap fingerprint so "reviewed" resets when a file changes again
for (const f of files) {
  let h = 0;
  for (const hk of f.hunks) for (const l of hk.lines) for (let i = 0; i < l[3].length; i++) h = (h * 31 + l[3].charCodeAt(i)) | 0;
  f.key = `${f.path}#${f.add}-${f.del}-${(h >>> 0).toString(36)}`;
}

const data = {
  repo: path.basename(root),
  branch: git("rev-parse", "--abbrev-ref", "HEAD").trim(),
  since,
  base: base === EMPTY_TREE ? "(empty tree)" : base.slice(0, 7),
  commits,
  generated: new Date().toLocaleString(),
  files,
};

// ---------- page ----------

const json = JSON.stringify(data).replace(/</g, "\\u003c").replace(/[\u2028\u2029]/g, " ");
const html = `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>Review: ${data.repo}, changed since ${since}</title>
<style>
:root{--bg:#1a1917;--panel:#23211e;--line:#2d2a26;--edge:#403c36;--ink:#ece8df;--muted:#9a9384;--amber:#ffb627;--add-bg:rgba(139,175,108,.13);--add:#a9c68e;--del-bg:rgba(229,83,75,.13);--del:#f08c84}
*{box-sizing:border-box}html,body{margin:0;height:100%}
body{background:var(--bg);color:var(--ink);font:14px/1.5 ui-sans-serif,system-ui,-apple-system,sans-serif;display:grid;grid-template-columns:minmax(260px,340px) 1fr;grid-template-rows:auto 1fr}
header{grid-column:1/-1;padding:14px 20px;border-bottom:1px solid var(--line);display:flex;gap:20px;align-items:baseline;flex-wrap:wrap}
h1{font-size:16px;margin:0;font-weight:600}
.meta{color:var(--muted);font-size:13px}
.progress{margin-left:auto;font-size:13px}
.progress b{color:var(--amber)}
aside{border-right:1px solid var(--line);overflow:auto;padding:12px}
input[type=search]{width:100%;padding:7px 10px;border-radius:6px;border:1px solid var(--edge);background:var(--panel);color:var(--ink);font:inherit}
input[type=search]:focus,button:focus-visible,a:focus-visible{outline:2px solid var(--amber);outline-offset:1px}
.opts{display:flex;gap:14px;margin:10px 2px;font-size:13px;color:var(--muted)}
.opts label{display:flex;gap:6px;align-items:center;cursor:pointer}
.list{list-style:none;margin:0;padding:0}
.list li a{display:flex;gap:8px;padding:4px 6px;border-radius:5px;color:var(--ink);text-decoration:none;font-size:13px;align-items:baseline}
.list li a:hover,.list li a.cur{background:var(--panel)}
.list li.done a .name{color:var(--muted);text-decoration:line-through}
.name{flex:1;min-width:0;overflow:hidden;text-overflow:ellipsis;white-space:nowrap;direction:rtl;text-align:left}
.n{font:12px ui-monospace,SFMono-Regular,Menlo,monospace;white-space:nowrap}
.a{color:var(--add)}.d{color:var(--del)}
.tag{font-size:11px;color:var(--muted)}
.commits{margin:14px 2px 0;font-size:12px;color:var(--muted)}
.commits code{color:var(--amber)}
main{overflow:auto;padding:16px 20px 80px}
.file{border:1px solid var(--line);border-radius:8px;margin-bottom:16px;background:var(--panel);overflow:hidden}
.file>.head{position:sticky;top:-16px;z-index:1;display:flex;gap:12px;align-items:center;padding:8px 12px;background:var(--panel);border-bottom:1px solid var(--line)}
.file .path{font:13px ui-monospace,SFMono-Regular,Menlo,monospace;flex:1;min-width:0;overflow-wrap:anywhere}
.file .path small{color:var(--muted)}
.file.done{opacity:.55}
button{font:inherit;font-size:12px;color:var(--ink);background:var(--line);border:1px solid var(--edge);border-radius:5px;padding:3px 9px;cursor:pointer}
button:hover{border-color:var(--muted)}
.rev{display:flex;gap:6px;align-items:center;font-size:13px;cursor:pointer;white-space:nowrap}
table{border-collapse:collapse;width:100%;font:12.5px/1.55 ui-monospace,SFMono-Regular,Menlo,monospace}
td{padding:0 10px;white-space:pre;vertical-align:top}
td.ln{width:1%;text-align:right;color:var(--muted);user-select:none;padding:0 8px}
tr.add{background:var(--add-bg)}tr.add td.code{color:var(--add)}
tr.del{background:var(--del-bg)}tr.del td.code{color:var(--del)}
tr.hunk td{background:var(--bg);color:var(--muted);padding:3px 10px}
td.code{width:100%}
.body{overflow-x:auto}
.note{padding:12px;color:var(--muted);font-size:13px}
.empty{color:var(--muted);padding:40px;text-align:center}
kbd{font:11px ui-monospace,monospace;border:1px solid var(--edge);border-radius:3px;padding:0 4px}
@media (max-width:800px){body{grid-template-columns:1fr;grid-template-rows:auto auto 1fr}aside{max-height:40vh;border-right:0;border-bottom:1px solid var(--line)}}
</style></head><body>
<header>
  <h1>${data.repo} <span class="meta">on ${data.branch}</span></h1>
  <span class="meta" id="summary"></span>
  <span class="progress" id="progress"></span>
</header>
<aside>
  <input type="search" id="q" placeholder="Filter files" aria-label="Filter files">
  <div class="opts">
    <label><input type="checkbox" id="hideDone"> Hide reviewed</label>
    <label><input type="checkbox" id="hideGen" checked> Hide generated</label>
  </div>
  <ul class="list" id="list"></ul>
  <div class="commits" id="commits"></div>
  <p class="commits"><kbd>j</kbd> <kbd>k</kbd> next and previous file, <kbd>x</kbd> mark reviewed</p>
</aside>
<main id="main"></main>
<script id="data" type="application/json">${json}</script>
<script>
const D = JSON.parse(document.getElementById("data").textContent);
const store = "review:" + D.repo;
const done = new Set(JSON.parse(localStorage.getItem(store) || "[]"));
const save = () => localStorage.setItem(store, JSON.stringify([...done]));
const GEN = /(\\.generated\\.|package-lock\\.json|bun\\.lock|\\.lock$|\\.min\\.|__pycache__|\\.pyc$|tsbuildinfo|\\.map$)/;
const BIG = 1500;
const esc = (s) => s.replace(/[&<>]/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;" })[c]);
const $ = (id) => document.getElementById(id);
const sum = (k) => D.files.reduce((n, f) => n + f[k], 0);
$("summary").textContent = D.files.length + " files, +" + sum("add") + " −" + sum("del") + " since " + D.since + " (base " + D.base + ")";
$("commits").innerHTML = D.commits.length
  ? "<b>Commits in range</b><br>" + D.commits.map((c) => "<code>" + c.hash + "</code> " + esc(c.subject) + " <span>(" + esc(c.when) + ")</span>").join("<br>")
  : "No commits in range: everything here is uncommitted.";

let visible = [];
let cur = -1;
function render() {
  const q = $("q").value.toLowerCase();
  visible = D.files.filter((f) => (!q || f.path.toLowerCase().includes(q)) && !($("hideDone").checked && done.has(f.key)) && !($("hideGen").checked && GEN.test(f.path)));
  $("list").innerHTML = visible.map((f, i) =>
    '<li class="' + (done.has(f.key) ? "done" : "") + '"><a href="#f' + i + '" data-i="' + i + '" title="' + esc(f.path) + '"><span class="name">\\u200e' + esc(f.path) + "</span>" +
    (f.status !== "modified" ? '<span class="tag">' + (f.untracked ? "new" : f.status) + "</span>" : "") +
    '<span class="n"><span class="a">+' + f.add + '</span> <span class="d">−' + f.del + "</span></span></a></li>").join("") || '<li class="note">No files match.</li>';
  $("main").innerHTML = visible.map((f, i) => fileHtml(f, i)).join("") || '<div class="empty">Nothing changed since ' + esc(D.since) + ".</div>";
  const n = D.files.filter((f) => done.has(f.key)).length;
  $("progress").innerHTML = "<b>" + n + "</b> of " + D.files.length + " reviewed";
}
function rows(f) {
  let out = "";
  for (const h of f.hunks) {
    out += '<tr class="hunk"><td class="ln"></td><td class="ln"></td><td>' + esc(h.header) + "</td></tr>";
    for (const [t, o, n, s] of h.lines) out += '<tr class="' + (t === "+" ? "add" : t === "-" ? "del" : "") + '"><td class="ln">' + (o ?? "") + '</td><td class="ln">' + (n ?? "") + '</td><td class="code">' + esc(t === "\\\\" ? s : (t === " " ? " " : t) + s) + "</td></tr>";
  }
  return out;
}
function fileHtml(f, i) {
  const big = f.add + f.del > BIG;
  const label = f.status === "renamed" ? esc(f.oldPath) + " → " + esc(f.path) : esc(f.path);
  const body = f.binary ? '<div class="note">Binary file ' + (f.status === "added" ? "added" : "changed") + ". No line diff.</div>"
    : big ? '<div class="note">' + (f.add + f.del) + ' changed lines. <button data-show="' + i + '">Show them</button></div>'
    : '<div class="body"><table>' + rows(f) + "</table></div>";
  return '<section class="file' + (done.has(f.key) ? " done" : "") + '" id="f' + i + '"><div class="head"><span class="path">' + label +
    ' <small>' + (f.untracked ? "untracked, " : "") + f.status + ', <span class="a">+' + f.add + '</span> <span class="d">−' + f.del + "</span></small></span>" +
    '<label class="rev"><input type="checkbox" data-rev="' + i + '"' + (done.has(f.key) ? " checked" : "") + "> Reviewed</label></div>" + body + "</section>";
}
function go(i) {
  if (!visible.length) return;
  cur = Math.max(0, Math.min(visible.length - 1, i));
  document.getElementById("f" + cur).scrollIntoView({ block: "start" });
  document.querySelectorAll(".list a").forEach((a) => a.classList.toggle("cur", +a.dataset.i === cur));
}
function toggle(i) {
  const f = visible[i];
  done.has(f.key) ? done.delete(f.key) : done.add(f.key);
  save();
  const keep = cur;
  render();
  if (keep >= 0 && visible.length) go(Math.min(keep, visible.length - 1));
}
document.addEventListener("click", (e) => {
  const s = e.target.closest("[data-show]");
  if (s) { const i = +s.dataset.show; s.parentElement.outerHTML = '<div class="body"><table>' + rows(visible[i]) + "</table></div>"; return; }
  const a = e.target.closest(".list a");
  if (a) { e.preventDefault(); go(+a.dataset.i); }
});
document.addEventListener("change", (e) => { if (e.target.dataset.rev !== undefined) toggle(+e.target.dataset.rev); });
["q", "hideDone", "hideGen"].forEach((id) => $(id).addEventListener("input", () => { cur = -1; render(); $("main").scrollTop = 0; }));
document.addEventListener("keydown", (e) => {
  if (e.target.tagName === "INPUT" && e.target.type === "search") return;
  if (e.key === "j") go(cur + 1);
  else if (e.key === "k") go(cur - 1);
  else if (e.key === "x" && cur >= 0) toggle(cur);
});
render();
</script></body></html>`;

const out = path.resolve(opt("--out", path.join(os.tmpdir(), `${data.repo}-review-today.html`)));
fs.writeFileSync(out, html);
const add = files.reduce((n, f) => n + f.add, 0), del = files.reduce((n, f) => n + f.del, 0);
console.log(`${files.length} files changed since ${since} (+${add} −${del}). Review page: ${out}`);
if (!noOpen) {
  const cmd = process.platform === "darwin" ? "open" : process.platform === "win32" ? "explorer" : "xdg-open";
  spawn(cmd, [out], { stdio: "ignore", detached: true }).unref();
}
