// The Needs you list, at the top of the roster: one row for each thing that waits on the reader, with
// what settles it. A row that cannot show all it asks opens in place first ("preview"), and what needs
// a closer look (needs_you.action "review") only opens its page.

import { useEffect, useLayoutEffect, useMemo, useRef, useState, type MouseEvent, type ReactNode } from "react";
import { querySQLRows } from "../api/client";
import type { BotRosterRow } from "../api/types.gen";
import { Engine } from "./engine";
import { cardURL, foldNeeds, needLists, NEEDS_SHOWN, previewOf, previewQuery, waited, type Need, type Preview } from "./needs";
import { parseRoute } from "./router";
import { AnswerButton, cx, Icon, Link, useApp, useEngine } from "./ui";

/** A tap this soon after the rows moved was meant for the one that was there. */
const MOVED_MS = 500;

/** Marks is a set of rows, by key. */
type Marks = Readonly<Record<string, true>>;

const mark = (key: string, on: boolean) => (marks: Marks): Marks => {
  const { [key]: _, ...rest } = marks;
  return on ? { ...rest, [key]: true } : rest;
};

/** Use is what a row is told of the reader's use of it, and says of it. */
interface Use {
  opened: boolean;
  busy: boolean;
  setOpened: (on: boolean) => void;
  setBusy: (on: boolean) => void;
}

