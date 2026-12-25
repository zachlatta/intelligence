// The workspace's Goals tab: start one, and see, answer, pause, resume or cancel what is open.

import { useState, type FormEvent, type ReactNode } from "react";
import { fetchJSON } from "../api/client";
import type { BotGoal, BotRosterRow } from "../api/types.gen";
import { goalEventsQuery, goalsQuery } from "../bots/logic";
import { Engine } from "./engine";
import { AnswerButton, cx, Link, useEngine } from "./ui";
import { refresh, useQuery } from "./workspace_data";

const OPEN = new Set(["queued", "active", "auditing", "needs_input", "paused"]);

export function goalStatus(st: string): string {
  return { active: "Working", auditing: "Auditing", needs_input: "Needs your answer", queued: "Queued", paused: "Paused", completed: "Completed", canceled: "Canceled" }[st] ?? st;
}

function creator(c: string): string {
  return { owner: "You", bot: "Self-assigned", routine: "Routine", delegate: "Delegated" }[c] ?? c;
}

export function goalStats(g: { roundCount: number; maxRounds: number; elapsedMs: number; tokensUsed: number }): string {
  const min = Math.floor(g.elapsedMs / 60_000);
  const time = min < 1 ? `${Math.floor(g.elapsedMs / 1000)}s` : min < 60 ? `${min}m` : `${Math.floor(min / 60)}h${min % 60}m`;
  const n = g.tokensUsed;
  const tokens = n < 1000 ? String(n) : n < 1_000_000 ? `${(n / 1000).toFixed(1)}k` : `${(n / 1_000_000).toFixed(1)}M`;
  return `Round ${g.roundCount}/${g.maxRounds} · ${time}${n ? ` · ${tokens} tok` : ""}`;
}

interface GoalRow {
  id: string;
  threadId: string;
  title: string;
  objective: string;
  criteria: string;
  status: string;
  createdBy: string;
  roundCount: number;
  maxRounds: number;
  tokensUsed: number;
  elapsedMs: number;
  lastProgress: string;
  blockedReason: string;
  auditSummary: string;
}

function goalRow(r: unknown[]): GoalRow {
  const s = (i: number): string => (r[i] == null ? "" : String(r[i]));
  const n = (i: number): number => Number(r[i] ?? 0) || 0;
  return {
    id: s(0), threadId: s(2), title: s(3), objective: s(4), criteria: s(5), status: s(6), createdBy: s(7), roundCount: n(8), maxRounds: n(9),
    tokensUsed: n(13), elapsedMs: n(14), lastProgress: s(15), blockedReason: s(16), auditSummary: s(18),
  };
}

export function GoalsTab({ bot }: { bot: BotRosterRow }): ReactNode {
  const engine = useEngine();
  const { rows, error } = useQuery(goalsQuery(bot.id));
  const [making, setMaking] = useState(false);
  const goals = (rows ?? []).map(goalRow);
  const open = goals.filter((g) => OPEN.has(g.status));
  const past = goals.filter((g) => !OPEN.has(g.status));
  const running = open.filter((g) => g.status === "active" || g.status === "auditing").length;
  const most = Number(rows?.[0]?.[22] ?? 0) || 0;
  const create = async (e: FormEvent<HTMLFormElement>): Promise<void> => {
    e.preventDefault();
    const d = new FormData(e.currentTarget);
    const field = (name: string): string => String(d.get(name) ?? "").trim();
    if (!field("objective")) return;
    const ok = await engine.attempt(() => fetchJSON<BotGoal>("POST", `/api/bots/${encodeURIComponent(bot.id)}/goals`,
      { objective: field("objective"), title: field("title"), criteria: field("criteria") }, { redirectOnUnauthorized: true }), "Goal created: it works in a thread of its own.");
    if (!ok) return;
    setMaking(false);
    await refresh();
  };
  return (
    <div className="flex flex-col gap-3">
      {!bot.archived && !making && <button type="button" className="btn self-start" onClick={() => setMaking(true)}>+ New goal</button>}
      {making && (
        <form onSubmit={(e) => void create(e)} className="flex flex-col gap-3 rounded-xl border border-solid border-line bg-subtle p-3.5" aria-label="New goal">
          <div><label htmlFor="goal-objective">Objective</label><textarea id="goal-objective" name="objective" rows={3} required className="min-h-0" placeholder={`What should ${bot.name} accomplish end-to-end?`} /></div>
          <div><label htmlFor="goal-title">Title <span className="meta">(optional)</span></label><input id="goal-title" name="title" maxLength={160} /></div>
          <div><label htmlFor="goal-criteria">Verifiable finish criteria <span className="meta">(optional; checked during self-audit)</span></label><textarea id="goal-criteria" name="criteria" rows={2} className="min-h-0" /></div>
          <div className="flex gap-2"><button className="btn primary" type="submit">Start goal</button><button className="btn" type="button" onClick={() => setMaking(false)}>Cancel</button></div>
        </form>
      )}
      {error && <p className="text-red">{error}</p>}
      {most > 0 && (running > 1 || open.some((g) => g.status === "queued")) && (
        <p className="meta" data-goals-at-once>{most === 1 ? "It works on one goal at a time" : `Working on ${running} of at most ${most} goals at once`}; the others wait, oldest first. <Link to={{ bot: Engine.refOf(bot), tab: "settings" }} className="text-link hover:underline">Change it in Settings</Link></p>
      )}
      {open.map((g) => <GoalCard key={g.id} bot={bot} goal={g} open />)}
      {rows && !open.length && <p className="meta">No open goals. Type <span className="mono">/goal &lt;objective&gt;</span> in chat, or start one here.</p>}
      {past.length > 0 && (
        <details>
          <summary className="tap py-1 text-[13px] font-medium text-muted" onClick={() => engine.haptics.play("tick")}>Completed &amp; canceled ({past.length})</summary>
          <div className="mt-2 flex flex-col gap-3">{past.map((g) => <GoalCard key={g.id} bot={bot} goal={g} open={false} />)}</div>
        </details>
      )}
    </div>
  );
}

