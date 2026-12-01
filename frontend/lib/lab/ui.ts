// Shared Tailwind class strings for the /app lab (matches the /routes lab look).
export const card = "rounded-xl border border-surface-800 bg-surface-900/70 p-5";
export const input =
  "w-full px-3 py-2 rounded-lg bg-surface-950 border border-surface-800 text-sm text-white placeholder:text-surface-500 focus:outline-none focus:border-brand-500";
export const buttonPrimary =
  "inline-flex items-center justify-center px-3 py-2 rounded-lg bg-brand-500 hover:bg-brand-400 disabled:opacity-60 text-surface-950 text-xs font-semibold transition-colors";
export const buttonGhost =
  "inline-flex items-center justify-center px-3 py-1.5 rounded-lg border border-surface-700 hover:border-surface-500 text-surface-200 text-xs font-medium transition-colors";
export const buttonDanger =
  "inline-flex items-center justify-center px-2.5 py-1 rounded-md border border-rose-500/30 text-rose-300 hover:bg-rose-500/10 text-[11px] font-mono transition-colors";
export const label = "block text-[11px] font-mono uppercase tracking-wider text-surface-400 mb-1.5";
export const mono = "font-mono text-xs";

export function formatTime(ms: number | null | undefined): string {
  if (!ms) return "-";
  return new Date(ms).toISOString().replace("T", " ").slice(0, 19) + " UTC";
}

export function formatBytes(n: number): string {
  if (n < 1024) return `${n} B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`;
  return `${(n / 1024 / 1024).toFixed(1)} MB`;
}
