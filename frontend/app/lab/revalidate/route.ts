import { revalidateTag } from "next/cache";
import { labRoutesEnabled } from "@/lib/lab/flag";

export const dynamic = "force-dynamic";

// POST /lab/revalidate expires the lab-tag data cache entry at once.
export function POST() {
  if (!labRoutesEnabled()) return new Response("Not Found", { status: 404 });
  revalidateTag("lab-tag", { expire: 0 });
  return Response.json({ revalidated: true, tag: "lab-tag" });
}