function GoalCard({ bot, goal: g, open }: { bot: BotRosterRow; goal: GoalRow; open: boolean }): ReactNode {
  const engine = useEngine();
  const [timeline, setTimeline] = useState(false);
  const act = async (op: "pause" | "resume" | "cancel"): Promise<void> => {
    if (await engine.goalAction(bot.id, g.id, op)) await refresh();
  };
  const can = (...st: string[]): boolean => st.includes(g.status);
  return (
    <article data-goal={g.id} className="rounded-xl border border-solid border-line p-3.5">
      <div className="flex items-start justify-between gap-2"><h3 className="min-w-0 text-[14.5px] font-semibold wrap-anywhere">
        <Link to={{ bot: Engine.refOf(bot), thread: g.threadId === bot.defaultThreadId ? "" : g.threadId }} className="tap inline-flex items-center text-link hover:underline">{g.title}</Link>
      </h3><span className="meta mono">{g.id.slice(0, 8)}</span></div>
      <div className="mt-1.5 flex flex-wrap items-center gap-1.5">
        <span className={cx("badge", can("needs_input") ? "orange" : can("active", "auditing", "completed") && "green")}>{goalStatus(g.status)}</span>
        <span className="badge">{creator(g.createdBy)}</span>
        <span className="meta tabular-nums">{goalStats(g)}</span>
      </div>
      {open ? (
        <>
          <Part name="Objective" text={g.objective} />
          <Part name="Verifiable criteria" text={g.criteria} />
          {g.blockedReason ? <Part name="Its question" text={g.blockedReason} /> : <Part name="Latest progress" text={g.lastProgress} />}
          <div className="mt-3 flex flex-wrap gap-2">
            {can("active", "auditing", "queued") && <button type="button" className="btn sm" onClick={() => { engine.haptics.play("tick"); void act("pause"); }}>Pause</button>}
            {can("needs_input") && !bot.archived && <AnswerButton bot={bot} goal={g} />}
            {can("paused", "queued") && <button type="button" className="btn sm" onClick={() => { engine.haptics.play("tick"); void act("resume"); }}>Resume</button>}
            <button type="button" className="btn sm" onClick={() => void act("cancel")}>Cancel</button>
          </div>
        </>
      ) : g.auditSummary ? <Part name="Audit summary" text={g.auditSummary} /> : <Part name="Last progress" text={g.lastProgress} />}
      <details className="mt-2.5" onToggle={(e) => setTimeline(e.currentTarget.open)}>
        <summary className="tap py-1 text-xs font-medium text-muted" onClick={() => engine.haptics.play("tick")}>Activity timeline</summary>
        {timeline && <Timeline goalId={g.id} />}
      </details>
    </article>
  );
}

function Part({ name, text }: { name: string; text: string }): ReactNode {
  if (!text) return null;
  return <div className="mt-2.5 text-[13px]"><div className="text-[11.5px] font-medium text-muted">{name}</div><div className="whitespace-pre-wrap wrap-anywhere">{text}</div></div>;
}

function Timeline({ goalId }: { goalId: string }): ReactNode {
  const { rows, error } = useQuery(goalEventsQuery(goalId));
  if (error) return <p className="meta">Could not load events.</p>;
  if (!rows) return <p className="meta">Loading…</p>;
  if (!rows.length) return <p className="meta">No events yet.</p>;
  return (
    <ul className="mt-1 flex flex-col gap-1 text-xs">
      {rows.slice(0, 20).map((r) => (
        <li key={String(r[0])} className="flex gap-2"><span className="shrink-0 font-semibold text-muted">{Number(r[1]) > 0 && `R${String(r[1])} `}{String(r[2])}</span><span className="wrap-anywhere">{String(r[6] || r[5] || r[3] || "")}</span></li>
      ))}
    </ul>
  );
}
