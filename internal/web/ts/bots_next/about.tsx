// About you: what every bot knows about the owner. The primary bot keeps it up to date as they talk;
// here the owner reads it, edits it, and sees and reverts every update. Its HTML is the server's, in a
// <template> in the page's own address, as a living page's is (reader.tsx).

import { useEffect, useRef, useState, type ReactNode } from "react";
import { APIError, fetchJSON } from "../api/client";
import type { BotOwnerProfileRevertRequest, BotOwnerRules, BotOwnerRulesRequest } from "../api/types.gen";
import { ABOUT_QUERY, aboutRow, changes, MAX_BYTES, PROMPT_CHARS, plainLine, updateRow, UPDATES_SHOWN, updatesQuery, type About, type Update } from "./about_data";
import { Html } from "./message";
import { routeURL } from "./router";
import { cx, IconButton, Link, Time, useApp, useEngine } from "./ui";
import { refresh, useQuery } from "./workspace_data";

const PROFILE = "/api/bots/profile";
const signedIn = { redirectOnUnauthorized: true };
const problemOf = (err: unknown): string => (err instanceof Error ? err.message : String(err));

/** Draft is an edit begun: the text, and the SHA-256 of the one it was made from ("new": there was none). */
interface Draft {
  text: string;
  from: string;
}

let kept: Draft | null = null; // an edit left without saving goes on when About you is opened again
let shownHTML: string | null = null; // shown at once when opened again, then brought up to date

export function aboutFrom(doc: Document): string | null {
  return doc.querySelector<HTMLTemplateElement>("template#bots-next-about")?.innerHTML ?? null;
}

export function resetAboutForTest(): void {
  kept = null;
  shownHTML = null;
}

const names = (all: string[]): string => (all.length < 2 ? (all[0] ?? "") : `${all.slice(0, -1).join(", ")} and ${all[all.length - 1]}`);

export function AboutYou(): ReactNode {
  const engine = useEngine();
  const [html, setHTML] = useState<string | null>(() => shownHTML ?? aboutFrom(document));
  const [problem, setProblem] = useState("");
  const [draft, setDraft] = useState<Draft | null>(kept);
  const [shown, setShown] = useState(UPDATES_SHOWN);
  const about = useQuery(ABOUT_QUERY);
  const updates = useQuery(updatesQuery(shown));
  const live = useRef(true);
  const load = async (): Promise<void> => {
    try {
      const [r] = await Promise.all([fetch(routeURL({ about: true }), { credentials: "same-origin" }), refresh()]);
      const got = r.ok ? aboutFrom(new DOMParser().parseFromString(await r.text(), "text/html")) : null;
      if (got === null) throw new Error("Could not load About you.");
      shownHTML = got;
      if (!live.current) return;
      setHTML(got);
      setProblem("");
    } catch (err) {
      if (live.current) setProblem(problemOf(err));
    }
  };
  // a turn that ends may mean a bot changed it, or passed something on
  const stamp = useApp((s) => s.roster.map((b) => `${b.id} ${b.label} ${b.lastMessageAt}`).join());
  useEffect(() => {
    live.current = true;
    void load();
    return () => {
      live.current = false;
    };
  }, [stamp]);
  const edit = (to: Draft | null): void => {
    kept = to;
    setDraft(to);
  };
  const begin = async (): Promise<void> => {
    try {
      const now = await fetchJSON<BotOwnerRules>("GET", PROFILE, undefined, signedIn);
      edit({ text: now.content, from: now.revision ? now.sha256 : "new" });
    } catch (err) {
      engine.say(problemOf(err), true);
    }
  };

  const info = about.rows?.[0] ? aboutRow(about.rows[0]) : null;
  const all = updates.rows?.map(updateRow);
  const empty = html !== null && html.trim() === "";
  return (
    <section aria-label="About you" data-about className="absolute inset-0 flex flex-col bg-bg">
      <header className="flex min-h-[52px] shrink-0 items-center gap-1.5 border-0 border-b border-solid border-line px-1.5 py-1.5 pt-[calc(6px+env(safe-area-inset-top,0px))] md:px-3">
        <IconButton icon="back" label="Back to Bots" onClick={() => engine.router.back({})} />
        <div className="min-w-0 flex-1">
          <h1 className="truncate text-[17px] font-semibold leading-tight">About you</h1>
          <p className="meta" data-about-subtitle>Shared across your bots{info?.steward && ` — managed automatically by ${info.steward}, or edit here`}</p>
        </div>
        {!draft && html !== null && !empty && <button type="button" className="btn sm shrink-0" onClick={() => void begin()}>Edit</button>}
      </header>
      <div className="min-h-0 flex-1 overflow-y-auto overscroll-contain">
        <div className="mx-auto flex max-w-[46rem] flex-col gap-8 px-4 py-6 pb-[calc(1.5rem+env(safe-area-inset-bottom,0px))] md:px-6">
          {draft ? <Editor draft={draft} change={edit} done={load} /> : (
            <article data-about-text>
              {problem && <p role="alert" className="mb-3 text-red">{problem}</p>}
              {empty ? <Empty steward={info?.steward ?? ""} write={() => void begin()} />
                : html !== null ? <Html html={html} className="text-base" /> : !problem && <p className="text-muted">Loading…</p>}
            </article>
          )}
          {!draft && info && <Notices info={info} />}
          {!draft && all && all.length > 0 && <History updates={all} shown={shown} more={() => setShown(shown + UPDATES_SHOWN)} done={load} />}
          {!draft && !all && updates.error && <p role="alert" className="text-red">{updates.error}</p>}
        </div>
      </div>
    </section>
  );
}

