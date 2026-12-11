import { revalidateTag } from "next/cache";

export const dynamic = "force-dynamic";

export function POST() {
  revalidateTag("sim", { expire: 0 });

  return Response.json({ revalidated: "sim" });
}
