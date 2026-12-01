"use client";
import { useSearchParams } from "next/navigation";
export default function Page() {
  const q = useSearchParams().get("q");
  return <main>{q}</main>;
}
