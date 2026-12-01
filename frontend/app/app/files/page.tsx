import LabPageHeader, { LabError } from "@/components/lab/page-header";
import { binding, errorMessage } from "@/lib/lab/env";
import { requireUser } from "@/lib/lab/session";
import { buttonDanger, card, formatBytes, formatTime } from "@/lib/lab/ui";
import { deleteFile } from "./actions";
import UploadForm from "./upload-form";

export const dynamic = "force-dynamic";
export const metadata = { title: "R2 files" };

interface FileRow {
  id: string;
  name: string;
  size: number;
  content_type: string;
  created_at: number;
}

export default async function FilesPage() {
  const user = await requireUser("/app/files");

  let files: FileRow[] = [];
  let error: string | null = null;
  try {
    const res = await binding("DB")
      .prepare("SELECT id, name, size, content_type, created_at FROM lab_files WHERE user_id = ? ORDER BY created_at DESC LIMIT 100")
      .bind(user.sub)
      .all<FileRow>();
    files = res.results;
  } catch (err) {
    error = errorMessage(err);
  }

  return (
    <>
      <LabPageHeader tag="R2 · multipart server action · streaming route handler" title="Files">
        Uploads go through a server action into the <code>UPLOADS</code> R2 bucket, with metadata in
        D1. Downloads stream straight from R2 through <code>/app/files/[id]</code>, which checks
        ownership first.
      </LabPageHeader>

      {error && <LabError message={error} />}

      <div className="mb-6">
        <UploadForm />
      </div>

      {files.length === 0 && !error ? (
        <p className="text-sm text-surface-400">No files yet.</p>
      ) : (
        <div className={`${card} p-0 overflow-hidden`}>
          <table className="w-full text-xs">
            <thead className="text-left text-[11px] font-mono uppercase tracking-wider text-surface-500 border-b border-surface-800">
              <tr>
                <th className="px-4 py-2.5 font-medium">Name</th>
                <th className="px-4 py-2.5 font-medium hidden sm:table-cell">Type</th>
                <th className="px-4 py-2.5 font-medium text-right">Size</th>
                <th className="px-4 py-2.5 font-medium hidden md:table-cell">Uploaded</th>
                <th className="px-4 py-2.5" />
              </tr>
            </thead>
            <tbody className="divide-y divide-surface-800">
              {files.map((f) => (
                <tr key={f.id}>
                  <td className="px-4 py-2.5 max-w-[16rem] truncate">
                    <a href={`/app/files/${f.id}`} className="text-brand-300 hover:text-brand-200">
                      {f.name}
                    </a>
                  </td>
                  <td className="px-4 py-2.5 font-mono text-surface-400 hidden sm:table-cell">{f.content_type}</td>
                  <td className="px-4 py-2.5 font-mono text-surface-300 text-right tabular-nums">{formatBytes(f.size)}</td>
                  <td className="px-4 py-2.5 font-mono text-surface-500 hidden md:table-cell">{formatTime(f.created_at)}</td>
                  <td className="px-4 py-2.5 text-right">
                    <form action={deleteFile}>
                      <input type="hidden" name="id" value={f.id} />
                      <button type="submit" className={buttonDanger}>Delete</button>
                    </form>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </>
  );
}
