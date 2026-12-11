"use client";

import { bump } from "../app/actions";

// Calls the Server Action from client code, not through a form: Next posts
// it as text/plain, the request shape the simulator's tabs also send.
export function PingButton() {
  return (
    <button type="button" onClick={() => void bump()}>
      ping
    </button>
  );
}
