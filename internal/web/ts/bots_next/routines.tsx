// The workspace's Routines tab: each routine with its gate, its actions and its firing log, and
// the form that makes or edits one.

import { useRef, useState, type FormEvent, type ReactNode } from "react";
import { fetchJSON } from "../api/client";
import type { BotGateTest, BotGateTestRequest, BotRosterRow, BotRoutine, BotRoutineSpec, BotRunResponse } from "../api/types.gen";
import { localInputValue, routineSpec } from "../bots/logic";
import { browserTz, Field, FIELDS } from "./forms";
import { cx, LocalText, Time, useEngine } from "./ui";
import { cadenceText, everyText, firingLabel, firingsQuery, refresh, ROUTINE_HOSTS_QUERY, routineRow, routinesQuery, useQuery, type RoutineRow } from "./workspace_data";

export function RoutinesTab({ bot }: { bot: BotRosterRow }): ReactNode {
  const { rows, error } = useQuery(routinesQuery(bot.id));
  const [editing, setEditing] = useState<RoutineRow | "new" | null>(null);
  const base = `/api/bots/${encodeURIComponent(bot.id)}`;
  return (
    <div className="flex flex-col gap-4">
      {editing ? <RoutineForm key={editing === "new" ? "new" : editing.id} base={base} routine={editing === "new" ? null : editing} onDone={() => setEditing(null)} />
        : !bot.archived && <button type="button" className="btn self-start" onClick={() => setEditing("new")}>+ New routine</button>}
      {error && <p className="text-red">{error}</p>}
      {rows?.map((r) => {
        const routine = routineRow(r);
        return <RoutineCard key={routine.id} base={base} routine={routine} onEdit={() => setEditing(routine)} />;
      })}
      {rows && !rows.length && <p className="meta">No routines yet.</p>}
    </div>
  );
}

const STATUS: Record<string, [string, string]> = { active: ["active", "green"], auto_paused: ["paused after failures", "red"], paused: ["paused", "orange"] };

function RoutineCard({ base, routine: r, onEdit }: { base: string; routine: RoutineRow; onEdit: () => void }): ReactNode {
  const engine = useEngine();
  const gate = useGateTest();
  const [log, setLog] = useState(false);
  const url = `${base}/routines/${encodeURIComponent(r.id)}`;
  const run = (): Promise<boolean> => engine.attempt(() => fetchJSON<BotRunResponse>("POST", `${url}/run`, {}, { redirectOnUnauthorized: true }), "Queued: its turn runs next.");
  const act = async (fn: () => Promise<unknown>, done: string): Promise<void> => {
    if (await engine.attempt(fn, done)) await refresh();
  };
  const setStatus = (status: string, done: string): Promise<void> => act(() => fetchJSON<BotRoutine, BotRoutineSpec>("PUT", url, { status }, { redirectOnUnauthorized: true }), done);
  const [label, color] = STATUS[r.status] ?? [r.status, ""];
  return (
    <article data-routine={r.id} className="rounded-xl border border-solid border-line p-3.5">
      <h3 className="flex flex-wrap items-center gap-1.5 text-[14.5px] font-semibold">{r.name} <span className={cx("badge", color)}>{label}</span><span className="badge">{r.modelClass} model</span>{r.isolated && <span className="badge">isolated</span>}{r.postsToMain && <span className="badge">posts to the main chat</span>}{r.host && <span className="badge">on {r.host}</span>}</h3>
      <p className="meta mt-1">
        {cadenceText(r)}{r.runAt && <> at <Time at={r.runAt} /></>}{r.tooLateAfter && <> · too late after <Time at={r.tooLateAfter} /></>}{r.cron && ` (${r.tz})`}{r.nextAt && <> · next <Time at={r.nextAt} /></>} · {r.fired} fired, {r.skipped} skipped{r.statusReason && <> · <LocalText text={r.statusReason} /></>}
      </p>
      {r.hostOff && <p className="mt-1 text-[13px] text-orange wrap-anywhere" role="status" data-host-off>It does not run now: <LocalText text={r.hostOff} />. It runs once that computer is back, and does not move to another.</p>}
      {r.gate && <p className="meta mt-1 wrap-anywhere">Gate (runs first, no model): <code>{r.gate}</code></p>}
      <p className="mt-2 max-h-48 overflow-y-auto whitespace-pre-wrap rounded-lg bg-subtle p-2.5 text-[13px] wrap-anywhere">{r.instructions}</p>
      <div className="mt-3 flex flex-wrap gap-2">
        <button type="button" className="btn sm" onClick={() => void run()}>Run now</button>
        {r.gate && <button type="button" className="btn sm" disabled={gate.busy} title="Run its gate once now: no model, no turn, nothing recorded" onClick={() => void gate.test(`${url}/test-gate`, {})}>{gate.busy ? "Testing…" : "Test gate"}</button>}
        {r.status === "active" && <button type="button" className="btn sm" onClick={() => { engine.haptics.play("tick"); void setStatus("paused", "Paused."); }}>Pause</button>}
        {(r.status === "paused" || r.status === "auto_paused") && <button type="button" className="btn sm" onClick={() => { engine.haptics.play("tick"); void setStatus("active", "Resumed."); }}>Resume</button>}
        <button type="button" className="btn sm" onClick={onEdit}>Edit</button>
        <button type="button" className="btn sm ghost" onClick={() => {
          if (confirm(`Delete the routine ${r.name}?`)) void act(() => fetchJSON("DELETE", url, undefined, { redirectOnUnauthorized: true }), "Deleted.");
        }}>Delete</button>
      </div>
      {gate.result && <GateResult result={gate.result} />}
      <details className="mt-2.5" onToggle={(e) => setLog(e.currentTarget.open)}>
        <summary className="tap py-1 text-xs font-medium text-muted" onClick={() => engine.haptics.play("tick")}>Firing log</summary>
        {log && <Firings routineId={r.id} />}
      </details>
    </article>
  );
}

