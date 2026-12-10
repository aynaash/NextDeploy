import os from "node:os";
import { RELEASE } from "../../../lib/release";

export const dynamic = "force-dynamic";

export function GET() {
  return Response.json({ ok: true, release: RELEASE, node: os.hostname() });
}
