// Streams a user's file from R2. Lives under /app/* so the edge guard checks
// the session first; ownership is checked again here against D1.

import { binding } from "@/lib/lab/env";
import { getSessionUser } from "@/lib/lab/session";

export const dynamic = "force-dynamic";

// Types a browser could execute as active content on our origin are always
// downloaded rather than rendered inline.
const INLINE_SAFE = /^(image\/(png|jpeg|gif|webp|avif)|text\/plain|application\/pdf|audio\/|video\/)/;

export async function GET(_request: Request, { params }: { params: Promise<{ id: string }> }) {
  const user = await getSessionUser();
  if (!user) return new Response("Unauthorized", { status: 401 });

  const { id } = await params;
  const row = await binding("DB")
    .prepare("SELECT r2_key, name, content_type FROM lab_files WHERE id = ? AND user_id = ?")
    .bind(id, user.sub)
    .first<{ r2_key: string; name: string; content_type: string }>();
  if (!row) return new Response("Not found", { status: 404 });

  const object = await binding("UPLOADS").get(row.r2_key);
  if (!object) return new Response("Not found in R2", { status: 404 });

  const inline = INLINE_SAFE.test(row.content_type);
  return new Response(object.body, {
    headers: {
      "content-type": inline ? row.content_type : "application/octet-stream",
      "content-length": String(object.size),
      "content-disposition": `${inline ? "inline" : "attachment"}; filename*=UTF-8''${encodeURIComponent(row.name)}`,
      "cache-control": "private, no-store",
      "x-content-type-options": "nosniff",
    },
  });
}