function Firings({ routineId }: { routineId: string }): ReactNode {
  const { rows, error } = useQuery(firingsQuery(routineId));
  if (!rows) return <p className="meta">{error || "Loading…"}</p>;
  if (!rows.length) return <p className="meta">It has not fired yet.</p>;
  return (
    <ul className="mt-1 flex flex-col gap-1.5 text-[12.5px]">
      {rows.map((r) => {
        const [id, kind, status, reason, gate, turn, by, at] = r.map((x) => (x == null ? "" : String(x)));
        const [label, color] = firingLabel(status ?? "", turn ?? "");
        return (
          <li key={id} className="wrap-anywhere"><span className={cx("badge", color)}>{label}</span> <Time at={at ?? ""} />
            <span className="meta">{kind === "manual" && ` · run now by ${by}`}{gate && ` · ${gate}`}{reason && <> · <LocalText text={reason} /></>}</span></li>
        );
      })}
    </ul>
  );
}

function useGateTest(): { busy: boolean; result: BotGateTest | null; test: (url: string, body: BotGateTestRequest | Record<string, never>) => Promise<void> } {
  const engine = useEngine();
  const [busy, setBusy] = useState(false);
  const [result, setResult] = useState<BotGateTest | null>(null);
  return {
    busy,
    result,
    async test(url, body) {
      setBusy(true);
      await engine.attempt(async () => setResult(await fetchJSON<BotGateTest>("POST", url, body, { redirectOnUnauthorized: true })));
      setBusy(false);
    },
  };
}

function GateResult({ result: g }: { result: BotGateTest }): ReactNode {
  const [label, color] = !g.ok ? ["Fails: the routine would not run", "red"] : g.wakeAgent ? ["Wakes the agent", "blue"] : ["Skips: no model run", "green"];
  const facts = [g.validJson ? "valid JSON" : "not valid JSON", `wakeAgent ${g.wakeAgent}`, `exit ${g.exitCode}`, g.durationMs && `${g.durationMs} ms`, g.host && `on ${g.host}`];
  const output = (name: string, text: string, open: boolean): ReactNode => (
    <details open={open}><summary className="meta">{name}</summary><pre className="m-0 max-h-60 overflow-auto rounded-lg bg-panel p-2">{text || "(empty)"}</pre></details>
  );
  return (
    <div data-gate-result className="mt-3 flex flex-col gap-1.5 rounded-lg bg-subtle p-2.5 text-[13px]" role="status">
      <p><span className={cx("badge", color)}>{label}</span> <span className="meta">{facts.filter(Boolean).join(" · ")}</span></p>
      {g.error && <p className="text-red">{g.error}</p>}
      {g.summary && <p>{g.summary}</p>}
      {g.data != null && <pre className="m-0 overflow-auto">{JSON.stringify(g.data)}</pre>}
      {output("stdout", g.stdout, !g.ok)}
      {output("stderr", g.stderr, g.stderr !== "")}
    </div>
  );
}

