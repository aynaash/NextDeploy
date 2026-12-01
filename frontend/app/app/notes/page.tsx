import LabPageHeader, { LabError } from "@/components/lab/page-header";
import { enqueueJob } from "@/app/app/jobs/actions";
import { binding, errorMessage } from "@/lib/lab/env";
import { requireUser } from "@/lib/lab/session";
import { buttonDanger, buttonGhost, buttonPrimary, card, formatTime, input } from "@/lib/lab/ui";
import { createNote, deleteNote, updateNote } from "./actions";

export const dynamic = "force-dynamic";
export const metadata = { title: "D1 notes" };

interface Note {
  id: string;
  body: string;
  created_at: number;
  updated_at: number;
}

export default async function NotesPage() {
  const user = await requireUser("/app/notes");

  let notes: Note[] = [];
  let error: string | null = null;
  try {
    const res = await binding("DB")
      .prepare("SELECT id, body, created_at, updated_at FROM lab_notes WHERE user_id = ? ORDER BY created_at DESC LIMIT 100")
      .bind(user.sub)
      .all<Note>();
    notes = res.results;
  } catch (err) {
    error = errorMessage(err);
  }

  return (
    <>
      <LabPageHeader tag="D1 · server actions · revalidatePath" title="Notes">
        Each form below posts a server action that writes to D1 through the <code>DB</code> binding,
        then revalidates this page. &ldquo;Summarize&rdquo; enqueues a Queue job that calls Workers AI.
      </LabPageHeader>

      {error && <LabError message={error} />}

      <form action={createNote} className={`${card} mb-6 space-y-3`}>
        <textarea name="body" required rows={3} maxLength={4000} placeholder="Write a note…" className={input} />
        <button type="submit" className={buttonPrimary}>Add note</button>
      </form>

      {notes.length === 0 && !error ? (
        <p className="text-sm text-surface-400">No notes yet.</p>
      ) : (
        <ul className="space-y-3">
          {notes.map((note) => (
            <li key={note.id} className={card}>
              <p className="text-sm text-surface-100 whitespace-pre-wrap break-words">{note.body}</p>
              <div className="mt-3 flex flex-wrap items-center gap-2">
                <span className="text-[11px] font-mono text-surface-500 mr-auto">
                  {note.updated_at !== note.created_at ? "edited " : ""}
                  {formatTime(note.updated_at)}
                </span>
                <form action={enqueueJob}>
                  <input type="hidden" name="kind" value="summarize" />
                  <input type="hidden" name="input" value={note.id} />
                  <button type="submit" className={buttonGhost}>Summarize via queue</button>
                </form>
                <form action={deleteNote}>
                  <input type="hidden" name="id" value={note.id} />
                  <button type="submit" className={buttonDanger}>Delete</button>
                </form>
              </div>
              <details className="mt-3">
                <summary className="text-[11px] font-mono text-surface-400 cursor-pointer hover:text-surface-200">
                  Edit
                </summary>
                <form action={updateNote} className="mt-2 space-y-2">
                  <input type="hidden" name="id" value={note.id} />
                  <textarea name="body" required rows={3} maxLength={4000} defaultValue={note.body} className={input} />
                  <button type="submit" className={buttonPrimary}>Save</button>
                </form>
              </details>
            </li>
          ))}
        </ul>
      )}
    </>
  );
}
