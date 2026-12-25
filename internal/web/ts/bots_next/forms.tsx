// The New bot form and a bot's settings: the same fields, sent as ../bots/logic.ts
// botSpec and botPatch make them.

import { cloneElement, useEffect, useId, useLayoutEffect, useRef, useState, type FormEvent, type ReactElement, type ReactNode } from "react";
import { fetchJSON } from "../api/client";
import type { Bot, BotPatch, BotReflectResponse, BotRosterRow, BotSpec } from "../api/types.gen";
import { Unarchive } from "./archive";
import { botPatch, botSpec, slugify, type BotFormValues } from "../bots/logic";
import { tapTime } from "./openings";
import { cx, Dialog, IconButton, Time, useApp, useEngine } from "./ui";
import { GROUPS_QUERY, HOSTS_QUERY, MODELS_QUERY, refresh, settingsQuery, useQuery } from "./workspace_data";

export const browserTz = (): string => Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC";

export function formValues(form: HTMLFormElement, template = ""): BotFormValues {
  const d = new FormData(form);
  const v = (name: string): string => String(d.get(name) ?? "");
  return {
    name: v("name"), emoji: v("emoji"), slug: v("slug"), role: v("role"), template, primary: d.has("primary"), ownerMain: d.has("ownerMain"), legacyPrompt: d.has("legacyPrompt"),
    reflectEnabled: d.has("reflectEnabled"), reflectEveryHours: v("reflectEveryHours"), allowEmergencyNotices: d.has("allowEmergencyNotices"), modelGroup: v("modelGroup"),
    bgModelGroup: v("bgModelGroup"), preferModel: v("useFirst") === "model", bgPreferModel: v("bgUseFirst") === "model", model: v("model"), thinking: v("thinking"), bgModel: v("bgModel"), bgThinking: v("bgThinking"),
    runtime: v("runtime"), host: v("host"), notifyPolicy: v("notifyPolicy"), maxTurns: v("maxTurns"), quietStart: v("quietStart"), quietEnd: v("quietEnd"),
    quietTz: v("quietTz"), repo: v("repo"), repoUrl: v("repoUrl"), ...(d.has("commsShown") ? { commsWakes: d.has("commsWakes") } : {}),
  };
}

/** Field is one control with its label. */
export function Field({ label, hint, children }: { label: string; hint?: string; children: ReactElement<{ id?: string }> }): ReactNode {
  const id = useId();
  return <div className="min-w-0"><label htmlFor={id}>{label}{hint && <span className="meta"> ({hint})</span>}</label>{cloneElement(children, { id })}</div>;
}

export const FIELDS = "flex flex-wrap items-end gap-3 *:flex-1 *:basis-44";

type Defaults = Partial<BotFormValues>;

/** UseFirst is which of a group and a fixed model runs first, when a bot has both. */
function UseFirst({ name, label, model }: { name: string; label: string; model?: boolean }): ReactNode {
  return (
    <Field label={label} hint="the other is its backup"><select name={name} defaultValue={model ? "model" : "group"}>
      <option value="group">the model group</option><option value="model">the fixed model</option>
    </select></Field>
  );
}

interface Choices {
  groups: unknown[][];
  hosts: unknown[][];
  models: unknown[][];
}

/** useChoices are what ModelFields offer, or why there are none yet. A form without them is not sent: it would say that the bot has no model. */
function useChoices(): Choices | string {
  const asked = [useQuery(GROUPS_QUERY), useQuery(HOSTS_QUERY), useQuery(MODELS_QUERY)];
  const [groups, hosts, models] = asked.map((q) => q.rows);
  return groups && hosts && models ? { groups, hosts, models } : asked.find((q) => !q.rows && q.error)?.error || "Loading…";
}