function RoutineForm({ base, routine: r, onDone }: { base: string; routine: RoutineRow | null; onDone: () => void }): ReactNode {
  const engine = useEngine();
  const form = useRef<HTMLFormElement>(null);
  const gate = useGateTest();
  const { rows: hosts } = useQuery(ROUTINE_HOSTS_QUERY);
  const [cadence, setCadence] = useState(r?.runAt ? "at" : r?.everySeconds != null ? "every" : "cron");
  const save = async (e: FormEvent<HTMLFormElement>): Promise<void> => {
    e.preventDefault();
    const d = new FormData(e.currentTarget);
    const v = (name: string): string => String(d.get(name) ?? "");
    const spec = routineSpec({
      name: v("name"), instructions: v("instructions"), cadence, cron: v("cron"), tz: v("tz"), every: v("every"), at: v("at"), tooLateAfter: v("tooLateAfter"), gateCommand: v("gateCommand"),
      overlapPolicy: v("overlapPolicy"), modelClass: v("modelClass"), maxConsecutiveFailures: v("maxConsecutiveFailures"), isolatedSession: d.has("isolatedSession"), postsToMain: d.has("postsToMain"), host: v("host"),
    }, browserTz());
    const ok = await engine.attempt(() => fetchJSON<BotRoutine, BotRoutineSpec>(r ? "PUT" : "POST", r ? `${base}/routines/${encodeURIComponent(r.id)}` : `${base}/routines`, spec,
      { redirectOnUnauthorized: true }), "Saved.");
    if (!ok) return;
    onDone();
    await refresh();
  };
  const testGate = (): void => {
    const gateCommand = String(new FormData(form.current ?? undefined).get("gateCommand") ?? "").trim();
    if (gateCommand) void gate.test(`${base}/test-gate`, { gateCommand });
    else engine.say("Write a gate command to test first.", true);
  };
  return (
    <form ref={form} onSubmit={(e) => void save(e)} aria-label={r ? `Edit ${r.name}` : "New routine"} className="flex flex-col gap-3.5 rounded-xl border border-solid border-line bg-subtle p-3.5">
      <h3 className="font-semibold">{r ? `Edit ${r.name}` : "New routine"}</h3>
      <Field label="Name"><input name="name" required maxLength={200} defaultValue={r?.name} /></Field>
      <Field label="Instructions"><textarea name="instructions" rows={4} required className="min-h-0" defaultValue={r?.instructions} /></Field>
      <div role="radiogroup" aria-label="When it runs" className="flex flex-wrap gap-4">
        {([["cron", "cron"], ["every", "every"], ["at", "once"]] as const).map(([value, label]) => (
          <label key={value} className="check"><input type="radio" name="cadence" value={value} checked={cadence === value} onChange={() => { engine.haptics.play("tick"); setCadence(value); }} /> {label}</label>
        ))}
      </div>
      {cadence === "cron" && <div className={FIELDS}><Field label="Cron"><input name="cron" className="mono" placeholder="0 7 * * *" defaultValue={r?.cron} /></Field><Field label="Time zone"><input name="tz" placeholder={browserTz()} defaultValue={r?.cron ? r.tz : ""} /></Field></div>}
      {cadence === "every" && <Field label="Every" hint="at least 1m"><input name="every" className="mono" placeholder="1h" defaultValue={r?.everySeconds != null ? everyText(r.everySeconds) : ""} /></Field>}
      {cadence === "at" && <div className={FIELDS}><Field label="At"><input name="at" type="datetime-local" defaultValue={r?.runAt ? localInputValue(r.runAt) : ""} /></Field><Field label="Too late after" hint="optional: from then on it does not run, and the bot is told"><input name="tooLateAfter" type="datetime-local" defaultValue={r?.tooLateAfter ? localInputValue(r.tooLateAfter) : ""} /></Field></div>}
      <div className="flex flex-wrap items-end gap-2 *:first:flex-1 *:first:basis-44">
        <Field label="Gate command" hint={'optional: runs first at no model cost; its last line must be {"wakeAgent": true|false}, at exit 0, or the slot fails'}><input name="gateCommand" className="mono" defaultValue={r?.gate} /></Field>
        <button type="button" className="btn" disabled={gate.busy} title="Run this command once on the bot's host now: no model, no turn, nothing saved" onClick={testGate}>{gate.busy ? "Testing…" : "Test gate"}</button>
      </div>
      {gate.result && <GateResult result={gate.result} />}
      <div className={FIELDS}>
        <Field label="If its last turn is unfinished"><select name="overlapPolicy" defaultValue={r?.overlap ?? "skip"}><option value="skip">skip the slot</option><option value="queue">queue another</option></select></Field>
        <Field label="Model"><select name="modelClass" defaultValue={r?.modelClass ?? "background"}><option value="background">background</option><option value="foreground">foreground</option></select></Field>
        <Field label="Pause after failures" hint="0 never"><input name="maxConsecutiveFailures" type="number" min={0} max={100} defaultValue={r?.maxFailures ?? 3} /></Field>
      </div>
      <Field label="Computer" hint="another than the bot's: the two do not wait for each other, so it runs also when the bot's is dead">
        {hosts ? (
          <select name="host" defaultValue={r?.host ?? ""}><option value="">the bot's own{r?.botHost ? ` (${r.botHost})` : ""}</option>
            {[...new Set([...hosts.map((h) => String(h[0])), ...(r?.host ? [r.host] : [])])].map((h) => <option key={h} value={h}>{h}</option>)}</select>
        ) : <input name="host" readOnly defaultValue={r?.host ?? ""} />}
      </Field>
      <label className="check"><input type="checkbox" name="isolatedSession" defaultChecked={r?.isolated ?? true} onChange={() => engine.haptics.play("tick")} /> isolated session (its own agent, not the chat's; uncheck to share it)</label>
      <label className="check"><input type="checkbox" name="postsToMain" defaultChecked={r?.postsToMain ?? false} onChange={() => engine.haptics.play("tick")} /> posts to the main chat (for you to read, when that chat is only you and the bot; else its posts go to the background)</label>
      <div className="flex gap-2"><button className="btn primary" type="submit">Save routine</button><button className="btn" type="button" onClick={onDone}>Cancel</button></div>
    </form>
  );
}
