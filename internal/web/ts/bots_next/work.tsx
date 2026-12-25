// A turn's work in its place in the chat, above its reply. While the turn runs its steps come one by one, with
// a light over the one that runs; once it is done they fold to one line that says what was done. Each step and
// thought opens in place, and only then is what is behind it loaded.

import { useEffect, useLayoutEffect, useRef, useState, type ReactNode } from "react";
import type { BotStreamDid, BotStreamStep, BotStreamTurn } from "../api/types.gen";
import { elapsed } from "../bots/logic";
import { isOver, WRITING } from "./chatstate";
import { cx, Icon, useEngine, type Chat } from "./ui";
import { allSteps, stepDetail, turnSteps, workText, type Detail, type Entry, type Source } from "./work_data";

/** While a turn runs the chat shows this many of its last steps, the ones before them on a tap. */
const SHOWN = 5;
/** What is open of a step that still runs is read again this often. */
const AGAIN_MS = 3000;

/** Elapsed is how long ago since was, as it goes on. */
export function Elapsed({ since }: { since: string }): ReactNode {
  const [now, setNow] = useState(Date.now);
  const ms = Math.max(0, now - Date.parse(since));
  const soon = ms < 60_000;
  useEffect(() => {
    const tick = setInterval(() => setNow(Date.now()), soon ? 1000 : 10_000);
    return () => clearInterval(tick);
  }, [soon]);
  return <span className="shrink-0 tabular-nums" aria-live="off" data-elapsed>· {elapsed(ms)}</span>;
}

/** hold keeps el where it is on the screen while what follows it opens, closes or loads (scroll.ts). */
function hold(el: Element | null): void {
  el?.dispatchEvent(new CustomEvent("bots-next:hold", { bubbles: true }));
}

/** inView: some of el is on the screen, in its chat. */
function inView(el: Element | null): boolean {
  const box = el?.closest("[data-chat]")?.getBoundingClientRect();
  const r = el?.getBoundingClientRect();
  return Boolean(box && r && r.bottom > box.top && r.top < box.bottom);
}

/** readingIn: the reader scrolled up to the middle of el, so taking it away would move what they read. */
function readingIn(el: Element | null): boolean {
  const box = el?.closest("[data-chat]");
  if (!el || !box || box.scrollHeight - box.clientHeight - box.scrollTop <= 2) return false;
  const [r, view] = [el.getBoundingClientRect(), box.getBoundingClientRect()];
  return r.top < view.top && r.bottom > view.top + 1;
}

/** useSteps is all that the turn did, once wanted, and again when that changed (key); whole: it was read when the turn was done. */
function useSteps(chat: Chat, turnId: string, wanted: boolean, live: boolean, key: string): { did: BotStreamDid | null; whole: boolean; failed: boolean; retry: () => void } {
  const [{ did, whole }, setGot] = useState<{ did: BotStreamDid | null; whole: boolean }>({ did: null, whole: false });
  const [failed, setFailed] = useState(false);
  const [tries, setTries] = useState(0);
  const { bot: { id }, threadId } = chat;
  useEffect(() => {
    if (!wanted || !turnId) return;
    let here = true;
    setFailed(false);
    turnSteps(id, threadId, turnId).then((d) => here && setGot({ did: d, whole: !live }), () => here && setFailed(true));
    return () => { here = false; };
  }, [id, threadId, turnId, wanted, live, key, tries]);
  return { did, whole, failed, retry: () => setTries((n) => n + 1) };
}

/**
 * Work is one line: while the turn runs (live) that it works and for how long, else what it did. Under it are its
 * steps: open while it runs, but for a turn that answers another bot (to), and folded once it is done, unless
 * the reader opened something there. turn is the same turn, whether or not it still runs.
 */
