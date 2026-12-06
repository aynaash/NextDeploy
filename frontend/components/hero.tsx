"use client";

import { useState } from "react";
import Link from "next/link";
import { Check, Copy } from "lucide-react";
import HeroShipConsole from "@/components/hero-ship-console";
import "./landing-showcase.css";

const INSTALL_CMDS = {
  unix: {
    label: "macOS / Linux",
    cmd: "curl -sSf https://nextdeploy.org/install.sh | sh",
  },
  win: {
    label: "Windows",
    cmd: "curl.exe -sSfO https://nextdeploy.org/install.bat && install.bat",
  },
} as const;

export default function Hero() {
  const [os, setOs] = useState<"unix" | "win">("unix");
  const [copied, setCopied] = useState(false);

  const handleCopy = async () => {
    try {
      await navigator.clipboard.writeText(INSTALL_CMDS[os].cmd);
      setCopied(true);
      setTimeout(() => setCopied(false), 1800);
    } catch (err) {
      console.error("Failed to copy install command:", err);
    }
  };

  return (
    <section aria-labelledby="hero-heading" className="bg-surface-950">
      <div className="max-w-6xl mx-auto px-5 sm:px-8 pt-14 sm:pt-24 pb-12 sm:pb-16">
        <h1
          id="hero-heading"
          className="max-w-[16ch] text-[2.5rem] sm:text-6xl lg:text-7xl font-semibold text-surface-50 tracking-[-0.035em] leading-[1.02]"
        >
          Deploy Next.js to a server you own.
        </h1>

        <p className="mt-6 sm:mt-8 max-w-[60ch] text-base sm:text-lg text-surface-300 leading-relaxed">
          When I wrote Ruby on Rails, I deployed with Kamal and it just felt right: one command, my
          own server, done. I built NextDeploy to get that feeling back with Next.js. One{" "}
          <code className="font-mono text-[0.9em] text-surface-100">nextdeploy.yml</code>, one Go
          binary, and your app goes to a VPS, AWS, or Cloudflare.
        </p>

        {/* The install command is the main call to action. */}
        <div className="mt-10 max-w-3xl">
          <div role="tablist" aria-label="Operating system" className="flex gap-5 mb-3 text-sm">
            {(["unix", "win"] as const).map((key) => (
              <button
                key={key}
                type="button"
                role="tab"
                aria-selected={os === key}
                onClick={() => setOs(key)}
                className={`pb-1 border-b-2 transition-colors focus-visible:outline-2 focus-visible:outline-offset-4 focus-visible:outline-brand-400 ${
                  os === key
                    ? "border-brand-500 text-surface-50"
                    : "border-transparent text-surface-400 hover:text-surface-200"
                }`}
              >
                {INSTALL_CMDS[key].label}
              </button>
            ))}
          </div>
          <div className="flex items-center gap-3 rounded-md bg-surface-900 border border-surface-800 pl-4 pr-2 py-2">
            <span className="font-mono text-brand-400 select-none" aria-hidden="true">
              $
            </span>
            <code className="flex-1 min-w-0 overflow-x-auto whitespace-nowrap font-mono text-sm sm:text-base text-surface-100 py-1.5">
              {INSTALL_CMDS[os].cmd}
            </code>
            <button
              type="button"
              onClick={handleCopy}
              aria-label={copied ? "Copied install command" : "Copy install command"}
              className="shrink-0 inline-flex items-center gap-1.5 rounded px-3 py-2 text-sm font-medium bg-brand-500 text-surface-950 hover:bg-brand-400 transition-colors focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-brand-300"
            >
              {copied ? (
                <Check className="w-4 h-4" aria-hidden="true" />
              ) : (
                <Copy className="w-4 h-4" aria-hidden="true" />
              )}
              {copied ? "Copied" : "Copy"}
            </button>
          </div>
          <p className="mt-4 text-sm text-surface-400">
            Then run <code className="font-mono text-surface-200">nextdeploy init</code> in your
            project. The{" "}
            <Link
              href="/docs/getting-started/installation"
              className="text-surface-100 underline decoration-surface-600 underline-offset-4 hover:decoration-brand-400"
            >
              getting started guide
            </Link>{" "}
            walks you through the first deploy, and the code is{" "}
            <a
              href="https://github.com/aynaash/NextDeploy"
              target="_blank"
              rel="noopener noreferrer"
              className="text-surface-100 underline decoration-surface-600 underline-offset-4 hover:decoration-brand-400"
            >
              on GitHub
            </a>
            .
          </p>
        </div>
      </div>

      {/* The 3-minute intro is the picture. */}
      <div className="max-w-6xl mx-auto px-5 sm:px-8 pb-10 sm:pb-14">
        <figure>
          <div className="overflow-hidden rounded-lg border border-surface-800 bg-surface-900 shadow-2xl shadow-black/40">
            <video
              src="/videos/clips/nextdeploy-intro.mp4"
              poster="/videos/clips/nextdeploy-intro.jpg"
              title="NextDeploy in 3 minutes"
              controls
              playsInline
              preload="metadata"
              width={1920}
              height={1080}
              className="block w-full h-auto aspect-video"
            />
          </div>
          <figcaption className="mt-3 flex flex-wrap items-baseline justify-between gap-x-4 gap-y-1 text-sm text-surface-400">
            <span>
              <span className="text-surface-100 font-medium">NextDeploy in 3 minutes.</span> Why I
              built it, then one file, one prepare, one ship, and a rollback.
            </span>
            <Link
              href="/videos"
              className="text-surface-100 underline decoration-surface-600 underline-offset-4 hover:decoration-brand-400"
            >
              More videos
            </Link>
          </figcaption>
        </figure>
      </div>

      {/* The deploy itself, interactive. */}
      <div className="max-w-6xl mx-auto px-5 sm:px-8 pb-16 sm:pb-24">
        <HeroShipConsole />
      </div>
    </section>
  );
}
