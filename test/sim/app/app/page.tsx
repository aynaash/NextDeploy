import os from "node:os";
import Link from "next/link";
import { bump } from "./actions";
import { PingButton } from "../components/ping-button";
import { ReleaseBadge } from "../components/release-badge";
import { RELEASE_MARK } from "../lib/release";

export const dynamic = "force-dynamic";

export default function Home() {
  return (
    <main>
      <h1>ndsim</h1>
      <p id="release">{RELEASE_MARK}</p>
      <p id="node">sim-node:{os.hostname()}</p>
      <ReleaseBadge />
      <form action={bump}>
        <input type="hidden" name="n" value="1" />
        <button type="submit">bump</button>
      </form>
      <PingButton />
      <Link href="/lazy">lazy</Link> <Link href="/isr">isr</Link>
    </main>
  );
}