/** ModelFields are what both forms say about how a bot runs. */
function ModelFields({ now, choices, isNew }: { now: Defaults; choices: Choices | string; isNew?: boolean }): ReactNode {
  if (typeof choices === "string") return <p className="meta">{choices}</p>; // the choices first: a select cannot start on one it does not have
  const { groups, hosts, models } = choices;
  const options = groups.map((g) => <option key={String(g[0])} value={String(g[0])}>{String(g[1])}</option>);
  return (
    <>
      <div className={FIELDS}>
        <Field label="Foreground model group" hint="chat"><select name="modelGroup" defaultValue={now.modelGroup ?? String(groups[0]?.[0] ?? "")}><option value="">none: the fixed model</option>{options}</select></Field>
        <Field label="Fixed model" hint="provider/model; optional with a group"><input name="model" className="mono" list="bots-next-models" placeholder="claude/claude-opus-5-6" defaultValue={now.model} /></Field>
        <UseFirst name="useFirst" label="Use first" model={now.preferModel} />
        <Field label="Thinking"><input name="thinking" defaultValue={now.thinking} /></Field>
      </div>
      <div className={FIELDS}>
        <Field label="Background model group" hint="routines"><select name="bgModelGroup" defaultValue={now.bgModelGroup ?? ""}><option value="">none: fixed, else as foreground</option>{options}</select></Field>
        <Field label="Fixed background model"><input name="bgModel" className="mono" list="bots-next-models" placeholder="empty: as foreground" defaultValue={now.bgModel} /></Field>
        <UseFirst name="bgUseFirst" label="Use first, background" model={now.bgPreferModel} />
        <Field label="Background thinking"><input name="bgThinking" defaultValue={now.bgThinking} /></Field>
      </div>
      <datalist id="bots-next-models">{models.map((m) => <option key={String(m[0])} value={String(m[0])}>{String(m[1])}</option>)}</datalist>
      <div className={FIELDS}>
        <Field label="Runtime"><select name="runtime" defaultValue={now.runtime ?? "paseo"}><option value="paseo">V1 Paseo (an agent on an enrolled host)</option><option value="container">V2 Container</option></select></Field>
        <Field label="Host"><select name="host" defaultValue={now.host ?? ""}><option value="">any connected host</option>{hosts.map((h) => <option key={String(h[0])}>{String(h[0])}</option>)}
          {now.host && !hosts.some((h) => h[0] === now.host) && <option>{now.host}</option>}</select></Field>
        <Field label="Turns at once" hint="1 always kept for chat; new bots default to 2">
          <input name="maxTurns" type="number" min={1} max={20} placeholder={isNew ? "2" : "1 (default)"} defaultValue={now.maxTurns ?? (isNew ? "2" : "")} />
        </Field>
      </div>
      <div className={FIELDS}>
        <Field label="Notifications"><select name="notifyPolicy" defaultValue={now.notifyPolicy ?? "important"}><option value="important">important (normal and urgent)</option><option value="all">all</option><option value="urgent_only">urgent only</option><option value="none">none</option></select></Field>
        <Field label="Quiet from"><input name="quietStart" type="time" defaultValue={now.quietStart} /></Field>
        <Field label="Quiet until"><input name="quietEnd" type="time" defaultValue={now.quietEnd} /></Field>
        <Field label="Quiet time zone"><input name="quietTz" placeholder={browserTz()} defaultValue={now.quietTz} /></Field>
      </div>
      <div className={FIELDS}>
        <Field label="Attached repository" hint="checkout path; optional"><input name="repo" className="mono" defaultValue={now.repo} /></Field>
        <Field label="Repository URL" hint="github.com/owner/name"><input name="repoUrl" className="mono" defaultValue={now.repoUrl} /></Field>
      </div>
    </>
  );
}

const STARTERS: [string, string][] = [["chief-of-staff", "🧭 Chief of Staff"], ["home-monitor", "🏠 Monitor"], ["blank", "🤖 Blank"]];

