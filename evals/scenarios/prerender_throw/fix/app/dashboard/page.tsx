import { connection } from "next/server";
export default async function Page() {
  await connection();
  if (!process.env.DATABASE_URL_FX) throw new Error("DATABASE_URL is not set");
  return <main>ok</main>;
}
