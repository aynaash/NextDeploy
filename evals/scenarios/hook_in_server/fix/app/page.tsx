"use client";
import { useState } from "react";
export default function Page() {
  const [n] = useState(0);
  return <main>{n}</main>;
}
