// Queue consumer logic for the lab's JOBS queue. Called from
// app/api/queue/[queue]/route.ts, which NextDeploy's Worker `queue()` handler
// invokes with an internal token (external requests to /api/queue/* get 403).

import { AI_MODEL, binding, errorMessage, type LabJobMessage } from "./env";

export const MAX_ATTEMPTS = 3;

interface JobRow {
  id: string;
  user_id: string;
  kind: string;
  input: string | null;
  status: string;
}

async function sha256Hex(text: string): Promise<string> {
  const buf = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(text));
  return Array.from(new Uint8Array(buf), (b) => b.toString(16).padStart(2, "0")).join("");
}

async function run(job: JobRow): Promise<string> {
  if (job.kind === "echo") {
    const input = job.input ?? "";
    return `processed by queue consumer · sha256=${(await sha256Hex(input)).slice(0, 16)} · ${input.length} chars`;
  }
  if (job.kind === "summarize") {
    const note = await binding("DB")
      .prepare("SELECT body FROM lab_notes WHERE id = ? AND user_id = ?")
      .bind(job.input, job.user_id)
      .first<{ body: string }>();
    if (!note) return "note no longer exists";
    const out = (await binding("AI").run(AI_MODEL, {
      messages: [
        { role: "system", content: "Summarize the user's note in one short sentence." },
        { role: "user", content: note.body },
      ],
      max_tokens: 120,
    })) as { response?: string };
    return out.response?.trim() || "(empty AI response)";
  }
  throw new Error(`unknown job kind ${job.kind}`);
}

export type MessageOutcome = { ack: true } | { ack: false; delaySeconds: number };

/** Processes one queue message. Never throws: returns ack or retry. */
export async function processJobMessage(msg: LabJobMessage, attempts: number): Promise<MessageOutcome> {
  const db = binding("DB");
  let job: JobRow | null;
  try {
    job = await db
      .prepare("SELECT id, user_id, kind, input, status FROM lab_jobs WHERE id = ?")
      .bind(msg.jobId)
      .first<JobRow>();
  } catch {
    // A D1 error is not a missing row: retry, or the job stays queued forever.
    return { ack: false, delaySeconds: 5 * attempts };
  }

  // Deleted or already finished (redelivery): ack so it isn't retried forever.
  if (!job || job.status !== "queued") return { ack: true };

  try {
    const result = await run(job);
    await db
      .prepare("UPDATE lab_jobs SET status = 'done', result = ?, attempts = ?, completed_at = ? WHERE id = ?")
      .bind(result, attempts, Date.now(), job.id)
      .run();
    return { ack: true };
  } catch (err) {
    const final = attempts >= MAX_ATTEMPTS;
    await db
      .prepare("UPDATE lab_jobs SET status = ?, result = ?, attempts = ?, completed_at = ? WHERE id = ?")
      .bind(final ? "failed" : "queued", errorMessage(err), attempts, final ? Date.now() : null, job.id)
      .run()
      .catch(() => undefined);
    return final ? { ack: true } : { ack: false, delaySeconds: 5 * attempts };
  }
}
