import type { ReactNode } from "react";

export default function LabPageHeader({
  tag,
  title,
  children,
}: {
  tag: string;
  title: string;
  children?: ReactNode;
}) {
  return (
    <header className="mb-8">
      <code className="inline-block px-2.5 py-0.5 mb-3 rounded-md bg-surface-900 border border-surface-800 text-[11px] font-mono text-brand-300">
        {tag}
      </code>
      <h1 className="text-2xl sm:text-3xl font-bold text-white tracking-tight">{title}</h1>
      {children && (
        <p className="mt-2 text-sm text-surface-300 leading-relaxed max-w-3xl">{children}</p>
      )}
    </header>
  );
}

export function LabError({ message }: { message: string }) {
  return (
    <div className="rounded-xl border border-rose-500/30 bg-rose-500/5 p-4 text-xs font-mono text-rose-300">
      {message}
    </div>
  );
}