function Empty({ steward, write }: { steward: string; write: () => void }): ReactNode {
  return (
    <div className="flex flex-col items-start gap-3">
      <p className="text-base">Nothing here yet.</p>
      <p className="text-muted">{steward ? `Tell ${steward} about yourself, or how you like your bots to work, and it is kept here for all of them. Or write it yourself.`
        : "Write what all your bots should know: who you are, and how you like them to work. Mark a bot as Primary in its Settings, and it keeps this up to date as you talk."}</p>
      <button type="button" className="btn primary" onClick={write}>Write it</button>
    </div>
  );
}

/** Notices is what the primary bot has still to add, and which bots are not told any of this. */
function Notices({ info }: { info: About }): ReactNode {
  if (!info.waiting.length && !info.untold.length) return null;
  return (
    <div className="flex flex-col gap-4 text-[14px]">
      {info.waiting.length > 0 && (
        <section aria-label="Heard, not added yet" data-about-waiting className="rounded-xl bg-raised px-4 py-3">
          <h2 className="text-[13px] font-semibold text-fg-2">{info.steward ? `${info.steward} adds these the next time it works` : "Waiting for a primary bot to add"}</h2>
          <ul className="mt-1.5 flex flex-col gap-1">
            {info.waiting.map((n) => <li key={n.id} className="wrap-anywhere">{n.text} <span className="text-muted">(from {n.bot})</span></li>)}
          </ul>
        </section>
      )}
      {info.untold.length > 0 && (
        <p data-about-untold className="text-muted">Not told any of this: {names(info.untold)}. Turn off “Use legacy prompt” in a bot’s Settings to share it.</p>
      )}
    </div>
  );
}

/** Editor saves the whole text, with the SHA-256 it was made from: when it changed meanwhile (409), what was typed stays. */
function Editor({ draft, change, done }: { draft: Draft; change: (d: Draft | null) => void; done: () => Promise<void> }): ReactNode {
  const engine = useEngine();
  const [saving, setSaving] = useState(false);
  const [problem, setProblem] = useState("");
  const [newer, setNewer] = useState(false);
  const first = useRef(draft.text);
  const tooLong = new TextEncoder().encode(draft.text).length > MAX_BYTES;
  const long = [...draft.text].length > PROMPT_CHARS;
  const save = async (): Promise<void> => {
    if (saving || tooLong) return;
    setSaving(true);
    setProblem("");
    try {
      await fetchJSON<BotOwnerRules, BotOwnerRulesRequest>("PUT", PROFILE, { content: draft.text, expectSha256: draft.from }, signedIn);
      await done();
      engine.say("Saved. Your bots know from their next turn.");
      change(null);
    } catch (err) {
      const conflict = err instanceof APIError && err.status === 409;
      setNewer(conflict);
      setProblem(conflict ? "It changed while you were editing. What you wrote is still here." : problemOf(err));
      setSaving(false);
    }
  };
  const latest = async (): Promise<void> => {
    if (!confirm("Replace what you wrote with the latest version?")) return;
    try {
      const now = await fetchJSON<BotOwnerRules>("GET", PROFILE, undefined, signedIn);
      first.current = now.content;
      change({ text: now.content, from: now.revision ? now.sha256 : "new" });
      setNewer(false);
      setProblem("");
    } catch (err) {
      setProblem(problemOf(err));
    }
  };
  const cancel = (): void => {
    if (draft.text === first.current || confirm("Leave without saving your changes?")) change(null);
  };
  return (
    <form data-about-editor className="flex flex-col gap-3" onSubmit={(e) => {
      e.preventDefault();
      void save();
    }}>
      <textarea aria-label="About you" className="min-h-[50dvh] text-base leading-relaxed" value={draft.text} disabled={saving}
        placeholder={"- I live by the sea, and work mornings.\n- Keep answers short.\n- Ask me before sending anything to anyone."}
        onChange={(e) => change({ ...draft, text: e.target.value })} />
      {tooLong ? <p role="alert" className="text-[13.5px] text-red">Too long to save: shorten it.</p>
        : long && <p className="meta">This is long. Your bots are told the beginning every time, and look up the rest.</p>}
      {problem && (
        <div role="alert" className="flex flex-wrap items-center gap-2 text-red"><span>{problem}</span>
          {newer && <button type="button" className="btn sm" onClick={() => void latest()}>Load latest</button>}</div>
      )}
      <div className="flex flex-wrap gap-2">
        <button type="submit" className="btn primary" disabled={saving || tooLong}>{saving ? "Saving…" : "Save"}</button>
        <button type="button" className="btn" disabled={saving} onClick={cancel}>Cancel</button>
      </div>
    </form>
  );
}