export function NeedsYou(): ReactNode {
  const engine = useEngine();
  const roster = useApp((s) => s.roster);
  const needs = useApp((s) => s.needs);
  const outbox = useApp((s) => s.outbox);
  const settled = useApp((s) => s.settled);
  const runAnswerDrafts = useApp((s) => s.runAnswerDrafts);
  const offlineSnapshot = useApp((s) => s.offlineUpdated !== "");
  const now = Date.now(); // the roster renders again each minute
  const lists = useMemo(() => needLists(needs, outbox, settled, (id) => roster.find((b) => b.id === id)?.name ?? "a bot", Date.now()),
    [needs, outbox, settled, roster]);
  const all = useApp((s) => s.needsAll || s.route.needs);
  const alone = useApp((s) => s.route.needs); // the whole list, as its own view
  const olderOpen = useApp((s) => s.needsOlder);
  // what the reader does with the rows: those they opened or pressed keep their place among the shown
  const [opened, setOpened] = useState<Marks>({});
  const [busy, setBusy] = useState<Marks>({});
  const [touched, setTouched] = useState<Marks>({});
  const active = (key: string): boolean => Boolean(opened[key] || busy[key]);
  const prevKeys = useRef<Set<string>>(new Set());
  // If a run with a saved inline answer draft mounts or reappears after temporarily going running,
  // reopen it once so the reader sees their draft (and any stale-question notice), without overriding
  // an explicit Cancel or header collapse while the row stays present.
  useEffect(() => {
    const allNeeds = [...lists.recent, ...lists.older];
    const nextKeys = new Set(allNeeds.map((n) => n.key));
    for (const n of allNeeds) {
      if (n.kind === "run" && n.action === "answer" && runAnswerDrafts[n.id]?.text && !prevKeys.current.has(n.key)) {
        if (!n.older) setTouched(mark(n.key, true));
        setOpened(mark(n.key, true));
      }
    }
    prevKeys.current = nextKeys;
  }, [lists, runAnswerDrafts]);
  const fold = foldNeeds(lists, { all, olderOpen, touched, active });
  const order = [...fold.shown, ...(fold.showOlder && olderOpen ? fold.older : [])].map((n) => n.key).join(" ");
  const moved = useRef(0);
  const first = useRef(true);
  useLayoutEffect(() => {
    if (first.current) first.current = false;
    else moved.current = performance.now();
  }, [order]);
  const steady = (): boolean => performance.now() - moved.current >= MOVED_MS;
  // an older row is in its own list, which stays while it is used
  const touch = (n: Need): void => {
    if (!n.older) setTouched(mark(n.key, true));
  };
  const use = (n: Need): Use => ({
    opened: opened[n.key] === true, busy: busy[n.key] === true,
    setOpened: (on) => { touch(n); setOpened(mark(n.key, on)); },
    setBusy: (on) => { if (on) touch(n); setBusy(mark(n.key, on)); },
  });
  const toggle = useRef<HTMLButtonElement>(null);
  const showAll = (on: boolean): void => {
    engine.haptics.play("tick");
    if (!on) setTouched((marks) => Object.fromEntries(Object.keys(marks).filter(active).map((key) => [key, true])));
    engine.store.set({ needsAll: on, ...(on ? {} : { needsOlder: fold.older.some((n) => active(n.key)) }) });
    if (!on) requestAnimationFrame(() => toggle.current?.scrollIntoView({ block: "nearest" }));
  };
  const rows = (list: Need[]): ReactNode => (
    <ul className="flex flex-col gap-1.5">
      {list.map((n) => <NeedRow key={n.key} need={n} now={now} bot={roster.find((b) => b.id === n.botId)} steady={steady} use={use(n)} />)}
    </ul>
  );
  const count = lists.recent.length;
  const olderCount = lists.olderCount - (lists.older.length - fold.older.length);
  if (!count && !lists.olderCount) {
    if (offlineSnapshot) return null;
    return <p data-needs data-needs-none role="status" className="px-2.5 pb-2 text-[13px] text-muted">Nothing needs you</p>;
  }
  return (
    <section data-needs aria-label="Needs you" className="pb-1">
      <h2 className={cx("flex items-center gap-2 px-2.5 pb-1 text-[13px] font-semibold text-muted", count > 0 && "max-md:sr-only")}>{/* on a phone the switch above says it */}
        {count ? <>Needs you <span data-needs-count className="tabular-nums text-orange">{count}</span></> : "Nothing new needs you"}
      </h2>
      {rows(fold.shown)}
      {fold.showOlder && (
        <details data-needs-older open={olderOpen} onToggle={(e) => engine.store.set({ needsOlder: e.currentTarget.open })} className="group/older mt-1.5">
          <summary className="tap flex items-center gap-1 px-2.5 py-1 text-[12.5px] font-medium text-muted pointer-coarse:min-h-11" onClick={() => engine.haptics.play("tick")}>
            <span className="inline-flex -rotate-90 transition-transform group-open/older:rotate-0"><Icon name="chevron" size={14} /></span>
            {olderCount} older {olderCount === 1 ? "request" : "requests"}
          </summary>
          {rows(fold.older)}
          {olderCount > fold.older.length && <p className="px-2.5 py-1 text-[12.5px] text-muted">The oldest {olderCount - fold.older.length} are not listed here.</p>}
        </details>
      )}
      {!alone && (fold.hidden > 0 || (all && lists.recent.length > NEEDS_SHOWN)) && (
        <button ref={toggle} type="button" data-needs-more aria-expanded={all} onClick={() => showAll(!all)}
          className="tap flex w-full items-center gap-1 px-2.5 py-1 text-left text-[12.5px] font-medium text-muted pointer-coarse:min-h-11">
          <span className={cx("inline-flex transition-transform", all ? "rotate-180" : "rotate-0")}><Icon name="chevron" size={14} /></span>
          {all ? "Show fewer" : `Show ${fold.hidden} more`}
        </button>
      )}
    </section>
  );
}

const pill = "tap inline-flex shrink-0 items-center justify-center rounded-full border border-solid px-3.5 py-1 text-[13px] font-semibold no-underline disabled:opacity-50 pointer-coarse:min-h-11";
const primaryPill = cx(pill, "border-accent bg-accent text-on-accent hover:text-on-accent");
const quietPill = cx(pill, "border-line-strong bg-transparent text-fg hover:text-fg");