export function NewBot({ onClose }: { onClose: () => void }): ReactNode {
  const engine = useEngine();
  const hasPrimary = useApp((s) => s.roster.some((b) => b.primary && !b.archived));
  const bootRev = useApp((s) => s.bootRev);
  const presets = engine.boot.presets;
  const [preset, setPreset] = useState(presets[0]);
  const [name, setName] = useState("");
  const [slug, setSlug] = useState<string | null>(null); // null until edited: made from the name
  const [emoji, setEmoji] = useState(presets[0]?.emoji ?? "");
  const [role, setRole] = useState(presets[0]?.role ?? "");
  useEffect(() => {
    if (!preset && presets[0]) {
      setPreset(presets[0]);
      if (!emoji) setEmoji(presets[0].emoji);
      if (!role) setRole(presets[0].role);
    }
  }, [bootRev, preset, presets, emoji, role]);
  const choices = useChoices();
  const [busy, setBusy] = useState(false);
  const [problem, setProblem] = useState("");
  const form = useRef<HTMLFormElement>(null);
  const choose = (key: string): void => {
    const next = presets.find((p) => p.key === key);
    if (!next) return;
    if (next.key !== preset?.key) engine.haptics.play("tick");
    if (role === "" || role === preset?.role) setRole(next.role); // keep what was written
    setEmoji(next.emoji);
    setPreset(next);
  };
  const create = async (e: FormEvent): Promise<void> => {
    e.preventDefault();
    if (!form.current || busy) return;
    const tapped = tapTime();
    setBusy(true);
    setProblem("");
    try {
      const b = await fetchJSON<Bot, BotSpec>("POST", "/api/bots", botSpec(formValues(form.current, preset?.template), browserTz()), { redirectOnUnauthorized: true });
      await engine.created(b, tapped);
    } catch (err) {
      setProblem(err instanceof Error ? err.message : String(err));
      setBusy(false);
    }
  };
  return (
    <Dialog label="New bot" onClose={onClose} className="m-auto max-h-[92dvh] w-[min(40rem,100vw)] overflow-y-auto rounded-2xl border border-solid border-line bg-panel text-fg shadow-md max-md:mb-0 max-md:w-full max-md:rounded-b-none">
      <form ref={form} onSubmit={(e) => void create(e)} className="flex flex-col gap-4 p-5 pb-[calc(1.25rem+env(safe-area-inset-bottom,0px))]">
        <div className="flex items-center justify-between"><h2 className="text-lg font-semibold">New bot</h2><IconButton icon="close" label="Close" onClick={onClose} /></div>
        <Field label="Name"><input name="name" required maxLength={200} placeholder={preset?.key === "blank" ? "Chief" : preset?.label} value={name} onChange={(e) => setName(e.target.value)} data-autofocus /></Field>
        <div>
          <label htmlFor="new-bot-role">What should this bot do?</label>
          <div role="group" aria-label="Starter templates" className="mb-2 flex flex-wrap gap-1.5">
            {STARTERS.map(([key, label]) => (
              <button key={key} type="button" aria-pressed={preset?.key === key} onClick={() => choose(key)}
                className={cx("tap rounded-full border border-solid px-3 py-1 text-[13px]", preset?.key === key ? "border-accent bg-raised font-medium" : "border-line-strong")}>{label}</button>
            ))}
          </div>
          <textarea id="new-bot-role" name="role" rows={3} maxLength={2000} className="min-h-0" placeholder="Describe what it tracks, helps with, or watches in plain language…" value={role} onChange={(e) => setRole(e.target.value)} />
        </div>
        {!hasPrimary && <label className="check"><input type="checkbox" name="primary" onChange={() => engine.haptics.play("tick")} /> Primary bot (your Chief of Staff; pinned first and knows your live bot roster)</label>}
        <details>
          <summary className="tap py-1 font-medium text-fg-2" onClick={() => engine.haptics.play("tick")}>Advanced settings</summary>
          <div className="mt-3 flex flex-col gap-4">
            <Field label="Starter preset"><select value={preset?.key} onChange={(e) => choose(e.target.value)}>{presets.map((p) => <option key={p.key} value={p.key}>{p.label}</option>)}</select></Field>
            <div className={FIELDS}>
              <Field label="Slug" hint="its address"><input name="slug" className="mono" pattern="[a-z0-9][a-z0-9\-]{0,47}" placeholder="auto-generated" value={slug ?? (name ? slugify(name) : "")} onChange={(e) => setSlug(e.target.value || null)} /></Field>
              <Field label="Emoji"><input name="emoji" maxLength={16} value={emoji} onChange={(e) => setEmoji(e.target.value)} /></Field>
            </div>
            <ModelFields now={{}} choices={choices} isNew />
          </div>
        </details>
        {problem && <p role="alert" className="text-red">{problem}</p>}
        <div className="flex justify-end gap-2"><button type="button" className="btn" onClick={onClose}>Cancel</button><button type="submit" className="btn primary" disabled={busy || typeof choices === "string"}>{busy ? "Creating…" : "Create bot"}</button></div>
      </form>
    </Dialog>
  );
}

const both = (a: unknown, b: unknown): string => (a || b ? `${String(a)}/${String(b)}` : "");

