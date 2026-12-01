"use server";

import { revalidatePath } from "next/cache";
import { binding, errorMessage, newId } from "@/lib/lab/env";
import { requireUser } from "@/lib/lab/session";

// Must stay below experimental.serverActions.bodySizeLimit in next.config.mjs.
const MAX_UPLOAD_BYTES = 4 * 1024 * 1024;

export interface UploadState {
  ok?: boolean;
  error?: string;
  name?: string;
}

export async function uploadFile(_prev: UploadState, formData: FormData): Promise<UploadState> {
  const user = await requireUser("/app/files");
  const file = formData.get("file");
  if (!(file instanceof File) || file.size === 0) return { error: "Choose a file to upload." };
  if (file.size > MAX_UPLOAD_BYTES) return { error: "Files must be 4 MB or smaller." };

  const id = newId();
  const r2Key = `lab/${user.sub}/${id}`;
  const name = file.name.slice(0, 200) || "untitled";
  const contentType = file.type || "application/octet-stream";

  try {
    await binding("UPLOADS").put(r2Key, await file.arrayBuffer(), {
      httpMetadata: { contentType },
      customMetadata: { name, owner: user.sub },
    });
    try {
      await binding("DB")
        .prepare("INSERT INTO lab_files (id, user_id, r2_key, name, size, content_type, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)")
        .bind(id, user.sub, r2Key, name, file.size, contentType, Date.now())
        .run();
    } catch (err) {
      // Don't leave an orphaned object when the metadata write fails.
      await binding("UPLOADS").delete(r2Key).catch(() => undefined);
      throw err;
    }
  } catch (err) {
    return { error: `Upload failed: ${errorMessage(err)}` };
  }

  revalidatePath("/app/files");
  return { ok: true, name };
}

export async function deleteFile(formData: FormData): Promise<void> {
  const user = await requireUser("/app/files");
  const db = binding("DB");
  const row = await db
    .prepare("SELECT r2_key FROM lab_files WHERE id = ? AND user_id = ?")
    .bind(String(formData.get("id")), user.sub)
    .first<{ r2_key: string }>();
  if (!row) return;
  await binding("UPLOADS").delete(row.r2_key);
  await db.prepare("DELETE FROM lab_files WHERE r2_key = ?").bind(row.r2_key).run();
  revalidatePath("/app/files");
}
