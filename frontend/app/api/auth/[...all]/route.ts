// Better Auth's endpoints (/api/auth/*) for the test dashboard. The auth
// instance needs the D1 binding, which exists only inside a request, so each
// handler resolves it then (lib/dashboard/auth.ts).

import { getAuth } from "@/lib/dashboard/auth";

export const dynamic = "force-dynamic";

function handle(request: Request): Promise<Response> {
  return getAuth().handler(request);
}

export { handle as GET, handle as POST };
