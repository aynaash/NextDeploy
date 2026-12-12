import { headers } from "next/headers";
import { redirect } from "next/navigation";
import { getAuth } from "./auth";

export interface DashboardUser {
  id: string;
  name: string;
  email: string;
}

/** The signed-in dashboard user, or null. */
export async function getDashboardUser(): Promise<DashboardUser | null> {
  const session = await getAuth().api.getSession({ headers: await headers() });
  if (!session) return null;
  const { id, name, email } = session.user;
  return { id, name, email };
}

/** The signed-in dashboard user; sends everyone else to the sign-in page. */
export async function requireDashboardUser(): Promise<DashboardUser> {
  const user = await getDashboardUser();
  if (!user) redirect("/dashboard/sign-in");
  return user;
}