function adviceVerdictLabel(v: string | undefined): string {
  switch (v) {
    case "approve": return "Approve";
    case "not_now": return "Not now";
    case "look_first": return "Look first";
    default: return "";
  }
}

function NeedAdvice({ need: n }: { need: Need }): ReactNode {
  if (n.kind !== "proposal" && n.kind !== "permission") return null;
  const label = adviceVerdictLabel(n.adviceVerdict);
  if (label && n.adviceReason) {
    const border = n.adviceVerdict === "approve" ? "border-green" : n.adviceVerdict === "look_first" ? "border-orange" : "border-line-strong";
    const speaker = n.adviceAboutSelf ? `${n.adviceBotName}, about itself` : n.adviceBotName;
    return (
      <span data-advice data-advice-verdict={n.adviceVerdict}
        className={cx("mt-0.5 block border-0 border-l-2 border-solid pl-2 text-[12.5px] leading-snug text-fg-2 wrap-anywhere", border)}>
        <strong className="font-semibold text-fg">{speaker}: {label}.</strong> {n.adviceReason}
      </span>
    );
  }
  if (n.fromPrimaryBot && !n.postText) {
    return <span data-advice data-advice-self className="mt-0.5 block text-[12px] text-muted">Own request — no separate advice.</span>;
  }
  return null;
}

/** PostWords is why a bot asks, in its own words: what it posted about the request. All of them, on a tap, when they are cut. */
function PostWords({ need: n }: { need: Need }): ReactNode {
  const engine = useEngine();
  const [el, setEl] = useState<HTMLElement | null>(null);
  const [all, setAll] = useState(false);
  const cut = useCut(el, n.postText);
  const words = <>{n.postBotName !== n.asker && <strong className="font-semibold text-fg">{n.postBotName}: </strong>}{n.postText}</>;
  const look = "border-0 border-l-2 border-solid border-line-strong pl-2 text-[12.5px] leading-snug text-fg-2 wrap-anywhere";
  return (
    <div data-post-words className="min-w-0">
      {/* measured where it is always cut, so that opening it does not take its button away */}
      <div className="relative">
        <p ref={setEl} aria-hidden={all} className={cx("m-0 line-clamp-3", look, all && "invisible absolute inset-x-0 top-0")}>{words}</p>
        {all && <p className={cx("m-0", look)}>{words}</p>}
      </div>
      {(cut || all) && (
        <button type="button" data-more-words aria-expanded={all} onClick={() => { engine.haptics.play("tick"); setAll(!all); }}
          className="tap flex items-center pl-2.5 text-[12.5px] font-medium text-muted pointer-coarse:min-h-11">{all ? "Less" : "More"}</button>
      )}
    </div>
  );
}

/** Settling is what decides a proposal or permission, or where that is done: on its row, and on a post about it. */
function Settling({ need: n, preview, opened, busy, act, toggle, open }: { need: Need; preview: boolean; opened: boolean; busy: boolean;
  act: (fn: () => Promise<boolean>) => () => void; toggle: () => void; open?: (e: MouseEvent) => void }): ReactNode {
  const engine = useEngine();
  return (
    <>
      {preview && !opened && <button type="button" data-look disabled={busy} aria-label={`Read and decide: ${n.text}`} onClick={toggle} className={primaryPill}>Read</button>}
      {n.action === "decide" && !preview && <>
        <button type="button" data-approve disabled={busy} aria-label={`Approve: ${n.text}`} onClick={act(() => engine.decide(n, true))} className={primaryPill}>Approve</button>
        <button type="button" data-not-now disabled={busy} aria-label={`Not now: ${n.text}`} onClick={act(() => engine.decide(n, false))} className={quietPill}>Not now</button>
      </>}
      {n.action === "review" && (n.link
        ? <Link to={parseRoute(new URL(n.link, location.origin))} label={`Open: ${n.text}`} className={quietPill}>Open</Link>
        : <a data-review href={cardURL(n)} onClick={open} aria-label={`Open: ${n.text}`} className={quietPill}>Open</a>)}
    </>
  );
}

