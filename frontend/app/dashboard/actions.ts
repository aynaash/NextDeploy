"use server";

import { revalidatePath } from "next/cache";
import { AI_MODEL, binding, errorMessage, newId } from "@/lib/lab/env";
import { getDashboardUser } from "@/lib/dashboard/session";
import { quotaError, usageFor } from "@/lib/dashboard/limits";
import { VERDICT_SYSTEM_PROMPT, toVerdict } from "@/lib/dashboard/verdict.mjs";

export interface CheckState {
  question?: string;
  verdict?: "Supported" | "Not supported";
  error?: string;
}

const MAX_QUESTION = 300;

export async function checkAction(_prev: CheckState, formData: FormData): Promise<CheckState> {
  const user = await getDashboardUser();
  if (!user) return { error: "Your session ended. Sign in again." };

  const question = String(formData.get("question") ?? "").trim().slice(0, MAX_QUESTION);
  if (!question) return { error: "Ask about a Next.js feature or library." };

  try {
    const refused = quotaError(await usageFor(user.id));
    if (refused) return { question, error: refused };

    const out = (await binding("AI").run(AI_MODEL, {
      messages: [
        { role: "system", content: VERDICT_SYSTEM_PROMPT },
        { role: "user", content: question },
      ],
      max_tokens: 4,
      temperature: 0,
    })) as { response?: string };
    const verdict = toVerdict(out.response);

    await binding("DB")
      .prepare("INSERT INTO dashboard_checks (id, user_id, question, verdict, created_at) VALUES (?, ?, ?, ?, ?)")
      .bind(newId(), user.id, question, verdict, Date.now())
      .run();
    revalidatePath("/dashboard");
    return { question, verdict };
  } catch (err) {
    return { question, error: `Check failed: ${errorMessage(err)}` };
  }
}
