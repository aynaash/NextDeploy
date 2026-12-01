import LabPageHeader, { LabError } from "@/components/lab/page-header";
import { binding, errorMessage } from "@/lib/lab/env";
import { requireUser } from "@/lib/lab/session";
import { buttonDanger, buttonGhost, buttonPrimary, card, formatTime, input } from "@/lib/lab/ui";
import { clearJobs, enqueueJob } from "./actions";

export const dynamic = "force-dynamic";
export const metadata = { title: "Queues + cron" };

interface Job {
  id: string;
  kind: string;
  input: string | null;
  status: string;
  result: string | null;
  attempts: number;
  created_at: number;
  completed_at: number | null;
}

interface CronRun {
  id: number;
  cron: string | null;
  ran_at: number;
  jobs_pruned: number;
}

const STATUS_STYLE: Record<string, string> = {
  queued: "text-amber-300 border-amber-500/30 bg-amber-500/10",
  done: "text-emerald-300 border-emerald-500/30 bg-emerald-500/10",
  failed: "text-rose-300 border-rose-500/30 bg-rose-500/10",
};

export default async function JobsPage() {
  const user = await requireUser("/app/jobs");

  let jobs: Job[] = [];
  let runs: CronRun[] = [];
  let error: string | null = null;
  try {
    const db = binding("DB");
    const [j, r] = await db.batch([
      db
        .prepare("SELECT id, kind, input, status, result, attempts, created_at, completed_at FROM lab_jobs WHERE user_id = ? ORDER BY created_at DESC LIMIT 50")
        .bind(user.sub),
      db.prepare("SELECT id, cron, ran_at, jobs_pruned FROM lab_cron_runs ORDER BY id DESC LIMIT 10"),
    ]);
    jobs = j.results as Job[];
    runs = r.results as CronRun[];
  } catch (err) {
    error = errorMessage(err);
  }

  return (
    <>
      <LabPageHeader tag="Queues producer + consumer · cron trigger" title="Background jobs">
        Enqueueing writes a row to D1 and sends a message through the <code>JOBS</code> producer.
        The Worker&apos;s <code>queue()</code> handler delivers batches to{" "}
        <code>/api/queue/[queue]</code>, which processes them and acks or retries each one. The cron
        trigger calls <code>/api/cron</code> every 30 minutes. Reload to see status changes.
      </LabPageHeader>

      {error && <LabError message={error} />}

      <div className="grid md:grid-cols-[1fr_320px] gap-6">
        <section className="space-y-4">
          <form action={enqueueJob} className={`${card} flex flex-col sm:flex-row gap-2`}>
            <input type="hidden" name="kind" value="echo" />
            <input name="input" defaultValue="hello from the queue" className={input} />
            <button type="submit" className={`${buttonPrimary} shrink-0`}>Enqueue echo job</button>
          </form>

          <div className={card}>
            <div className="flex items-center justify-between mb-3">
              <h2 className="text-sm font-semibold text-white">Your jobs</h2>
              <div className="flex gap-2">
                <a href="/app/jobs" className={buttonGhost}>Refresh</a>
                {jobs.length > 0 && (
                  <form action={clearJobs}>
                    <button type="submit" className={buttonDanger}>Clear</button>
                  </form>
                )}
              </div>
            </div>
            {jobs.length === 0 ? (
              <p className="text-xs text-surface-400">
                No jobs yet. Enqueue one above, or use &ldquo;Summarize via queue&rdquo; on a note.
              </p>
            ) : (
              <ul className="divide-y divide-surface-800">
                {jobs.map((job) => (
                  <li key={job.id} className="py-3 text-xs">
                    <div className="flex items-center gap-2">
                      <span className={`px-2 py-0.5 rounded-full border font-mono text-[10px] uppercase ${STATUS_STYLE[job.status] ?? ""}`}>
                        {job.status}
                      </span>
                      <span className="font-mono text-white">{job.kind}</span>
                      <span className="ml-auto font-mono text-surface-500">
                        {formatTime(job.created_at)} · attempts {job.attempts}
                      </span>
                    </div>
                    {job.result && (
                      <p className="mt-1.5 text-surface-300 break-words">{job.result}</p>
                    )}
                  </li>
                ))}
              </ul>
            )}
          </div>
        </section>

        <aside className={card}>
          <h2 className="text-sm font-semibold text-white mb-3">Recent cron runs</h2>
          {runs.length === 0 ? (
            <p className="text-xs text-surface-400">
              No runs recorded yet. The schedule is <code>*/30 * * * *</code>.
            </p>
          ) : (
            <ul className="space-y-2 text-[11px] font-mono">
              {runs.map((run) => (
                <li key={run.id} className="flex justify-between gap-2 text-surface-300">
                  <span>{formatTime(run.ran_at)}</span>
                  <span className="text-surface-500">pruned {run.jobs_pruned}</span>
                </li>
              ))}
            </ul>
          )}
        </aside>
      </div>
    </>
  );
}
