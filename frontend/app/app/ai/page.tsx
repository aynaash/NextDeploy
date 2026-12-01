import LabPageHeader from "@/components/lab/page-header";
import { AI_MODEL } from "@/lib/lab/env";
import { requireUser } from "@/lib/lab/session";
import AiClient from "./ai-client";

export const dynamic = "force-dynamic";
export const metadata = { title: "Workers AI" };

export default async function AiPage() {
  await requireUser("/app/ai");

  return (
    <>
      <LabPageHeader tag={`Workers AI · ${AI_MODEL}`} title="AI">
        The same model called two ways: token-by-token through a streaming route handler (tests
        streamed responses end to end), and as a single response from a server action.
      </LabPageHeader>
      <AiClient />
    </>
  );
}
