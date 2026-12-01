import { headers } from "next/headers";
export const dynamic = "error";
export default async function Page() {
  const h = await headers();
  return <main>{h.get("user-agent")}</main>;
}
