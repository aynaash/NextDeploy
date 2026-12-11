"use server";

import { RELEASE } from "../lib/release";

// bump is the Server Action every simulated tab posts. Its id is in the
// page's HTML; a deploy that forgets it answers "Server action not found".
// The simulator posts it with no arguments, so formData is optional.
export async function bump(formData?: FormData): Promise<void> {
  const n = formData instanceof FormData ? Number(formData.get("n") ?? 0) : 0;

  console.log(`bump ${RELEASE}:${n + 1}`);
}