function History({ updates, shown, more, done }: { updates: Update[]; shown: number; more: () => void; done: () => Promise<void> }): ReactNode {
  return (
    <section aria-label="History" data-about-history className="border-0 border-t border-solid border-line pt-5">
      <h2 className="text-base font-semibold">History</h2>
      <ol className="m-0 flex list-none flex-col p-0">
        {updates.slice(0, shown).map((u, i) => <Entry key={u.revision} update={u} before={updates[i + 1]?.content ?? ""} done={done} />)}
      </ol>
      {updates.length > shown && <button type="button" className="btn sm mt-3" onClick={more}>Show older updates</button>}
    </section>
  );
}

const LINES_SHOWN = 8;

function Entry({ update: u, before, done }: { update: Update; before: string; done: () => Promise<void> }): ReactNode {
  const engine = useEngine();
  const [busy, setBusy] = useState(false);
  const [whole, setWhole] = useState(false);
  const [stuck, setStuck] = useState(false); // later updates changed the same lines
  const changed = changes(before, u.content);
  const lines = whole ? changed : changed.slice(0, LINES_SHOWN);
  const revert = async (andLater: boolean): Promise<void> => {
    if (busy) return;
    setBusy(true);
    try {
      await fetchJSON<BotOwnerRules, BotOwnerProfileRevertRequest>("POST", `${PROFILE}/revert`, { revision: u.revision, andLater }, signedIn);
      setStuck(false);
      await done();
      engine.say("Reverted.");
    } catch (err) {
      if (err instanceof APIError && err.status === 409 && !andLater) setStuck(true);
      else engine.say(problemOf(err), true);
    } finally {
      setBusy(false);
    }
  };
  return (
    <li data-update={u.revision} className="flex flex-col gap-2 border-0 border-b border-solid border-line py-4 last:border-b-0">
      <div className="flex items-start gap-3">
        <div className="min-w-0 flex-1">
          <p className="text-[14.5px]"><strong className="font-semibold">{u.mine ? "You" : u.by}</strong> <Time at={u.at} className="text-[13px] text-muted" /></p>
          {u.reason && <p className="text-[14.5px] text-fg-2 wrap-anywhere">{u.reason}</p>}
        </div>
        <button type="button" className="btn sm shrink-0" disabled={busy} aria-label={`Revert: ${u.reason || (u.mine ? "your edit" : `${u.by}’s update`)}`} onClick={() => void revert(false)}>Revert</button>
      </div>
      {u.said && !u.mine && (
        <Link to={{ bot: u.saidTo.bot, thread: u.saidTo.thread, message: u.saidTo.message }} className="tap line-clamp-3 text-[13.5px] text-muted wrap-anywhere hover:text-fg">You told <span className="underline underline-offset-2">{u.saidTo.name}</span>: “{u.said}”</Link>
      )}
      {lines.length > 0 && (
        <div className="overflow-hidden rounded-lg text-[14px] leading-snug" data-changes>
          {lines.map((c, i) => {
            const Tag = c.kind === "added" ? "ins" : "del";
            return (
              <Tag key={i} className={cx("flex gap-2 px-2.5 py-1 no-underline wrap-anywhere", c.kind === "added" ? "bg-green-bg text-green" : "bg-red-bg text-red")}>
                <span aria-hidden="true" className="shrink-0 font-mono">{c.kind === "added" ? "+" : "−"}</span><span className="sr-only">{c.kind === "added" ? "Added: " : "Removed: "}</span><span className="min-w-0">{plainLine(c.line)}</span>
              </Tag>
            );
          })}
        </div>
      )}
      {changed.length > lines.length && <button type="button" className="tap self-start text-[13.5px] text-link hover:underline" onClick={() => setWhole(true)}>Show all {changed.length} lines</button>}
      {stuck && (
        <div role="alert" className="flex flex-wrap items-center gap-2 text-[13.5px] text-orange"><span>Later updates changed the same lines, so this one cannot be taken out alone.</span>
          <button type="button" className="btn sm" disabled={busy} onClick={() => void revert(true)}>Go back to before it</button></div>
      )}
    </li>
  );
}
