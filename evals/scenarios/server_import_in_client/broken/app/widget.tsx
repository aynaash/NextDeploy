"use client";
import { cookies } from "next/headers";
export default function Widget() {
  return <div>{String(cookies)}</div>;
}
