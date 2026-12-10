import { revalidatePath } from "next/cache";

// The CMS calls this after an editor publishes, so /products shows the change.
export async function POST() {
  revalidatePath("/products");
  return Response.json({ revalidated: true });
}
