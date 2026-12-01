// Streaming Workers AI through a route handler. The model returns an SSE
// stream (`data: {"response":"…"}` … `data: [DONE]`); we pass it through
// untouched so this also tests streaming response bodies through NextDeploy's
// Web↔Node bridge without buffering.

import { AI_MODEL, binding, errorMessage } from "@/lib/lab/env";
import { getSessionUser } from "@/lib/lab/session";

export const dynamic = "force-dynamic";

export async function POST(request: Request) {
  const user = await getSessionUser();
  if (!user) return new Response("Unauthorized", { status: 401 });

  const { prompt } = (await request.json().catch(() => ({}))) as { prompt?: string };
  const text = String(prompt ?? "").trim().slice(0, 2000);
  if (!text) return Response.json({ error: "Enter a prompt." }, { status: 400 });

  try {
    const stream = (await binding("AI").run(AI_MODEL, {
      messages: [
        { role: "system", content: "You are a helpful assistant. Use short paragraphs." },
        { role: "user", content: text },
      ],
      max_tokens: 512,
      stream: true,
    })) as ReadableStream;

    return new Response(stream, {
      headers: {
        "content-type": "text/event-stream; charset=utf-8",
        "cache-control": "no-cache, no-transform",
      },
    });
  } catch (err) {
    return Response.json({ error: errorMessage(err) }, { status: 502 });
  }
}
