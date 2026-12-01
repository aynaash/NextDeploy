"use server";

import { revalidatePath } from "next/cache";
import { binding, newId } from "@/lib/lab/env";
import { requireUser } from "@/lib/lab/session";

const MAX_NOTE = 4000;

function readBody(formData: FormData): string {
  const body = String(formData.get("body") ?? "").trim();
  if (!body) throw new Error("Note cannot be empty.");
  return body.slice(0, MAX_NOTE);
}

export async function createNote(formData: FormData): Promise<void> {
  const user = await requireUser("/app/notes");
  const now = Date.now();
  await binding("DB")
    .prepare("INSERT INTO lab_notes (id, user_id, body, created_at, updated_at) VALUES (?, ?, ?, ?, ?)")
    .bind(newId(), user.sub, readBody(formData), now, now)
    .run();
  revalidatePath("/app/notes");
}

export async function updateNote(formData: FormData): Promise<void> {
  const user = await requireUser("/app/notes");
  await binding("DB")
    .prepare("UPDATE lab_notes SET body = ?, updated_at = ? WHERE id = ? AND user_id = ?")
    .bind(readBody(formData), Date.now(), String(formData.get("id")), user.sub)
    .run();
  revalidatePath("/app/notes");
}

export async function deleteNote(formData: FormData): Promise<void> {
  const user = await requireUser("/app/notes");
  await binding("DB")
    .prepare("DELETE FROM lab_notes WHERE id = ? AND user_id = ?")
    .bind(String(formData.get("id")), user.sub)
    .run();
  revalidatePath("/app/notes");
}
