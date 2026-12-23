// The Needs you list, at the top of the roster: one row for each thing that waits on the reader, with
// what settles it. A row that cannot show all it asks opens in place first ("preview"), and what needs
// a closer look (needs_you.action "review") only opens its page.

import { useEffect, useLayoutEffect, useMemo, useRef, useState, type MouseEvent, type ReactNode } from "react";
import { querySQLRows } from "../api/client";
import type { BotRosterRow } from "../api/types.gen";
import { Engine } from "./engine";
import { cardURL, needLists, previewOf, previewQuery, waited, type Need, type Preview } from "./needs";
import { AnswerButton, cx, Icon, Link, useApp, useEngine } from "./ui";

/** A tap this soon after the rows moved was meant for the one that was there. */
const MOVED_MS = 500;

export function NeedsYou(): ReactNode {
  const roster = useApp((s) => s.roster);
  const needs = useApp((s) => s.needs);
  const outbox = useApp((s) => s.outbox);
  const settled = useApp((s) => s.settled);
  const now = Date.now(); // the roster renders again each minute
  const lists = useMemo(() => needLists(needs, outbox, settled, (id) => roster.find((b) => b.id === id)?.name ?? "a bot", Date.now()),
    [needs, outbox, settled, roster]);
  const order = [...lists.recent, ...lists.older].map((n) => n.key).join(" ");
  const moved = useRef(0);
  const first = useRef(true);
  useLayoutEffect(() => {
    if (first.current) first.current = false;
    else moved.current = performance.now();
  }, [order]);
  const steady = (): boolean => performance.now() - moved.current >= MOVED_MS;
  const rows = (list: Need[]): ReactNode => (
    <ul className="flex flex-col gap-1.5">
      {list.map((n) => <NeedRow key={n.key} need={n} now={now} bot={roster.find((b) => b.id === n.botId)} steady={steady} />)}
    </ul>
  );
  const count = lists.recent.length;
  if (!count && !lists.olderCount) {
    return <p data-needs data-needs-none role="status" className="px-2.5 pb-2 text-[13px] text-muted">Nothing needs you</p>;
  }
  return (
    <section data-needs aria-label="Needs you" className="pb-3">
      <h2 className="flex items-center gap-2 px-2.5 pb-1.5 text-[13px] font-semibold text-muted">
        {count ? <>Needs you <span data-needs-count className="tabular-nums text-orange">{count}</span></> : "Nothing new needs you"}
      </h2>
      {rows(lists.recent)}
      {lists.olderCount > 0 && (
        <details data-needs-older className="group/older mt-1.5">
          <summary className="tap flex items-center gap-1 px-2.5 py-1 text-[12.5px] font-medium text-muted pointer-coarse:min-h-11">
            <span className="inline-flex -rotate-90 transition-transform group-open/older:rotate-0"><Icon name="chevron" size={14} /></span>
            {lists.olderCount} older {lists.olderCount === 1 ? "request" : "requests"}
          </summary>
          {rows(lists.older)}
          {lists.olderCount > lists.older.length && <p className="px-2.5 py-1 text-[12.5px] text-muted">The oldest {lists.olderCount - lists.older.length} are not listed here.</p>}
        </details>
      )}
    </section>
  );
}

const pill = "tap inline-flex shrink-0 items-center justify-center rounded-full border border-solid px-3.5 py-1 text-[13px] font-semibold no-underline disabled:opacity-50 pointer-coarse:min-h-11";
const primaryPill = cx(pill, "border-accent bg-accent text-on-accent hover:text-on-accent");
const quietPill = cx(pill, "border-line-strong bg-transparent text-fg hover:text-fg");

