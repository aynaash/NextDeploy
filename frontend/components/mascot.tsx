import { PeekShapes } from "@/components/logo";

/**
 * Peek, the NextDeploy mascot: a Go-style burrowing animal that pops its head
 * up over the line the moment your app goes live. Same drawing as /mascot.svg.
 */
export default function Mascot({ className = "" }: { className?: string }) {
  return (
    <svg
      xmlns="http://www.w3.org/2000/svg"
      viewBox="10 50 180 110"
      className={className}
      role="img"
      aria-label="Peek, the NextDeploy mascot, popping its head up over a line"
    >
      <PeekShapes />
    </svg>
  );
}