const REQUESTS: Record<string, string> = { proposal: "Proposal", permission: "Permission", run: "Sign-off" };

/** PostRequest is the request that a decision in a chat is about, with what settles it there; children go beside its
 *  buttons. In a saved copy of the chat (saved) nothing settles it: that may be done already. */
export function PostRequest({ need: n, saved, children }: { need: Need; saved: boolean; children?: ReactNode }): ReactNode {
  const engine = useEngine();
  const [opened, setOpened] = useState(false);
  const [acting, setActing] = useState(false);
  const busy = acting || saved;
  const [ask, setAsk] = useState<HTMLElement | null>(null);
  const cut = useCut(ask, n.text);
  const preview = n.action === "preview" || (n.action === "decide" && cut);
  const act = (fn: () => Promise<boolean>) => (): void => {
    if (busy) return;
    setActing(true);
    void fn().finally(() => setActing(false));
  };
  const toggle = (): void => {
    engine.haptics.play("tick");
    setOpened(!opened);
  };
  return (
    <div data-post-request={n.kind} className="mt-2.5 flex min-w-0 flex-col gap-2 rounded-[14px] border border-solid border-line bg-raised px-3 py-2.5">
      <div className="flex min-w-0 flex-col gap-0.5">
        <span className="text-[12.5px] font-medium text-muted">{REQUESTS[n.kind]}</span>
        <span ref={setAsk} data-ask className="line-clamp-2 text-[13.5px] text-fg wrap-anywhere">{n.text}</span>
      </div>
      {preview && opened && <Whole need={n} card={cardURL(n)} busy={busy} act={act} close={() => setOpened(false)} />}
      <div className="flex flex-wrap items-center gap-2 empty:hidden">
        <Settling need={n} preview={preview} opened={opened} busy={busy} act={act} toggle={toggle} />
        {children}
      </div>
    </div>
  );
}

