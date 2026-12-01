"use server";

import { AI_MODEL, binding, errorMessage } from "@/lib/lab/env";
import { requireUser } from "@/lib/lab/session";

export interface AskState {
  prompt?: string;
  answer?: string;
  ms?: number;
  error?: string;
}

const MAX_PROMPT = 2000;

/** Non-streaming Workers AI call from a server action. */
export async function askAction(_prev: AskState, formData: FormData): Promise<AskState> {
  await requireUser("/app/ai");
  const prompt = String(formData.get("prompt") ?? "").trim().slice(0, MAX_PROMPT);
  if (!prompt) return { error: "Enter a prompt." };

  const started = Date.now();
  try {
    const out = (await binding("AI").run(AI_MODEL, {
      messages: [
        { role: "system", content: "You are a concise assistant. Answer in under 120 words." },
        { role: "user", content: prompt },
      ],
      max_tokens: 300,
    })) as { response?: string };
    return { prompt, answer: out.response?.trim() || "(empty response)", ms: Date.now() - started };
  } catch (err) {
    return { prompt, error: errorMessage(err) };
  }
}
