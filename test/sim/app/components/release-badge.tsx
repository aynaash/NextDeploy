"use client";

import { useState } from "react";
import { RELEASE_MARK } from "../lib/release";

// A client component, so the release string lands in a client chunk and that
// chunk's hash changes between release N and N+1.
export function ReleaseBadge() {
  const [clicks, setClicks] = useState(0);

  return (
    <button type="button" onClick={() => setClicks(clicks + 1)}>
      {RELEASE_MARK} clicks={clicks}
    </button>
  );
}
