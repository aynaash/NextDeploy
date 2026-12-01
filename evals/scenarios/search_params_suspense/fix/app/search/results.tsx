"use client";
import { useSearchParams } from "next/navigation";
export default function Results() {
  const q = useSearchParams().get("q");
  return <main>{q}</main>;
}
