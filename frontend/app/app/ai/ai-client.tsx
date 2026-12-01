"use client";

import { useActionState, useRef, useState } from "react";
import { askAction, type AskState } from "./actions";
import { buttonGhost, buttonPrimary, card, input } from "@/lib/lab/ui";

/** Parses Workers AI SSE chunks: lines of `data: {"response":"…"}` ending with `data: [DONE]`. */
function parseSSE(buffer: string): { tokens: string; rest: string; done: boolean } {
  const lines = buffer.split("\n");
  const rest = lines.pop() ?? "";
  let tokens = "";
  let done = false;
  for (const line of lines) {
    const trimmed = line.trim();
    if (!trimmed.startsWith("data:")) continue;
    const payload = trimmed.slice(5).trim();
    if (payload === "[DONE]") {
      done = true;
      continue;
    }
    try {
      const json = JSON.parse(payload) as { response?: string };
      if (json.response) tokens += json.response;
    } catch {
      // Partial or non-JSON line: ignore.
    }
  }
  return { tokens, rest, done };
}

function StreamPanel() {
  const [prompt, setPrompt] = useState("Explain what a Cloudflare Worker is to a backend engineer.");
  const [output, setOutput] = useState("");
  const [status, setStatus] = useState<"idle" | "streaming" | "error">("idle");
  const [error, setError] = useState<string | null>(null);
  const [firstTokenMs, setFirstTokenMs] = useState<number | null>(null);
  const abortRef = useRef<AbortController | null>(null);

  async function run() {
    abortRef.current?.abort();
    const controller = new AbortController();
    abortRef.current = controller;
    setOutput("");
    setError(null);
    setFirstTokenMs(null);
    setStatus("streaming");
    const started = performance.now();

    try {
      const res = await fetch("/app/ai/stream", {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: JSON.stringify({ prompt }),
        signal: controller.signal,
      });
      if (!res.ok || !res.body) {
        const body = await res.text();
        throw new Error(`${res.status}: ${body.slice(0, 300)}`);
      }
      const reader = res.body.pipeThrough(new TextDecoderStream()).getReader();
      let buffer = "";
      let gotFirst = false;
      for (;;) {
        const { value, done } = await reader.read();
        if (done) break;
        const parsed = parseSSE(buffer + value);
        buffer = parsed.rest;
        if (parsed.tokens) {
          if (!gotFirst) {
            gotFirst = true;
            setFirstTokenMs(Math.round(performance.now() - started));
          }
          setOutput((prev) => prev + parsed.tokens);
        }
        if (parsed.done) break;
      }
      setStatus("idle");
    } catch (err) {
      if (controller.signal.aborted) return setStatus("idle");
      setError(err instanceof Error ? err.message : String(err));
      setStatus("error");
    }
  }

  return (
    <section className={`${card} space-y-3`}>
      <div className="flex items-baseline justify-between">
        <h2 className="text-sm font-semibold text-white">Streaming route handler</h2>
        <code className="text-[11px] text-surface-500">POST /app/ai/stream</code>
      </div>
      <textarea value={prompt} onChange={(e) => setPrompt(e.target.value)} rows={3} maxLength={2000} className={input} />
      <div className="flex items-center gap-2">
        <button type="button" onClick={run} disabled={status === "streaming" || !prompt.trim()} className={buttonPrimary}>
          {status === "streaming" ? "Streaming…" : "Stream answer"}
        </button>
        {status === "streaming" && (
          <button type="button" onClick={() => abortRef.current?.abort()} className={buttonGhost}>Stop</button>
        )}
        {firstTokenMs !== null && (
          <span className="text-[11px] font-mono text-surface-500">first token {firstTokenMs} ms</span>
        )}
      </div>
      {error && <p className="text-xs font-mono text-rose-400 break-words">{error}</p>}
      {(output || status === "streaming") && (
        <div className="min-h-16 p-3 rounded-lg bg-surface-950 border border-surface-800 text-sm text-surface-100 whitespace-pre-wrap">
          {output}
          {status === "streaming" && <span className="inline-block w-1.5 h-4 ml-0.5 align-middle bg-brand-400 animate-pulse" />}
        </div>
      )}
    </section>
  );
}

function ActionPanel() {
  const [state, action, pending] = useActionState<AskState, FormData>(askAction, {});
  return (
    <form action={action} className={`${card} space-y-3`}>
      <div className="flex items-baseline justify-between">
        <h2 className="text-sm font-semibold text-white">Server action</h2>
        <code className="text-[11px] text-surface-500">askAction()</code>
      </div>
      <textarea name="prompt" rows={3} maxLength={2000} defaultValue="Give me three names for a deploy tool." className={input} />
      <div className="flex items-center gap-3">
        <button type="submit" disabled={pending} className={buttonPrimary}>
          {pending ? "Thinking…" : "Ask"}
        </button>
        {state.ms !== undefined && <span className="text-[11px] font-mono text-surface-500">{state.ms} ms</span>}
      </div>
      {state.error && <p className="text-xs font-mono text-rose-400 break-words">{state.error}</p>}
      {state.answer && (
        <div className="p-3 rounded-lg bg-surface-950 border border-surface-800 text-sm text-surface-100 whitespace-pre-wrap">
          {state.answer}
        </div>
      )}
    </form>
  );
}

export default function AiClient() {
  return (
    <div className="grid lg:grid-cols-2 gap-6 items-start">
      <StreamPanel />
      <ActionPanel />
    </div>
  );
}