function NeedRow({ need: n, now, bot, steady, use }: { need: Need; now: number; bot: BotRosterRow | undefined; steady: () => boolean; use: Use }): ReactNode {
  const engine = useEngine();
  const { opened, busy, setOpened, setBusy } = use;
  const [ask, setAsk] = useState<HTMLSpanElement | null>(null);
  const cut = useCut(ask, n.text);
  const preview = n.action === "preview" || (n.action === "decide" && cut);
  const inlineAnswer = n.kind === "run" && n.action === "answer";
  const expandable = preview || inlineAnswer;
  const resume = n.kind === "failed" && bot?.status === "paused"; // a paused bot's turn cannot be tried again until it is resumed
  const retryLabel = resume ? "Resume and retry" : "Retry";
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
  const chat = n.link ? parseRoute(new URL(n.link, location.origin)) : bot && { bot: Engine.refOf(bot), thread: n.threadId === bot.defaultThreadId ? "" : n.threadId };
  const more = n.waiting > 0 && <span data-more-waiting className="text-[12.5px] text-muted">{n.waiting} more {n.waiting === 1 ? "waits" : "wait"}</span>;
  const what = (
    <>
      <span className="flex items-center gap-2">
        <span data-asker className="min-w-0 flex-1 truncate text-[14.5px] font-semibold text-fg">{n.asker}</span>
        <time dateTime={n.askedAt} title={`Waits for ${wait.long}`} aria-label={`waits for ${wait.long}`} className="shrink-0 text-[12.5px] tabular-nums text-muted">{wait.short}</time>
      </span>
      <span ref={setAsk} data-ask className="line-clamp-2 text-[13.5px] text-fg-2 wrap-anywhere">{n.text}</span>
      <NeedAdvice need={n} />
      {!n.postText && more}
    </>
  );
  const body = "flex min-w-0 flex-col gap-0.5 text-fg no-underline hover:text-fg";
  const toggle = (): void => {
    if (opened || steady()) {
      engine.haptics.play("tick");
      setOpened(!opened);
    }
  };
  // on a phone one button goes beside the words; two would leave them too little room
  const beside = !opened && n.action !== "decide" && n.kind !== "failed" && n.kind !== "decision";
  const main = expandable ? <button type="button" data-expand aria-expanded={opened} onClick={toggle} className={cx("tap text-left", body)}>{what}</button>
    : card ? <a href={card} onClick={open} className={body}>{what}</a> : chat ? <Link to={chat} className={body}>{what}</Link> : <div className={body}>{what}</div>;
  return (
    <li data-need={n.kind} data-need-id={n.id} className={cx("flex flex-col gap-1.5 rounded-[14px] border border-solid border-line bg-raised px-3 py-2", beside && "max-md:flex-row max-md:items-center max-md:gap-3 max-md:*:first:flex-1")}>
      {n.postText ? <div className="flex min-w-0 flex-col gap-1">{main}<PostWords need={n} />{more}</div> : main}
      {expandable && opened && <Whole need={n} card={card} busy={busy} act={act} close={() => setOpened(false)} />}
      <div className="flex flex-wrap gap-2 empty:hidden">
        <Settling need={n} preview={preview} opened={opened} busy={busy} act={act} toggle={toggle} open={open} />
        {n.action === "answer" && (n.kind === "goal"
          ? bot && <AnswerButton bot={bot} goal={{ id: n.id, threadId: n.threadId, title: n.text }} />
          : !opened && <button type="button" data-answer-run aria-label={`Answer: ${n.text}`} onClick={toggle} className={primaryPill}>Answer</button>)}
        {n.action === "answer_post" && bot && <AnswerButton bot={bot} goal={{ id: n.id, threadId: n.threadId, title: n.text, post: true }} />}
        {n.action === "retry" && !n.lostFiles && !(n.kind === "failed" && bot?.archived) && (
          <button type="button" data-retry disabled={busy} aria-label={`${retryLabel}: ${n.text}`} onClick={act(() => engine.retryNeed(n, resume))} className={primaryPill}>{retryLabel}</button>)}
        {(n.kind === "failed" || n.kind === "decision") && (
          <button type="button" data-dismiss disabled={busy} aria-label={`${n.kind === "failed" ? "Never mind" : "Dismiss"}: ${n.text}`} onClick={act(() => engine.dismiss(n))} className={quietPill}>{n.kind === "failed" ? "Never mind" : "Dismiss"}</button>)}
        {n.lostFiles && chat && <Link to={chat} label={`Open: ${n.text}`} className={quietPill}>Open</Link>}
      </div>
    </li>
  );
}

/**
 * useCut says whether the two lines of a row leave out some of its words. It takes the element, not a
 * ref: a row that turns out cut goes from a link to a button, which mounts its words anew.
 */
function useCut(el: HTMLElement | null, text: string): boolean {
  const [cut, setCut] = useState(false);
  useLayoutEffect(() => {
    if (!el) return;
    const look = (): void => {
      if (!el.isConnected) return;
      setCut(el.scrollHeight > el.clientHeight + 1);
    };
    look();
    if (typeof ResizeObserver !== "function") return;
    const watch = new ResizeObserver(look);
    watch.observe(el);
    return () => watch.disconnect();
  }, [el, text]);
  return cut;
}