export function Settings({ bot }: { bot: BotRosterRow }): ReactNode {
  const { rows, error } = useQuery(settingsQuery(bot.id));
  const changed = useRef(false); // the reader has begun to change them
  const drawn = useRef("");
  const box = useRef<HTMLDivElement>(null);
  const at = useRef<{ field: number; from: number | null; to: number | null } | null>(null); // where the reader is in a form about to be made anew
  useLayoutEffect(() => {
    const was = at.current;
    at.current = null;
    if (!was) return;
    const el = box.current?.querySelector("form")?.elements[was.field];
    if (!(el instanceof HTMLElement)) return;
    el.focus({ preventScroll: true });
    if (was.from !== null && (el instanceof HTMLInputElement || el instanceof HTMLTextAreaElement)) el.setSelectionRange(was.from, was.to);
  });
  const r = rows?.[0];
  if (!r) return <p className={error ? "text-red" : "meta"}>{error || "Loading…"}</p>;
  const s = r.map((x) => (x == null ? "" : String(x)));
  const col = (i: number): string => s[i] ?? "";
  const now: Defaults = {
    name: col(0), emoji: col(1), role: col(2), primary: r[3] === true, modelGroup: col(4), bgModelGroup: col(5), model: both(col(6), col(7)), thinking: col(8),
    bgModel: both(col(9), col(10)), bgThinking: col(11), runtime: col(12), host: col(13), notifyPolicy: col(14), quietStart: col(15), quietEnd: col(16),
    quietTz: col(17), repo: col(18), repoUrl: col(19), preferModel: r[20] === true, bgPreferModel: r[21] === true, ownerMain: r[22] === true, legacyPrompt: r[23] === true, commsWakes: r[24] === true, allowEmergencyNotices: r[25] === true, maxTurns: col(26),
    reflectEnabled: r[27] === true, reflectEveryHours: col(28),
  };
  // It shows the last answer it had until a new one comes, and starts over with that when it says otherwise: saved as they
  // were, old settings would undo what was changed since. What the reader has begun to change stays, and so does their place.
  const next = JSON.stringify(now);
  if (!changed.current && next !== drawn.current) {
    const el = document.activeElement;
    const field = [...(box.current?.querySelector("form")?.elements ?? [])].indexOf(el as Element);
    const text = el instanceof HTMLInputElement || el instanceof HTMLTextAreaElement ? el : null;
    at.current = field < 0 ? null : { field, from: text?.selectionStart ?? null, to: text?.selectionEnd ?? null };
    drawn.current = next;
  }
  return <div ref={box} className="flex flex-col gap-5" onInput={() => { changed.current = true; }}><SettingsForm key={drawn.current} bot={bot} now={now} last={{ at: col(29), status: col(30), summary: col(31) }} /></div>;
}

/** LastReflection is the bot's newest reflection: when the last good one was, and what became of the newest. */
interface LastReflection {
  at: string;
  status: string;
  summary: string;
}

const REFLECTING: Record<string, string> = { queued: "Reflection queued.", starting: "Reflecting now…", running: "Reflecting now…", canceled: "The last try was canceled." };

/** Reflection is when the bot goes over what happened and tidies its own memory and skills, how that last went, and a way to have it now. */
function Reflection({ bot, now, last }: { bot: BotRosterRow; now: Defaults; last: LastReflection }): ReactNode {
  const engine = useEngine();
  const busy = last.status === "queued" || last.status === "starting" || last.status === "running";
  useEffect(() => {
    if (!busy) return;
    const timer = setInterval(() => void refresh(), 5000); // no stream tells of it
    return () => clearInterval(timer);
  }, [busy]);
  const reflect = async (): Promise<void> => {
    engine.haptics.play("tick");
    const url = `/api/bots/${encodeURIComponent(bot.id)}/reflect`;
    if (await engine.attempt(() => fetchJSON<BotReflectResponse>("POST", url, {}, { redirectOnUnauthorized: true }), "Reflecting in the background.")) await refresh();
  };
  return (
    <section aria-label="Reflection" className="flex flex-col gap-3 rounded-xl border border-solid border-line p-3.5">
      <label className="check"><input type="checkbox" name="reflectEnabled" defaultChecked={now.reflectEnabled} onChange={() => engine.haptics.play("tick")} /> Learn in the background (it goes over recent chats and failures, and tidies its own memory and skills; it never posts or notifies you)</label>
      <div className={FIELDS}>
        <Field label="At most every" hint="hours, 1 to 168"><input name="reflectEveryHours" type="number" min={1} max={168} step={1} required defaultValue={now.reflectEveryHours} /></Field>
        <div><button type="button" className="btn" disabled={busy || bot.archived || bot.status === "paused"} onClick={() => void reflect()}>Reflect now</button></div>
      </div>
      <p className="meta wrap-anywhere" role="status">
        {last.at ? <>Last reflected <Time at={last.at} />. </> : "Not reflected yet. "}
        {last.status === "failed" ? <span className="text-red">The last try failed: {last.summary}</span> : last.status === "succeeded" ? last.summary : REFLECTING[last.status]}
      </p>
    </section>
  );
}