export function Work({ chat, live, turn, steps: known, earlier, now, to = "", ms }: { chat: Chat; live: boolean; turn: BotStreamTurn | undefined; steps: BotStreamStep[]; earlier: boolean; now: string; to?: string; ms: number }): ReactNode {
  const engine = useEngine();
  const [pick, setPick] = useState<boolean | null>(null); // as the reader left it
  const [opened, setOpened] = useState<ReadonlySet<number>>(new Set());
  const [all, setAll] = useState(false);
  const [was, setWas] = useState(live);
  const list = useRef<HTMLUListElement>(null);
  const head = useRef<HTMLElement>(null);
  const first = useRef(0); // the first step shown while it runs
  if (was !== live) {
    setWas(live);
    if (!live && pick === null && (opened.size > 0 || readingIn(list.current))) setPick(true);
  }
  const open = pick ?? (live && !to);
  // while it runs, again when the steps known here no longer go on from those before (a page that was away)
  const { did, whole, failed, retry } = useSteps(chat, turn?.id ?? "", open && (live ? all && earlier : true), live, live ? String(known[0]?.seq) : JSON.stringify(turn?.work));
  const steps = allSteps(known, did, whole);
  if (live && !all && (!first.current || engine.places.get(chat.threadId).end)) first.current = steps[Math.max(0, steps.length - SHOWN)]?.seq ?? 0; // a reader who scrolled up loses none
  const from = live && !all ? Math.min(first.current, steps.find((s) => opened.has(s.seq))?.seq ?? Infinity) : 0;
  const shown = steps.filter((s) => s.seq >= from);
  const running = live && steps[steps.length - 1]?.status === "running";
  const some = steps.length > 0 || (!live && Boolean(turn?.work));

  const flip = (seq: number): void => setOpened((o) => {
    const next = new Set(o);
    if (!next.delete(seq)) next.add(seq);
    return next;
  });
  const working = open && steps.length > 0 && now !== WRITING ? "Working" : now;
  const text = live ? (to ? `Answering ${to}: ${now}` : working) : workText(turn?.work, ms);
  const line = (
    <>
      <span className="inline-flex"><Icon name="tool" size={14} /></span>
      <span className="truncate" data-doing-now>{text}</span>
      {live && turn?.startedAt && <Elapsed since={turn.startedAt} />}
    </>
  );
  const row = cx("tap -ml-2 inline-flex max-w-full items-center gap-2 rounded-lg px-2 py-1", live && !(open && running) && "sweep");
  if (!some) return live && <div className="mb-2 text-[13px] text-muted" data-doing><div className={row}>{line}</div></div>;
  const source = turn?.host && turn.agentId ? { host: turn.host, agentId: turn.agentId } : null;
  return (
    <details className="mb-2 text-[13px] text-muted" open={open} aria-live="off" data-doing>
      <summary ref={head} className={cx(row, "hover:bg-raised")} onClick={(e) => {
        e.preventDefault(); // open is as said above, not as the browser flips it
        engine.haptics.play("tick");
        hold(e.currentTarget);
        setPick(!open);
      }}>
        {line}
        <span className={cx("inline-flex transition-transform", open && "rotate-180")}><Icon name="chevron" size={14} /></span>
      </summary>
      {open && (
        <ul ref={list} className="ml-1.5 mt-0.5 border-0 border-l border-solid border-line pl-3">
          {live && !all && (shown.length < steps.length || earlier) && (
            <li><button type="button" className={cx(STEP, "font-medium text-fg-2")} onClick={() => { engine.haptics.play("tick"); hold(head.current); setAll(true); }}>Earlier steps</button></li>
          )}
          {failed ? <li className="flex flex-wrap items-center gap-x-2 py-1" role="status">The steps did not load.<TryAgain onClick={retry} /></li>
            : !did && !steps.length ? <li className="py-1" role="status">Loading the steps…</li> : null}
          {did?.earlier && <li className="py-1">Only its last {did.steps.length} steps are here.{turn?.agentUrl && <> <Transcript url={turn.agentUrl} /></>}</li>}
          {shown.map((s) => <Step key={s.seq} step={s} source={source} agentUrl={turn?.agentUrl ?? ""} open={opened.has(s.seq)} flip={flip} runs={running && s === steps[steps.length - 1]} over={isOver(turn)} />)}
        </ul>
      )}
    </details>
  );
}

const STEP = "tap -ml-2 flex max-w-full items-center gap-1.5 rounded-lg px-2 py-1 text-left hover:bg-raised";

function TryAgain({ onClick }: { onClick: () => void }): ReactNode {
  return <button type="button" onClick={onClick} className="tap rounded-md px-1.5 font-medium text-fg underline underline-offset-2">Try again</button>;
}

function Transcript({ url }: { url: string }): ReactNode {
  return <a className="tap inline-flex items-center text-fg-2 underline underline-offset-2" href={url} target="_blank" rel="noopener">Open the full transcript</a>;
}

/** Step is a line of the work: the bot's own words, or a thought or call by name, which opens to what is behind it. */
function Step({ step: s, source, agentUrl, open, flip, runs, over }: { step: BotStreamStep; source: Source | null; agentUrl: string; open: boolean; flip: (seq: number) => void; runs: boolean; over: boolean }): ReactNode {
  const engine = useEngine();
  const button = useRef<HTMLButtonElement>(null);
  if (s.said) return <li data-step={s.seq} className="py-1 text-fg-2 wrap-anywhere">{s.text}</li>;
  const name = s.thinking ? <><span className="shrink-0 italic">Thinking</span>{s.text && <span className="truncate text-faint">{s.text}</span>}</>
    : <><span className="truncate">{s.text}</span>{(s.n ?? 1) > 1 && <span className="shrink-0 text-faint">×{s.n}</span>}{s.status === "failed" && <span className="shrink-0 text-red">failed</span>}</>;
  if (!source) return <li data-step={s.seq}><div className={cx(STEP, "hover:bg-transparent", runs && "sweep")}>{name}</div></li>;
  return (
    <li data-step={s.seq}>
      <button ref={button} type="button" aria-expanded={open} className={cx(STEP, runs && "sweep")} onClick={() => { engine.haptics.play("tick"); hold(button.current); flip(s.seq); }}>
        {name}<span className={cx("inline-flex shrink-0 transition-transform", !open && "-rotate-90")}><Icon name="chevron" size={13} /></span>
      </button>
      {open && <StepDetail step={s} over={over} source={source} agentUrl={agentUrl} loaded={() => { if (inView(button.current)) hold(button.current); }} />}
    </li>
  );
}

