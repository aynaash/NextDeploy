"use server";

import { revalidatePath } from "next/cache";
import { binding, newId, type LabJobKind } from "@/lib/lab/env";
import { requireUser } from "@/lib/lab/session";

const KINDS: LabJobKind[] = ["echo", "summarize"];

/** Records the job in D1, then hands it to the JOBS queue producer binding. */
export async function enqueueJob(formData: FormData): Promise<void> {
  const user = await requireUser("/app/jobs");
  const kind = String(formData.get("kind")) as LabJobKind;
  if (!KINDS.includes(kind)) throw new Error(`Unknown job kind: ${kind}`);
  const input = String(formData.get("input") ?? "").slice(0, 2000);

  const jobId = newId();
  const db = binding("DB");
  await db
    .prepare("INSERT INTO lab_jobs (id, user_id, kind, input, status, created_at) VALUES (?, ?, ?, ?, 'queued', ?)")
    .bind(jobId, user.sub, kind, input, Date.now())
    .run();

  try {
    await binding("JOBS").send({ jobId, userId: user.sub, kind });
  } catch (err) {
    await db
      .prepare("UPDATE lab_jobs SET status = 'failed', result = ?, completed_at = ? WHERE id = ?")
      .bind(`enqueue failed: ${err instanceof Error ? err.message : String(err)}`, Date.now(), jobId)
      .run();
    throw err;
  }
  revalidatePath("/app/jobs");
}

export async function clearJobs(): Promise<void> {
  const user = await requireUser("/app/jobs");
  await binding("DB").prepare("DELETE FROM lab_jobs WHERE user_id = ?").bind(user.sub).run();
  revalidatePath("/app/jobs");
}
