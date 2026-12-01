import React from "react";

interface LogoProps {
  variant?: "icon" | "horizontal" | "full";
  size?: "xs" | "sm" | "md" | "lg" | "xl";
  className?: string;
  iconClassName?: string;
  textClassName?: string;
  subtitle?: string;
  badge?: string;
  showText?: boolean;
}

const sizeConfig = {
  xs: {
    iconPx: 24,
    iconSize: "w-6 h-6",
    textSize: "text-base",
    subtextSize: "text-[10px]",
    badgeSize: "text-[9px] px-1.5 py-0.5",
  },
  sm: {
    iconPx: 32,
    iconSize: "w-8 h-8",
    textSize: "text-lg",
    subtextSize: "text-xs",
    badgeSize: "text-[10px] px-2 py-0.5",
  },
  md: {
    iconPx: 40,
    iconSize: "w-10 h-10",
    textSize: "text-xl",
    subtextSize: "text-xs",
    badgeSize: "text-xs px-2.5 py-0.5",
  },
  lg: {
    iconPx: 48,
    iconSize: "w-12 h-12",
    textSize: "text-2xl",
    subtextSize: "text-sm",
    badgeSize: "text-xs px-3 py-1",
  },
  xl: {
    iconPx: 64,
    iconSize: "w-16 h-16",
    textSize: "text-3xl",
    subtextSize: "text-base",
    badgeSize: "text-sm px-3.5 py-1",
  },
};

/**
 * Peek: the NextDeploy mark. A Go-style burrowing animal popping its head up
 * over the line, the moment your app goes live. Drawn on a 200x200 grid; the
 * same shapes are in components/mascot.tsx and scripts/generate-assets.py.
 */
export function PeekShapes({ ink = "var(--color-surface-950)" }: { ink?: string }) {
  return (
    <>
      <circle cx="58" cy="78" r="14" fill="var(--color-mascot)" />
      <circle cx="142" cy="78" r="14" fill="var(--color-mascot)" />
      <path d="M36 140 A64 64 0 0 1 164 140 Z" fill="var(--color-mascot)" />
      <circle cx="78" cy="106" r="8" fill={ink} />
      <circle cx="122" cy="106" r="8" fill={ink} />
      <ellipse cx="100" cy="124" rx="10" ry="7" fill="var(--color-brand-400)" />
      <line
        x1="20"
        y1="142"
        x2="180"
        y2="142"
        stroke="var(--color-brand-500)"
        strokeWidth="10"
        strokeLinecap="round"
      />
    </>
  );
}

export function LogoIcon({
  className = "w-8 h-8",
  size = 32,
  panel = true,
}: {
  className?: string;
  size?: number;
  panel?: boolean;
}) {
  return (
    <svg
      xmlns="http://www.w3.org/2000/svg"
      viewBox="0 0 64 64"
      width={size}
      height={size}
      fill="none"
      className={`shrink-0 ${className}`}
      role="img"
      aria-label="NextDeploy"
    >
      {panel && (
        <rect width="64" height="64" rx="14" fill="var(--color-surface-900)" />
      )}
      <g
        transform={`translate(32 ${panel ? 33 : 32}) scale(${panel ? 0.28 : 0.36}) translate(-100 -105)`}
      >
        <PeekShapes ink="var(--color-surface-950)" />
      </g>
    </svg>
  );
}

export default function Logo({
  variant = "horizontal",
  size = "sm",
  className = "",
  iconClassName = "",
  textClassName = "",
  subtitle,
  badge,
  showText = true,
}: LogoProps) {
  const cfg = sizeConfig[size] || sizeConfig.sm;

  if (variant === "icon" || !showText) {
    return (
      <div className={`inline-flex items-center ${className}`}>
        <LogoIcon
          className={`${cfg.iconSize} ${iconClassName}`}
          size={cfg.iconPx}
        />
      </div>
    );
  }

  return (
    <div className={`inline-flex items-center gap-2.5 ${className}`}>
      <LogoIcon
        className={`${cfg.iconSize} ${iconClassName}`}
        size={cfg.iconPx}
        panel={false}
      />

      <div className="flex flex-col">
        <div className="flex items-center gap-2">
          <span
            className={`font-semibold tracking-[-0.03em] text-surface-100 ${cfg.textSize} ${textClassName}`}
          >
            nextdeploy
          </span>

          {badge && (
            <span
              className={`rounded font-mono bg-surface-800 text-surface-300 ${cfg.badgeSize}`}
            >
              {badge}
            </span>
          )}
        </div>

        {(variant === "full" || subtitle) && (
          <span className={`text-surface-400 ${cfg.subtextSize}`}>
            {subtitle || "Deploy Next.js to a server you own"}
          </span>
        )}
      </div>
    </div>
  );
}
