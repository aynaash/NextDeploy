"use client";

import { RELEASE_MARK } from "../lib/release";

// Loaded only through next/dynamic on /lazy, so it lives in its own chunk
// that a tab fetches after the page loaded.
export default function LazyPanel() {
  return <section id="lazy-panel">lazy panel {RELEASE_MARK}</section>;
}
