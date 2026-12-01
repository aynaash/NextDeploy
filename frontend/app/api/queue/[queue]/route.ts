// Queue consumer. NextDeploy's generated Worker `queue()` handler POSTs each
// batch here as { queue, messages: [{ id, attempts, body }] } with an internal
// token header; the Worker rejects external requests to /api/queue/* with 403.
// Responding with { ack, retry } gives per-message acknowledgement.

import { processJobMessage } from "@/lib/lab/jobs";
import type { LabJobMessage } from "@/lib/lab/env";

export const dynamic = "force-dynamic";

interface Batch {
  queue: string;
  messages: Array<{ id: string; attempts: number; body: LabJobMessage }>;
}

export async function POST(request: Request) {
  // Defense in depth for `next dev`, where no Worker sits in front.
  if (!request.headers.get("x-nextdeploy-internal")) {
    return new Response("Forbidden", { status: 403 });
  }

  const batch = (await request.json()) as Batch;
  const ack: string[] = [];
  const retry: Array<{ id: string; delaySeconds: number }> = [];

  for (const msg of batch.messages ?? []) {
    if (!msg.body?.jobId) {
      ack.push(msg.id); // malformed: drop rather than retry forever
      continue;
    }
    const outcome = await processJobMessage(msg.body, msg.attempts ?? 1);
    if (outcome.ack) ack.push(msg.id);
    else retry.push({ id: msg.id, delaySeconds: outcome.delaySeconds });
  }

  return Response.json({ ack, retry });
}
