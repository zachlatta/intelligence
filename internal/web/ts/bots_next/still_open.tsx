import { useEffect, useState, type ReactNode } from "react";
import { APIError, fetchJSON, querySQLRows } from "../api/client";
import { Link, useEngine } from "./ui";

const page = 5;

function age(minutes: number): string {
  if (minutes < 1) return "just now";
  if (minutes < 60) return `${minutes}m`;
  if (minutes < 1440) return `${Math.floor(minutes / 60)}h`;
  return `${Math.floor(minutes / 1440)}d`;
}

const waits: Record<string, string> = {
  dropped: "Dropped", turn: "working", promise: "promised a reply", answer: "awaiting a reply",
  goal: "waiting on a goal", run: "waiting on a run", topic: "waiting in Channels", question: "waiting for a decision",
  proposal: "waiting on a proposal", permission: "waiting for approval", routine: "scheduled",
};

// Settlement can happen without a roster change. Read only while visible,
// and do not put these previews in the offline cache.
export function StillOpen(): ReactNode {
  const engine = useEngine();
  const [offset, setOffset] = useState(0);
  const [laterOffset, setLaterOffset] = useState(0);
  const [rows, setRows] = useState<unknown[][]>([]);
  const [revision, setRevision] = useState(0);
  const [busy, setBusy] = useState(false);
  const [retry, setRetry] = useState<number | null>(null);
  const [error, setError] = useState(false);
  useEffect(() => {
    const ctrl = new AbortController();
    let pending = false;
    const load = async (): Promise<void> => {
      if (document.visibilityState === "hidden" || pending) return;
      pending = true;
      try {
        const data = await querySQLRows(`WITH items AS (
          SELECT asked_message_id, bot_id, carrier_bot_id, carrier, asked_at, age, thread_id,
            preview, waiting_on, run_id, goal_id, routine_id,
            (SELECT s.quiet_reason FROM bot_request_run_stops s
             WHERE s.asked_message_id=q.asked_message_id AND s.quiet_reason IS NOT NULL
             ORDER BY s.finished_at DESC, s.run_id LIMIT 1) AS why,
            owner_stopped_at IS NOT NULL AS stopped, set_for_later_at FROM bot_pending_requests q
          UNION ALL
          SELECT asked_message_id, bot_id, carrier_bot_id, carrier, asked_at, age, thread_id,
            preview, 'dropped', NULL, NULL, NULL, why, false, NULL FROM bot_unseen_request_drops
        ), pages AS (
          (SELECT * FROM items WHERE set_for_later_at IS NULL
            ORDER BY asked_at, asked_message_id LIMIT ${page + 1} OFFSET ${offset})
          UNION ALL
          (SELECT * FROM items WHERE set_for_later_at IS NOT NULL
            ORDER BY set_for_later_at, asked_message_id LIMIT ${page + 1} OFFSET ${laterOffset})
        )
        SELECT r.asked_message_id, r.bot_id, CASE WHEN b.deleted_at IS NULL THEN b.slug ELSE b.id::text END, r.thread_id,
          r.preview, r.carrier, floor(extract(epoch FROM r.age)/60), r.waiting_on, r.run_id,
          r.goal_id, g.thread_id, c.slug, r.routine_id, worker.slug, r.why, r.stopped, r.set_for_later_at
          FROM pages r JOIN bots b ON b.id=r.bot_id
          LEFT JOIN bot_goals g ON g.id=r.goal_id LEFT JOIN bots c ON c.id=g.bot_id
          JOIN bots worker ON worker.id=r.carrier_bot_id
          ORDER BY r.set_for_later_at NULLS FIRST, coalesce(r.set_for_later_at,r.asked_at), r.asked_message_id`,
          { redirectOnUnauthorized: true, signal: ctrl.signal });
        if (ctrl.signal.aborted) return;
        if (!data.some((r) => !r[16]) && offset) setOffset(Math.max(0, offset - page));
        if (!data.some((r) => r[16]) && laterOffset) setLaterOffset(Math.max(0, laterOffset - page));
        setRows(data);
        setError(false);
      } catch {
        if (!ctrl.signal.aborted) setError(true);
      } finally {
        pending = false;
      }
    };
    void load();
    const timer = window.setInterval(load, 60_000);
    document.addEventListener("visibilitychange", load);
    return () => {
      ctrl.abort();
      window.clearInterval(timer);
      document.removeEventListener("visibilitychange", load);
    };
  }, [offset, laterOffset, revision]);

  async function dismiss(bot: string, id: number, seen: boolean): Promise<void> {
    setBusy(true);
    setRetry(null);
    await engine.attempt(async () => {
      try {
        await fetchJSON("POST", `/api/bots/${encodeURIComponent(bot)}/requests/dismiss`, seen ? { id, seen } : { id }, { redirectOnUnauthorized: true });
        setRows((prev) => prev.filter((r) => Number(r[0]) !== id));
      } catch (err) {
        if (!(err instanceof APIError && err.status === 409)) throw err;
        setRetry(id);
      }
    });
    setBusy(false);
    setRevision((n) => n + 1);
  }

  const open = rows.filter((r) => !r[16]);
  const later = rows.filter((r) => r[16]);
  if (!rows.length && !error) return null;
  return (
    <section id="still-open" aria-labelledby="still-open-heading" className="mx-2.5 mt-3 border-0 border-t border-solid border-line pt-3">
      <h2 id="still-open-heading" className="m-0 text-[13px] font-semibold text-muted">Still open</h2>
      {error && <p className="meta">Couldn’t refresh open requests.</p>}
      {retry !== null && rows.some((r) => Number(r[0]) === retry) && (
        <p className="meta" role="status">This request is being updated. Please try again.</p>
      )}
      <ol className="m-0 list-none p-0">
        {open.slice(0, page).map(([id, bot, slug, thread, preview, carrier, minutes, wait, run, goal, goalThread, goalBot, routine, worker, why, stopped]) => (
          <li key={String(id)} className="border-0 border-b border-solid border-line py-2 last:border-0">
            <Link to={{ bot: String(slug), thread: String(thread), message: Number(id) }} className="tap block text-fg hover:text-link">
              <span className="line-clamp-2 text-[14px] leading-5 wrap-anywhere">{String(preview || "Message with attachment")}</span>
              <span className="mt-1 flex gap-1 text-[12px] text-muted">
                <span className="min-w-0 flex-1 wrap-anywhere">{String(carrier)} · {stopped ? "You stopped this" : waits[String(wait)] ?? String(wait)}</span>
                <span className="tabular-nums">{age(Number(minutes))}</span>
              </span>
            </Link>
            {!!why && <p className="mt-1 mb-0 text-[13px] wrap-anywhere">{wait === "dropped" ? "" : "Kept quiet after canceling a run. "}{String(why)}</p>}
            <div className="flex items-center gap-2 text-[12px]">
              {!!routine && !!worker && <Link className="tap text-link" to={{ bot: String(worker), tab: "routines" }}>Routine {String(routine).slice(0, 6)}</Link>}
              {!!run && <a className="tap text-link" href={`/workflow-runs/${encodeURIComponent(String(run))}`}>Run {String(run).slice(0, 6)}</a>}
              {!!goal && !!goalThread && !!goalBot && <Link className="tap text-link" to={{ bot: String(goalBot), thread: String(goalThread) }}>Goal {String(goal).slice(0, 6)}</Link>}
              <button type="button" data-dismiss-request className="tap ml-auto text-muted hover:text-fg" disabled={busy}
                onClick={() => void dismiss(String(bot), Number(id), wait === "dropped")}>{wait === "dropped" ? "Got it" : "Never mind"}</button>
            </div>
          </li>
        ))}
      </ol>
      <div className="flex justify-between text-[13px]">
        {offset > 0 && <button type="button" className="tap text-link" onClick={() => setOffset(offset - page)}>Previous</button>}
        {open.length > page && <button type="button" className="tap ml-auto text-link" onClick={() => setOffset(offset + page)}>More requests</button>}
      </div>
      {later.length > 0 && (
        <div data-set-for-later className="mt-2 text-[13px] text-muted">
          <h3 className="m-0 text-[13px] font-semibold">Set for later</h3>
          {later.slice(0, page).map((r) => (
            <div key={String(r[0])} className="flex items-center gap-2">
              <Link to={{ bot: String(r[2]), thread: String(r[3]), message: Number(r[0]) }} className="tap min-w-0 flex-1 hover:text-link">
                <time dateTime={String(r[16])}>{new Date(String(r[16])).toLocaleString(undefined, { dateStyle: "short", timeStyle: "short" })}</time>
                <span className="block truncate">{String(r[4] || "Message with attachment")}</span>
              </Link>
              <button className="tap shrink-0" type="button" disabled={busy} onClick={() => void dismiss(String(r[1]), Number(r[0]), false)}>Never mind</button>
            </div>
          ))}
          {laterOffset > 0 && <button type="button" className="tap" onClick={() => setLaterOffset(laterOffset - page)}>Previous scheduled</button>}
          {later.length > page && <button type="button" className="tap" onClick={() => setLaterOffset(laterOffset + page)}>More scheduled</button>}
        </div>
      )}
    </section>
  );
}
