"use client";

import { useActionState } from "react";
import { uploadFile, type UploadState } from "./actions";
import { buttonPrimary, card, input } from "@/lib/lab/ui";

export default function UploadForm() {
  const [state, action, pending] = useActionState<UploadState, FormData>(uploadFile, {});

  return (
    <form action={action} className={`${card} space-y-3`}>
      <input type="file" name="file" required className={`${input} file:mr-3 file:px-2 file:py-1 file:rounded file:border-0 file:bg-surface-800 file:text-surface-100 file:text-xs`} />
      <div className="flex items-center gap-3">
        <button type="submit" disabled={pending} className={buttonPrimary}>
          {pending ? "Uploading to R2…" : "Upload"}
        </button>
        <span className="text-[11px] font-mono text-surface-500">max 4 MB</span>
        {state.error && <span className="text-xs font-mono text-rose-400">{state.error}</span>}
        {state.ok && <span className="text-xs font-mono text-emerald-400">Stored {state.name}</span>}
      </div>
    </form>
  );
}
