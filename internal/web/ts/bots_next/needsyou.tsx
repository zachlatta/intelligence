// Waiting requests use the same review app in the roster and the chat.
import { useEffect, useLayoutEffect, useMemo, useRef, useState, type MouseEvent, type ReactNode } from "react";
import { querySQLRows } from "../api/client";
import { watchAim, type Aim } from "../lib/aim";
import { PANEL_PX } from "../lib/review_size";
import type { BotRosterRow } from "../api/types.gen";
import { McpApp } from "./message";
import { Engine } from "./engine";
import { useShownCards, WeeklyClosures } from "./history";
import { answeredHere, cardURL, foldNeeds, keepHeld, needLists, NEEDS_SHOWN, rowKey, previewOf, previewQuery, steadyOrder, waited, type Need, type Preview } from "./needs";
import { BASE, parseRoute } from "./router";
import { AnswerButton, cx, Icon, Link, Time, useApp, useEngine } from "./ui";

/** A tap this soon after the rows moved was meant for the one that was there. */
const MOVED_MS = 500;
/** What an answer that was not sent says. */
const EARLY = "Nothing sent. Tap again.";
const TYPED = "Nothing sent. Clear what you typed, or use Send answer.";
const NEW_QUESTION = "This question was answered. Here is the new one.";