function SettingsForm({ bot, now, last }: { bot: BotRosterRow; now: Defaults; last: LastReflection }): ReactNode {
  const engine = useEngine();
  const choices = useChoices();
  const base = `/api/bots/${encodeURIComponent(bot.id)}`;
  const put = (patch: BotPatch, done: string): Promise<boolean> =>
    engine.attempt(() => fetchJSON<Bot, BotPatch>("PUT", base, patch, { redirectOnUnauthorized: true }), done);
  const save = async (e: FormEvent<HTMLFormElement>): Promise<void> => {
    e.preventDefault();
    if (await put(botPatch(formValues(e.currentTarget), browserTz()), "Saved.")) await refresh();
  };
  const archive = async (): Promise<void> => {
    if (!confirm(`Archive ${bot.name}? Its history stays readable, and you can bring it back.`)) return;
    await engine.archive(bot);
  };
  return (
    <>
    {bot.archived && <Unarchive bot={bot} />}
    <form onSubmit={(e) => void save(e)} className="flex flex-col gap-4" aria-label="Bot settings">
      <div className={FIELDS}>
        <Field label="Name"><input name="name" required defaultValue={now.name} /></Field>
        <Field label="Emoji"><input name="emoji" maxLength={16} defaultValue={now.emoji} /></Field>
      </div>
      <Field label="Role"><textarea name="role" rows={3} maxLength={2000} className="min-h-0" defaultValue={now.role} /></Field>
      <label className="check"><input type="checkbox" name="primary" defaultChecked={now.primary} onChange={() => engine.haptics.play("tick")} /> Primary bot (Chief of Staff; pinned first and knows your live bot roster)</label>
      <label className="check"><input type="checkbox" name="ownerMain" defaultChecked={now.ownerMain} onChange={() => engine.haptics.play("tick")} /> Only you and the bot in the main chat (it does its other work in the background, and posts here when it needs you)</label>
      <label className="check"><input type="checkbox" name="allowEmergencyNotices" defaultChecked={now.allowEmergencyNotices} onChange={() => engine.haptics.play("tick")} /> Allow emergency notices (sounds like an alarm even at night — only for real emergencies such as a locked-out guest, heating failure with guests or a pet inside or freezing pipes, fire, flood, break-in, or someone in danger)</label>
      <label className="check"><input type="checkbox" name="legacyPrompt" defaultChecked={now.legacyPrompt} onChange={() => engine.haptics.play("tick")} /> Use legacy prompt (keep the previous prompt format; the bot is not told About you)</label>
      <input type="hidden" name="commsShown" />
      <label className="check"><input type="checkbox" name="commsWakes" defaultChecked={now.commsWakes} onChange={() => engine.haptics.play("tick")} /> Topics in Channels may wake it. Off: no topic wakes it, not even you, and its instructions do not mention Channels</label>
      <Reflection bot={bot} now={now} last={last} />
      <ModelFields now={now} choices={choices} />
      <div className="flex flex-wrap gap-2">
        <button className="btn primary" type="submit" disabled={bot.archived || typeof choices === "string"}>Save settings</button>
        {!bot.archived && (bot.status === "paused"
          ? <button className="btn" type="button" onClick={() => { engine.haptics.play("tick"); void put({ status: "active" }, "Resumed."); }}>Resume bot</button>
          : <button className="btn" type="button" onClick={() => { engine.haptics.play("tick"); void put({ status: "paused" }, "Paused."); }}>Pause bot</button>)}
        {!bot.archived && <button className="btn ghost" type="button" onClick={() => void archive()}>Archive</button>}
      </div>
    </form>
    </>
  );
}