/** Whole is all that an ask would allow, inside its row, and what decides or answers it once that is on the screen. */
function Whole({ need: n, card, busy, act, close }: { need: Need; card: string; busy: boolean; act: (fn: () => Promise<boolean>) => () => void; close: () => void }): ReactNode {
  const engine = useEngine();
  const [all, setAll] = useState<Preview | "failed" | "gone" | null>(null);
  const savedDraft = n.kind === "run" ? engine.store.get().runAnswerDrafts[n.id] : undefined;
  const [reply, setReply] = useState(() => savedDraft?.text ?? "");
  const [staleNotice, setStaleNotice] = useState("");
  const [reload, setReload] = useState(0);
  const shown = useRef(0);
  const query = previewQuery(n);
  useEffect(() => {
    const stop = new AbortController();
    querySQLRows(query, { signal: stop.signal, redirectOnUnauthorized: true })
      .then((rows) => {
        const pv = previewOf(n.kind, rows);
        setAll(pv ?? "gone");
        if (pv && n.kind === "run") {
          const curDraft = engine.store.get().runAnswerDrafts[n.id];
          const nextAsk = pv.askEventId ?? 0;
          if (curDraft && curDraft.text.trim() && curDraft.askEventId > 0 && nextAsk > 0 && curDraft.askEventId !== nextAsk) {
            setReply(curDraft.text);
            setStaleNotice("This question was answered. Here is the new one.");
            engine.setRunAnswerDraft(n.id, curDraft.text, nextAsk);
          }
        }
      })
      .catch(() => stop.signal.aborted || setAll("failed"));
    return () => stop.abort();
  }, [query, n.kind, n.id, engine, reload]);
  useLayoutEffect(() => {
    shown.current = performance.now();
  }, [all]);
  // the second tap of a double tap is not a decision
  const decide = (yes: boolean) => (): void => {
    if (performance.now() - shown.current >= MOVED_MS) act(() => engine.decide(n, yes))();
  };
  const ready = all !== null && typeof all === "object";
  const sendAnswer = (): void => {
    if (!ready || !reply.trim() || performance.now() - shown.current < MOVED_MS) return;
    act(async () => {
      const res = await engine.replyRun(n, reply, all.askEventId ?? 0);
      if (res === "stale") {
        setStaleNotice("This question was answered. Here is the new one.");
        setReload((r) => r + 1);
      }
      return res === "ok";
    })();
  };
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
      {n.kind === "run" ? (
        <form className="flex min-w-0 flex-col gap-2" onSubmit={(e) => { e.preventDefault(); sendAnswer(); }}>
          {staleNotice && <p role="alert" data-stale-ask className="m-0 text-[12.5px] font-medium text-orange">{staleNotice}</p>}
          {ready && (
            <textarea data-answer-input rows={2} aria-label="Your answer" placeholder="Your answer…" value={reply} disabled={busy}
              onChange={(e) => {
                const next = e.target.value;
                setReply(next);
                engine.setRunAnswerDraft(n.id, next, all.askEventId ?? 0);
                if (staleNotice) setStaleNotice("");
              }}
              className="w-full resize-y rounded-[10px] border border-solid border-line-strong bg-bg px-2.5 py-2 text-[14px] text-fg focus:border-muted focus:outline-none" />
          )}
          <div className="flex flex-wrap items-center gap-2">
            {ready && <button type="submit" data-send-answer disabled={busy || !reply.trim()} className={primaryPill}>Send answer</button>}
            <button type="button" disabled={busy} onClick={close} className={quietPill}>Cancel</button>
            <a data-page href={card} className="tap ml-auto inline-flex items-center px-1 text-[13px] text-muted pointer-coarse:min-h-11">Open its page</a>
          </div>
        </form>
      ) : (
        <div className="flex flex-wrap items-center gap-2">
          {ready && <button type="button" data-approve disabled={busy} onClick={decide(true)} className={primaryPill}>{n.kind === "proposal" ? "Start this run" : "Approve"}</button>}
          <button type="button" data-not-now disabled={busy} aria-label={`Not now: ${n.text}`} onClick={decide(false)} className={quietPill}>Not now</button>
          <a data-page href={card} className="tap ml-auto inline-flex items-center px-1 text-[13px] text-muted pointer-coarse:min-h-11">Open its page</a>
        </div>
      )}
    </div>
  );
}