/** Marks is a set of rows, by rowKey. */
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
  setDirty: (on: boolean) => void; // its app holds what the reader changed: the row stays until it does not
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
  const listed = useMemo(() => needLists(needs, outbox, settled, (id) => roster.find((b) => b.id === id)?.name ?? "a bot", Date.now()),
    [needs, outbox, settled, roster]);
  const all = useApp((s) => s.needsAll || s.route.needs);
  const alone = useApp((s) => s.route.needs); // the whole list, as its own view
  const olderOpen = useApp((s) => s.needsOlder);
  // what the reader does with the rows: those they opened or pressed keep their place among the shown
  const [opened, setOpened] = useState<Marks>({});
  const [busy, setBusy] = useState<Marks>({});
  const [touched, setTouched] = useState<Marks>({});
  const [dirty, setDirty] = useState<Marks>({});
  const active = (key: string): boolean => Boolean(opened[key] || busy[key] || dirty[key]);
  const drawn = useRef<ReadonlyMap<string, Need>>(new Map());
  const lists = keepHeld(listed, dirty, drawn.current);
  const prevKeys = useRef<Set<string>>(new Set());
  // If a run with a saved inline answer draft mounts or reappears after temporarily going running,
  // reopen it once so the reader sees their draft (and any stale-question notice), without overriding
  // an explicit Cancel or header collapse while the row stays present.
  useEffect(() => {
    const allNeeds = [...listed.recent, ...listed.older];
    const nextKeys = new Set(allNeeds.map(rowKey));
    for (const n of allNeeds) {
      if (n.kind === "run" && n.action === "answer" && runAnswerDrafts[n.id]?.text && !prevKeys.current.has(rowKey(n))) {
        if (!n.older) setTouched(mark(rowKey(n), true));
        setOpened(mark(rowKey(n), true));
      }
    }
    prevKeys.current = nextKeys;
  }, [listed, runAnswerDrafts]);
  const fold = foldNeeds(lists, { all, olderOpen, touched, active });
  const places = useRef<{ shown: string[]; older: string[] }>({ shown: [], older: [] });
  fold.shown = steadyOrder(places.current.shown, fold.shown, rowKey);
  fold.older = steadyOrder(places.current.older, fold.older, rowKey);
  useLayoutEffect(() => {
    places.current = { shown: fold.shown.map(rowKey), older: fold.older.map(rowKey) };
    drawn.current = new Map([...fold.shown, ...fold.older].map((n) => [rowKey(n), n]));
  });
  const order = [...fold.shown, ...(fold.showOlder && olderOpen ? fold.older : [])].map((n) => n.key).join(" ");
  const section = useRef<HTMLElement>(null);
  const shown = [...fold.shown, ...(olderOpen ? fold.older : [])].filter((n) => !n.gone)
    .map((n) => [n.kind, n.id, n.exposureRevision ?? n.revision].join(":")).join(" ");
  useShownCards(section, !offlineSnapshot, shown);
  const weekly = alone && !offlineSnapshot ? <WeeklyClosures rows={shown} /> : null;
  const moved = useRef(0);
  const first = useRef(true);
  useLayoutEffect(() => {
    if (first.current) {
      first.current = false;
      return;
    }
    moved.current = performance.now();
    const list = section.current;
    if (!list) return;
    list.dataset.moving = "";
    const timer = setTimeout(() => delete list.dataset.moving, MOVED_MS);
    return () => {
      clearTimeout(timer);
      delete list.dataset.moving;
    };
  }, [order]);
  const steady = (): boolean => performance.now() - moved.current >= MOVED_MS;
  // an older row is in its own list, which stays while it is used
  const touch = (n: Need): void => {
    if (!n.older) setTouched(mark(rowKey(n), true));
  };
  const use = (n: Need): Use => ({
    opened: opened[rowKey(n)] === true, busy: busy[rowKey(n)] === true,
    setOpened: (on) => { touch(n); setOpened(mark(rowKey(n), on)); },
    setBusy: (on) => { if (on) touch(n); setBusy(mark(rowKey(n), on)); },
    setDirty: (on) => { if (on) touch(n); setDirty(mark(rowKey(n), on)); },
  });
  const toggle = useRef<HTMLButtonElement>(null);
  const showAll = (on: boolean): void => {
    engine.haptics.play("tick");
    if (!on) setTouched((marks) => Object.fromEntries(Object.keys(marks).filter(active).map((key) => [key, true])));
    engine.store.set({ needsAll: on, ...(on ? {} : { needsOlder: fold.older.some((n) => active(rowKey(n))) }) });
    if (!on) requestAnimationFrame(() => toggle.current?.scrollIntoView({ block: "nearest" }));
  };
  const rows = (list: Need[]): ReactNode => (
    <ul className="flex flex-col gap-1.5">
      {list.map((n) => <NeedRow key={rowKey(n)} need={n} now={now} bot={roster.find((b) => b.id === n.botId)} steady={steady} use={use(n)} />)}
    </ul>
  );
  const count = lists.recent.filter((n) => !n.gone).length;
  const olderCount = lists.olderCount - (lists.older.length - fold.older.length);
  const groups = offlineSnapshot ? undefined : needs.groupResults;
  if (!lists.recent.length && !lists.olderCount && !groups?.length) {
    if (offlineSnapshot) return null;
    return <>{weekly}<p data-needs data-needs-none role="status" className="px-2.5 pb-2 text-[13px] text-muted">Nothing needs you</p></>;
  }
  return (
    <section ref={section} data-needs aria-label="Needs you" className="pb-1">
      {weekly}
      <h2 className={cx("flex items-center gap-2 px-2.5 pb-1 text-[13px] font-semibold text-muted", count > 0 && "max-md:sr-only")}>{/* on a phone the switch above says it */}
        {count ? <>Needs you <span data-needs-count className="tabular-nums text-orange">{count}</span></> : "Nothing new needs you"}
      </h2>
      {rows(fold.shown)}
      {groups?.map((group) => (
        <section key={group.cards[0]?.id} data-group-result aria-label="Recently decided bot changes" className="mt-2 rounded-[14px] border border-solid border-line bg-raised">
          {group.cards.map((card) => (
            <McpApp key={card.id} card={card} saved={false} />
          ))}
        </section>
      ))}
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

function AdviceLine({ botName, verdict, reason, aboutSelf, fromPrimary, prefix }: {
  botName: string; verdict: string; reason: string; aboutSelf: boolean; fromPrimary: boolean; prefix?: string;
}): ReactNode {
  const label = adviceVerdictLabel(verdict);
  if (label && reason) {
    const border = verdict === "approve" ? "border-green" : verdict === "look_first" ? "border-orange" : "border-line-strong";
    const speaker = aboutSelf ? `${botName}, about itself` : botName;
    return (
      <span data-advice data-advice-verdict={verdict}
        className={cx("mt-0.5 block border-0 border-l-2 border-solid pl-2 text-[12.5px] leading-snug text-fg-2 wrap-anywhere", border)}>
        {prefix && <span className="font-medium text-muted">{prefix}: </span>}
        <strong className="font-semibold text-fg">{speaker}: {label}.</strong> {reason}
      </span>
    );
  }
  if (fromPrimary) {
    return (
      <span data-advice data-advice-self className="mt-0.5 block text-[12px] text-muted">
        {prefix ? `${prefix}: ` : ""}Own request — no separate advice.
      </span>
    );
  }
  return null;
}

/** PostWords is why a bot asks, in its own words: what it posted about the request. All of them, on a tap, when they are cut. */
function PostWords({ need: n }: { need: Need }): ReactNode {
  const engine = useEngine();
  const [el, setEl] = useState<HTMLElement | null>(null);
  const [all, setAll] = useState(false);
  const cut = useCut(el, n.postText);
  // on a card for several bots its words may be about only one
  const members = n.botUpdate?.members ?? [];
  const about = members.length > 1 && members.find((m) => m.proposalId === n.postRequestId)?.botName;
  const words = <>{about && <span data-post-about>About {about}. </span>}{n.postBotName !== n.asker && <strong className="font-semibold text-fg">{n.postBotName}: </strong>}{n.postText}</>;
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

function NeedAdvice({ need: n }: { need: Need }): ReactNode {
  if (n.kind !== "proposal" && n.kind !== "permission") return null;
  return (
    <AdviceLine
      botName={n.adviceBotName}
      verdict={n.adviceVerdict}
      reason={n.adviceReason}
      aboutSelf={n.adviceAboutSelf}
      fromPrimary={(n.fromPrimaryBot || !!n.botUpdate?.members.every((m) => m.fromPrimaryBot)) && !n.postText}
    />
  );
}

/** MoreWaiting is how many more decisions of the bot wait behind this one. */
function MoreWaiting({ count }: { count: number }): ReactNode {
  return <span data-more-waiting className="text-[12.5px] text-muted">{count} more {count === 1 ? "waits" : "wait"}</span>;
}

function Review({ need, saved, onUse, onDirty }: { need: Need; saved: boolean; onUse?: (active: boolean) => void; onDirty: (dirty: boolean) => void }): ReactNode {
  const version = [need.revision, ...(need.botUpdate?.members ?? []).map((m) => `${m.proposalId}:${m.revision}`)].join(" ");
  if (!need.card) return <><span data-ask>{need.text}</span><a data-review href={cardURL(need)} className={quietPill}>Open</a></>;
  return (
    <>
      {need.passReason && <p data-pass-reason className="m-0 px-3 pt-2 text-[12.5px] leading-snug text-fg-2 wrap-anywhere"><strong className="font-semibold text-fg">Passed to you:</strong> {need.passReason}</p>}
      <McpApp onUse={onUse} onDirty={onDirty} version={version} gone={need.gone} saved={saved} card={need.card} />
    </>
  );
}

export function PostRequest({ need, saved, onDirty, children }: { need: Need; saved: boolean; onDirty: (dirty: boolean) => void; children?: ReactNode }): ReactNode {
  return <div data-post-request={need.kind} className="mt-2.5 min-w-0 rounded-[14px] border border-solid border-line bg-raised">
    <Review need={need} saved={saved} onDirty={onDirty} />
    {children}
  </div>;
}

// The first response has the request but no signed address. Keep the next row in
// place as the stream adds the app and the app reports its compact height.
function reviewSpace(n: Need): number | undefined {
  const frame = 300 + 14; // compact text and controls, top margin and row borders
  switch (n.kind) {
    case "devbox": case "standing_input": case "run_access": return 55 + PANEL_PX[n.kind];
    case "schedule": return frame + PANEL_PX.schedule;
    case "run": return n.action === "review" ? frame + PANEL_PX.signoff : undefined;
    case "proposal": return frame + (n.groupCount > 1 ? PANEL_PX.group : PANEL_PX.proposal);
    case "permission": return frame + PANEL_PX.agent_token;
    default: return undefined;
  }
}

function NeedRow({ need: n, now, bot, steady, use }: { need: Need; now: number; bot: BotRosterRow | undefined; steady: () => boolean; use: Use }): ReactNode {
  const engine = useEngine();
  const { opened, busy, setOpened, setBusy, setDirty } = use;
  const [ask, setAsk] = useState<HTMLSpanElement | null>(null);
  const cut = useCut(ask, n.text);
  const saved = useApp((s) => s.offlineUpdated !== "");
  const answered = useApp((s) => answeredHere(n, s.answered));
  const expandable = n.kind === "run" && n.action === "answer";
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
  const link = n.link && new URL(n.link, location.origin);
  const route = link && link.origin === location.origin && link.pathname.startsWith(BASE + "/") ? parseRoute(link) : null;
  const card = route ? "" : n.link || cardURL(n);
  const chat = route ?? (bot && { bot: Engine.refOf(bot), thread: n.threadId === bot.defaultThreadId ? "" : n.threadId });
  const more = n.waiting > 0 && <MoreWaiting count={n.waiting} />;
  if (n.card) return (
    <li data-need={n.kind} data-need-id={n.id} data-revision={n.exposureRevision ?? n.revision} style={{ minHeight: reviewSpace(n) }} className="min-w-0 rounded-[14px] border border-solid border-line bg-raised">
      <Review need={n} saved={saved} onUse={setOpened} onDirty={setDirty} />
      {n.postText && <PostWords need={n} />}
      {more}
    </li>
  );
  // as a sign-off's card shows what was decided, until the server drops the row
  if (answered) return (
    <li data-need={n.kind} data-need-id={n.id} data-revision={n.exposureRevision ?? n.revision} className="min-w-0 rounded-[14px] border border-solid border-line bg-raised px-3 py-2">
      <p data-answered className="m-0 truncate text-[13.5px] text-muted">Answered: {n.text}</p>
    </li>
  );
  const what = (
    <>
      <span className="flex items-center gap-2">
        <span data-asker className="min-w-0 flex-1 truncate text-[14.5px] font-semibold text-fg">
          {n.askerKind === "claimed" ? `${(!n.botId && n.askerClaimed) || n.asker} (claimed)` : n.asker}
        </span>
        <time dateTime={n.askedAt} title={`Waits for ${wait.long}`} aria-label={`waits for ${wait.long}`} className="shrink-0 text-[12.5px] tabular-nums text-muted">{wait.short}</time>
      </span>
      <span ref={setAsk} data-ask className={cx("text-[13.5px] text-fg-2 wrap-anywhere", n.kind !== "topic" ? "line-clamp-2" : !opened && "line-clamp-[12]")}>{n.text}</span>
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
  const topic = n.kind === "topic"; // its question is read here, all of it, and answered there
  const beside = !topic && !opened && n.action !== "decide" && n.kind !== "failed" && n.kind !== "decision";
  const main = expandable ? <button type="button" data-expand aria-expanded={opened} onClick={toggle} className={cx("tap text-left", body)}>{what}</button>
    : card ? <a href={card} onClick={open} className={body}>{what}</a> : chat ? <Link to={chat} className={body}>{what}</Link> : <div className={body}>{what}</div>;
  return (
    <li data-need={n.kind} data-need-id={n.id} data-revision={n.exposureRevision ?? n.revision} style={{ minHeight: reviewSpace(n) }} className={cx("flex flex-col gap-1.5 rounded-[14px] border border-solid border-line bg-raised px-3 py-2", beside && "max-md:flex-row max-md:items-center max-md:gap-3 max-md:*:first:flex-1")}>
      {n.postText ? <div className="flex min-w-0 flex-col gap-1">{main}<PostWords need={n} />{more}</div> : main}
      {topic && (cut || opened) && (
        <button type="button" data-more-words aria-expanded={opened} onClick={toggle}
          className="tap flex items-center text-[12.5px] font-medium text-muted pointer-coarse:min-h-11">{opened ? "Less" : "More"}</button>
      )}
      {expandable && opened && <RunAnswer need={n} card={card} busy={busy} act={act} steady={steady} close={() => setOpened(false)} />}
      <div className="flex flex-wrap gap-2 empty:hidden">
        {["preview", "decide", "review"].includes(n.action) && (route
          ? <Link to={route} label={`Open: ${n.text}`} className={quietPill}>Open</Link>
          : <a data-review href={card} onClick={open} aria-label={`Open: ${n.text}`} className={quietPill}>Open</a>)}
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
 * useCut says whether the lines of a row leave out some of its words. It takes the element, not a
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

/** RunAnswer is a run's whole question, inside its row, and the box that answers it. */
function RunAnswer({ need: n, card, busy, act, steady, close }: {
  need: Need; card: string; busy: boolean; act: (fn: () => Promise<boolean>) => () => void; steady: () => boolean; close: () => void;
}): ReactNode {
  const engine = useEngine();
  const [all, setAll] = useState<Preview | "failed" | "gone" | null>(null);
  const savedDraft = n.kind === "run" ? engine.store.get().runAnswerDrafts[n.id] : undefined;
  const [reply, setReply] = useState(() => savedDraft?.text ?? "");
  const [staleNotice, setStaleNotice] = useState("");
  const [reload, setReload] = useState(0);
  const [note, setNote] = useState({ text: "", at: 0 });
  const shown = useRef(0);
  const ask = useRef(0); // the one last shown here
  const form = useRef<HTMLFormElement>(null);
  const notice = useRef<HTMLParagraphElement>(null);
  const focused = useRef(false); // the reader was in the form when its question went
  const query = previewQuery(n);
  const revision = n.exposureRevision ?? 0; // the run's newest ask, as the server's row has it
  const aim = useRef<Aim | null>(null);
  useEffect(() => {
    const el = form.current;
    if (!el) return;
    const guard = watchAim(el, () => el.querySelectorAll("button"), MOVED_MS);
    aim.current = guard;
    return () => guard.stop();
  }, []);
  useEffect(() => {
    const stop = new AbortController();
    querySQLRows(query, { signal: stop.signal, redirectOnUnauthorized: true })
      .then((rows) => {
        const pv = previewOf(n.kind, rows);
        // the same question again stays as it is, and takes a tap at once
        setAll((cur) => (pv && cur && typeof cur === "object" && cur.askEventId === pv.askEventId && cur.text === pv.text ? cur : pv ?? "gone"));
        const nextAsk = pv?.askEventId ?? 0;
        if (!nextAsk) return;
        // the draft keeps the question it was typed for until it is edited, so the notice is there again when the row is reopened
        const curDraft = engine.store.get().runAnswerDrafts[n.id];
        const kept = Boolean(curDraft && curDraft.text.trim() && curDraft.askEventId > 0 && curDraft.askEventId !== nextAsk);
        if (kept && curDraft) setReply(curDraft.text);
        if (kept || (ask.current > 0 && ask.current !== nextAsk)) setStaleNotice(NEW_QUESTION);
        ask.current = nextAsk;
      })
      .catch(() => stop.signal.aborted || setAll("failed"));
    return () => stop.abort();
  }, [query, n.kind, n.id, engine, reload, revision]);
  useLayoutEffect(() => {
    shown.current = performance.now();
  }, [all]);
  // The controls of a question go as soon as the run is known to ask another one.
  const ready = all !== null && typeof all === "object" && !(all.askEventId && revision > all.askEventId);
  if (!ready && all !== null && typeof all === "object" && form.current?.contains(document.activeElement)) focused.current = true;
  useLayoutEffect(() => {
    if (staleNotice && focused.current && ready) {
      focused.current = false;
      notice.current?.focus();
    }
  }, [staleNotice, ready]);
  // One that began too soon after the buttons moved, or was held while they did (lib/aim.ts).
  const missed = (e: MouseEvent): void => {
    if (!(e.target instanceof Element && e.target.closest("[data-choice], [data-send-answer]")) || !aim.current) return;
    if (!aim.current.early(aim.current.press(e.nativeEvent))) return;
    e.preventDefault();
    e.stopPropagation();
    say(EARLY);
  };
  const say = (text: string): void => setNote((cur) => ({ text, at: cur.at + 1 }));
  const send = (choice: boolean, answer: (askEventId: number) => Promise<"ok" | "stale" | "error">): void => {
    if (!ready || busy) return;
    if (!steady() || performance.now() - shown.current < MOVED_MS) return say(EARLY);
    if (choice && reply.trim()) return say(TYPED);
    say("");
    const asked = all.askEventId ?? 0;
    const inForm = form.current?.contains(document.activeElement) ?? false;
    act(async () => {
      const res = await answer(asked);
      // this row may be gone, and another of the run here in its place
      const newest = engine.store.get().needs.items.find((row) => row.kind === "run" && row.id === n.id)?.exposureRevision ?? 0;
      if (ask.current !== asked || newest > asked) return res === "ok"; // the run's next question is here already
      if (res === "ok") close();
      if (res === "stale") {
        focused.current = inForm;
        setAll(null);
        setReload((r) => r + 1);
      }
      return res === "ok";
    })();
  };
  const sendAnswer = (): void => {
    if (reply.trim()) send(false, (id) => engine.replyRun(n, reply, id));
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
      <form ref={form} className="flex min-w-0 flex-col gap-2" onClickCapture={missed} onSubmit={(e) => { e.preventDefault(); sendAnswer(); }}>
        {staleNotice && <p ref={notice} tabIndex={-1} role="alert" data-stale-ask className="m-0 text-[12.5px] font-medium text-orange">{staleNotice}</p>}
        {ready && all.choices && (
          <div key={`choices:${all.askEventId ?? 0}`} data-choices role="group" aria-label="Answers the run offers" className="flex min-w-0 flex-col gap-1.5">
            {all.choices.map((c) => (
              <button key={c.key} type="button" data-choice={c.key} disabled={busy} onClick={() => send(true, (id) => engine.chooseRun(n, c.key, id))}
                className="tap w-full rounded-[10px] border border-solid border-line-strong bg-bg px-3 py-2 text-left text-[13.5px] font-semibold text-fg wrap-anywhere disabled:opacity-50 pointer-coarse:min-h-11">{c.text}</button>
            ))}
          </div>
        )}
        {ready && (
          <textarea key={`answer:${all.askEventId ?? 0}`} data-answer-input rows={2} aria-label="Your answer" placeholder="Your answer…" value={reply} disabled={busy}
            onChange={(e) => {
              const next = e.target.value;
              setReply(next);
              engine.setRunAnswerDraft(n.id, next, all.askEventId ?? 0);
              if (staleNotice) setStaleNotice("");
              if (note.text) say("");
            }}
            className="w-full resize-y rounded-[10px] border border-solid border-line-strong bg-bg px-2.5 py-2 text-[14px] text-fg focus:border-muted focus:outline-none" />
        )}
        <div className="grid text-[12.5px] leading-[18px] text-fg-2">{/* it has the room of the longest notice, so nothing moves for one */}
          <span aria-hidden className="invisible" style={{ gridArea: "1 / 1" }}>{TYPED}</span>
          <p role="status" data-answer-note className="m-0" style={{ gridArea: "1 / 1" }}>{note.text && <span key={note.at}>{note.text}</span>}</p>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          {ready && <button key={`send:${all.askEventId ?? 0}`} type="submit" data-send-answer disabled={busy || !reply.trim()} className={primaryPill}>Send answer</button>}
          <button type="button" disabled={busy} onClick={close} className={quietPill}>Cancel</button>
          <a data-page href={card} className="tap ml-auto inline-flex items-center px-1 text-[13px] text-muted pointer-coarse:min-h-11">Open its page</a>
        </div>
      </form>
    </div>
  );
}
