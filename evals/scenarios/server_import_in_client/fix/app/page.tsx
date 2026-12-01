import { cookies } from "next/headers";
import Widget from "./widget";
export default async function Page() {
  const store = await cookies();
  return <Widget count={store.getAll().length} />;
}
