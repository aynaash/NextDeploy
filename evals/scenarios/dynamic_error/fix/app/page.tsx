import { headers } from "next/headers";
export default async function Page() {
  const h = await headers();
  return <main>{h.get("user-agent")}</main>;
}
