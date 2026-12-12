"use client";

import { useActionState } from "react";
import { checkAction, type CheckState } from "./actions";
import { buttonPrimary, input } from "@/lib/lab/ui";

const EXAMPLES = ["Server Actions", "native sharp", "revalidateTag", "eval() in a route handler"];

export function VerdictBadge({ verdict, size = "sm" }: { verdict: "Supported" | "Not supported"; size?: "sm" | "lg" }) {
  const ok = verdict === "Supported";
  const tone = ok
    ? "border-emerald-500/40 bg-emerald-500/10 text-emerald-300"
    : "border-rose-500/40 bg-rose-500/10 text-rose-300";
  const scale = size === "lg" ? "px-4 py-2 text-lg" : "px-2 py-0.5 text-[11px]";
  return (
    <span className={`inline-flex items-center gap-1.5 rounded-full border font-semibold ${tone} ${scale}`}>
      <span aria-hidden>{ok ? "✓" : "✕"}</span>
      {verdict}
    </span>
  );
}

export default function Checker() {
  const [state, action, pending] = useActionState<CheckState, FormData>(checkAction, {});

  return (
    <form action={action} className="space-y-3">
      <label htmlFor="question" className="sr-only">
        Next.js feature or library
      </label>
      <input
        id="question"
        name="question"
        list="question-examples"
        maxLength={300}
        required
        placeholder="e.g. Server Actions, native sharp, i18n…"
        defaultValue={state.question}
        className={`${input} py-3 text-base sm:text-sm`}
      />
      <datalist id="question-examples">
        {EXAMPLES.map((e) => (
          <option key={e} value={e} />
        ))}
      </datalist>
      <button type="submit" disabled={pending} className={`${buttonPrimary} w-full sm:w-auto py-3 sm:py-2 px-5 text-sm`}>
        {pending ? "Checking…" : "Check"}
      </button>

      <div aria-live="polite" className="min-h-14 pt-2">
        {state.error && <p className="text-xs font-mono text-rose-400">{state.error}</p>}
        {state.verdict && !pending && (
          <div className="flex flex-wrap items-center gap-3">
            <VerdictBadge verdict={state.verdict} size="lg" />
            <span className="text-xs text-surface-400 break-words">for “{state.question}”</span>
          </div>
        )}
      </div>
    </form>
  );
}
