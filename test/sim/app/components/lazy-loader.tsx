"use client";

import dynamic from "next/dynamic";

const LazyPanel = dynamic(() => import("./lazy-panel"), { ssr: false, loading: () => <p>loading</p> });

export function LazyLoader() {
  return <LazyPanel />;
}