/** StepDetail loads what is behind a step, and again once it changed or while it runs, which nothing does once its turn is over. loaded is told before each change of size is painted. */
function StepDetail({ step, over, source, agentUrl, loaded }: { step: BotStreamStep; over: boolean; source: Source; agentUrl: string; loaded: () => void }): ReactNode {
  const [detail, setDetail] = useState<Detail | null>(null);
  const [failed, setFailed] = useState(false);
  const [more, setMore] = useState(false);
  const [shows, setShows] = useState(false); // the detail here is that of Show more
  const [tries, setTries] = useState(0);
  const { host, agentId } = source;
  const { seq, end, n, thinking } = step;
  const status = over && step.status === "running" ? "cut" : step.status;
  useEffect(() => {
    let here = true;
    let next: ReturnType<typeof setTimeout> | undefined;
    const load = (): void => {
      stepDetail({ host, agentId }, { seq, end, n, thinking, text: "" }, more).then((d) => {
        if (!here) return;
        setDetail(d);
        setShows(more);
        setFailed(false);
        if (status === "running") next = setTimeout(load, AGAIN_MS);
      }, () => here && setFailed(true));
    };
    setFailed(false);
    load();
    return () => {
      here = false;
      clearTimeout(next);
    };
  }, [host, agentId, seq, end, n, thinking, status, more, tries]);
  const told = useRef(loaded);
  told.current = loaded;
  useLayoutEffect(() => told.current(), [detail, failed]);

  const again = <span className="flex flex-wrap items-center gap-x-2">This did not load.<TryAgain onClick={() => setTries((t) => t + 1)} /></span>;
  if (!detail) return <div data-detail={failed ? "failed" : "loading"} role="status" className="py-1 pl-2">{failed ? again : "Loading…"}</div>;
  const cut = detail.more || detail.entries.some((e) => e.cut);
  return (
    <div data-detail="shown" className="grid gap-2 pb-2 pt-0.5">
      {detail.entries.map((e) => (thinking ? <pre key={e.seq} className={cx(TEXT, "px-2 font-sans text-[13px] leading-relaxed text-muted")}>{e.body.replace(/^\*\*(.+)\*\*$/gm, "$1")}</pre> : <Call key={e.seq} entry={e} over={over} />))}
      {!detail.entries.length && <span className="px-2">There is nothing more to show.</span>}
      {failed ? again : cut && (shows ? <span className="px-2">There is more than fits here. {agentUrl && <Transcript url={agentUrl} />}</span>
        : <button type="button" disabled={more} onClick={() => setMore(true)} className="tap justify-self-start rounded-lg px-2 py-1 font-medium text-fg-2 hover:bg-raised">{more ? "Loading…" : "Show more"}</button>)}
    </div>
  );
}

const TEXT = "m-0 min-w-0 border-0 bg-transparent p-0 whitespace-pre-wrap wrap-anywhere";
const CODE = cx(TEXT, "font-mono text-[12px] leading-normal");

/** Call is one tool call: what was asked for, then the change it made or what it answered. */
function Call({ entry: e, over }: { entry: Entry; over: boolean }): ReactNode {
  const { type, what, body, diff, error, exit, status } = e;
  const silent = !body && !diff && !error;
  return (
    <div className="grid min-w-0 gap-2 rounded-lg border border-solid border-line bg-subtle px-3 py-2">
      {what && <pre className={cx(CODE, "text-fg")}>{type === "shell" && <span className="select-none text-faint">$ </span>}{what}</pre>}
      {diff && <pre className={CODE}>{diff.split("\n").map((l, i) => <DiffLine key={i} text={l} />)}</pre>}
      {body && <pre className={cx(CODE, "text-fg-2")}>{body}</pre>}
      {error && <pre className={cx(CODE, "text-red")}>{error}</pre>}
      {exit !== 0 && <span className="text-red">Ended with exit code {exit}.</span>}
      {status === "running" ? <span>{over ? "Cut off before it finished." : "Still running…"}</span> : silent && <span>No output.</span>}
    </div>
  );
}

function DiffLine({ text }: { text: string }): ReactNode {
  const kind = /^\+(?!\+\+ )/.test(text) ? "add" : /^-(?!-- )/.test(text) ? "del" : text.startsWith("@@") ? "hunk" : "same";
  return <span data-diff={kind} className={cx("-mx-1 block rounded-sm px-1", { add: "bg-green-bg text-green", del: "bg-red-bg text-red", hunk: "text-faint", same: "text-fg-2" }[kind])}>{text || " "}</span>;
}