function NeedRow({ need: n, now, bot, steady }: { need: Need; now: number; bot: BotRosterRow | undefined; steady: () => boolean }): ReactNode {
  const engine = useEngine();
  const [busy, setBusy] = useState(false);
  const [opened, setOpened] = useState(false);
  const ask = useRef<HTMLSpanElement>(null);
  const cut = useCut(ask, n.text);
  const preview = n.action === "preview" || (n.action === "decide" && cut);
  const wait = waited(n.askedAt, now);
  const act = (fn: () => Promise<boolean>) => (): void => {
    if (busy || !steady()) return;
    setBusy(true);
    void fn().finally(() => setBusy(false));
  };
  // a page opened by a tap meant for another row is only a step back, but no less a surprise
  const open = (e: MouseEvent): void => {
    if (!steady()) e.preventDefault();
  };
  const card = cardURL(n);
  const chat = bot && { bot: Engine.refOf(bot), thread: n.threadId === bot.defaultThreadId ? "" : n.threadId };
  const what = (
    <>
      <span className="flex items-center gap-2">
        <span data-asker className="min-w-0 flex-1 truncate text-[14.5px] font-semibold text-fg">{n.asker}</span>
        <time dateTime={n.askedAt} title={`Waits for ${wait.long}`} aria-label={`waits for ${wait.long}`} className="shrink-0 text-[12.5px] tabular-nums text-muted">{wait.short}</time>
      </span>
      <span ref={ask} data-ask className="line-clamp-2 text-[13.5px] text-fg-2 wrap-anywhere">{n.text}</span>
    </>
  );
  const body = "flex min-w-0 flex-col gap-0.5 text-fg no-underline hover:text-fg";
  const toggle = (): void => {
    if (opened || steady()) setOpened(!opened);
  };
  return (
    <li data-need={n.kind} data-need-id={n.id} className="flex flex-col gap-2 rounded-[14px] border border-solid border-line bg-raised px-3 py-2.5">
      {preview ? <button type="button" data-expand aria-expanded={opened} onClick={toggle} className={cx("tap text-left", body)}>{what}</button>
        : card ? <a href={card} onClick={open} className={body}>{what}</a> : chat ? <Link to={chat} className={body}>{what}</Link> : <div className={body}>{what}</div>}
      {preview && opened && <Whole need={n} card={card} busy={busy} act={act} />}
      <div className="flex flex-wrap gap-2 empty:hidden">
        {preview && !opened && <button type="button" data-look aria-label={`Read and decide: ${n.text}`} onClick={toggle} className={primaryPill}>Read and decide</button>}
        {n.action === "decide" && !preview && <>
          <button type="button" data-approve disabled={busy} aria-label={`Approve: ${n.text}`} onClick={act(() => engine.decide(n, true))} className={primaryPill}>Approve</button>
          <button type="button" data-not-now disabled={busy} aria-label={`Not now: ${n.text}`} onClick={act(() => engine.decide(n, false))} className={quietPill}>Not now</button>
        </>}
        {n.action === "review" && <a data-review href={card} onClick={open} aria-label={`Open: ${n.text}`} className={quietPill}>Open</a>}
        {n.action === "answer" && (n.kind === "goal"
          ? bot && <AnswerButton bot={bot} goal={{ id: n.id, threadId: n.threadId, title: n.text }} />
          : <a data-answer-run href={card} onClick={open} aria-label={`Answer: ${n.text}`} className={primaryPill}>Answer</a>)}
        {n.action === "retry" && !n.lostFiles && (
          <button type="button" data-retry disabled={busy} aria-label={`Retry: ${n.text}`} onClick={act(() => engine.retryNeed(n))} className={primaryPill}>Retry</button>)}
        {n.kind === "failed" && (
          <button type="button" data-dismiss disabled={busy} aria-label={`Never mind: ${n.text}`} onClick={act(() => engine.dismiss(n))} className={quietPill}>Never mind</button>)}
        {n.lostFiles && chat && <Link to={chat} label={`Open: ${n.text}`} className={quietPill}>Open</Link>}
      </div>
    </li>
  );
}

/** useCut says whether the two lines of a row leave out some of its words. */
function useCut(ref: { current: HTMLElement | null }, text: string): boolean {
  const [cut, setCut] = useState(false);
  useLayoutEffect(() => {
    const el = ref.current;
    if (!el) return;
    const look = (): void => setCut(el.scrollHeight > el.clientHeight + 1);
    look();
    if (typeof ResizeObserver !== "function") return;
    const watch = new ResizeObserver(look);
    watch.observe(el);
    return () => watch.disconnect();
  }, [ref, text]);
  return cut;
}

/** Whole is all that an ask would allow, inside its row, and what decides it once that is on the screen. */
function Whole({ need: n, card, busy, act }: { need: Need; card: string; busy: boolean; act: (fn: () => Promise<boolean>) => () => void }): ReactNode {
  const engine = useEngine();
  const [all, setAll] = useState<Preview | "failed" | "gone" | null>(null);
  const shown = useRef(0);
  const query = previewQuery(n);
  useEffect(() => {
    const stop = new AbortController();
    querySQLRows(query, { signal: stop.signal, redirectOnUnauthorized: true })
      .then((rows) => setAll(previewOf(n.kind, rows) ?? "gone"))
      .catch(() => stop.signal.aborted || setAll("failed"));
    return () => stop.abort();
  }, [query, n.kind]);
  useLayoutEffect(() => {
    shown.current = performance.now();
  }, [all]);
  // the second tap of a double tap is not a decision
  const decide = (yes: boolean) => (): void => {
    if (performance.now() - shown.current >= MOVED_MS) act(() => engine.decide(n, yes))();
  };
  const ready = all !== null && typeof all === "object";
  return (
    <div data-whole className="flex min-w-0 flex-col gap-2.5 text-[13.5px]">
      {!ready && <p role="status" className="text-muted">{all === "failed" ? "It did not load. Open its page instead." : all === "gone" ? "This was changed or settled since." : "Loading…"}</p>}
      {ready && <>
        <dl className="grid grid-cols-[auto_minmax(0,1fr)] gap-x-3 gap-y-1">
          {all.facts.map(([label, value]) => <div key={label} className="contents"><dt className="text-muted">{label}</dt><dd data-fact={label} className="m-0 text-fg wrap-anywhere">{value}</dd></div>)}
        </dl>
        {all.text && <div className="flex min-w-0 flex-col gap-1">
          <span className="text-muted">{all.textLabel}</span>
          <div data-whole-text tabIndex={0} role="region" aria-label={all.textLabel}
            className="max-h-[40dvh] overflow-y-auto overscroll-contain rounded-[10px] border border-solid border-line bg-bg px-2.5 py-2 whitespace-pre-wrap text-fg wrap-anywhere">{all.text}</div>
        </div>}
      </>}
      <div className="flex flex-wrap items-center gap-2">
        {ready && <button type="button" data-approve disabled={busy} onClick={decide(true)} className={primaryPill}>{n.kind === "proposal" ? "Start this run" : "Approve"}</button>}
        <button type="button" data-not-now disabled={busy} aria-label={`Not now: ${n.text}`} onClick={decide(false)} className={quietPill}>Not now</button>
        <a data-page href={card} className="tap ml-auto inline-flex items-center px-1 text-[13px] text-muted pointer-coarse:min-h-11">Open its page</a>
      </div>
    </div>
  );
}
