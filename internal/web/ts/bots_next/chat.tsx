// One thread's chat: its header, its goals, the messages and the composer. The last few chats stay
// on the page, hidden, so going back to one is instant and its MCP Apps keep running.

import { Fragment, memo, useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, type ReactNode, type RefObject } from "react";
import type { BotRosterRow, BotStreamBackground, BotStreamGoal } from "../api/types.gen";
import { chatItems, isOpen, type ChatItem, type FoldItem, emptyThread, hasNewer, hasOlder, lastMessageId, liveStatus, threadGoals, threadStatus, type LiveStatus, type ThreadState } from "./chatstate";
import { Unarchive } from "./archive";
import { Composer } from "./composer";
import { copyWithDetails } from "./details";
import { Engine, threadName } from "./engine";
import { goalStats, goalStatus } from "./goals";
import { FoldRow, Row } from "./message";
import { formatOfflineUpdated } from "./offline_cache";
import { OutlinerPlaces } from "./outliner_card";
import { useRows } from "./rows";
import { Scroller } from "./scroll";
import { AnswerButton, Avatar, cx, Icon, IconButton, Link, useApp, useEngine } from "./ui";
import { Elapsed } from "./work";
import { livingPagesQuery, useQuery } from "./workspace_data";

const NO_THREAD = emptyThread();
/** Older messages load once the reader is this many screens from the top. */
const OLDER_SCREENS = 2;
/** By themselves, without a scroll, they load until the chat is this many screens longer than its box: folds leave few rows of a page. */
const FILL_SCREENS = 0.5;
/** At most this many pages in a row: talk between bots may fold a thousand messages into one line. A reader who goes up gets as many again. */
const FILL_PAGES = 2;
/** A message gone to that has not come by then is said to be loading. */
const REACHING_MS = 300;

export const ChatPane = memo(function ChatPane({ botId, threadId, shown }: { botId: string; threadId: string; shown: boolean }): ReactNode {
  const engine = useEngine();
  const bot = useApp((s) => s.roster.find((b) => b.id === botId));
  const thread = useApp((s) => s.threads[threadId]) ?? NO_THREAD;
  const offlineUpdated = useApp((s) => s.offlineUpdated);
  const offlineSnapshot = offlineUpdated !== "";
  // only a list asked for with this thread can lack it because it is gone: an older one lacks a thread made since
  const gone = useApp((s) => s.listedFor[botId] === threadId && !s.threadLists[botId]?.some((t) => t.id === threadId));
  const jump = useApp((s) => (s.jump?.threadId === threadId ? s.jump : null));
  const outbox = useApp((s) => s.outbox.filter((m) => m.threadId === threadId));
  const items = useMemo(() => chatItems(thread, outbox), [thread, outbox]);
  const box = useRef<HTMLDivElement>(null);
  const content = useRef<HTMLDivElement>(null);
  const scroller = useRef<Scroller | null>(null);
  const [atEnd, setAtEnd] = useState(true);
  const [news, setNews] = useState(false);
  const newest = items.findLast((i) => i.kind !== "start")?.key;
  const lastMessage = lastMessageId(thread);
  const place = engine.places.get(threadId);
  const { rows, from } = useRows(items, thread.open.id, place.end ? 0 : (place.id ?? 1));
  const more = hasOlder(thread) && from === 0; // what is here is drawn first
  const moreNewer = hasNewer(thread);
  const { open, older, newer } = thread;
  const [unfolded, setUnfolded] = useState<ReadonlySet<number>>(new Set()); // a message in each fold the reader opened
  const [highlighted, setHighlighted] = useState(0);
  const linked = useApp((s) => (shown ? s.route.message : 0)); // the message the address names, and the words it was found by
  const find = useApp((s) => (shown ? s.route.find : ""));
  const newAt = open.id && !open.linked ? items.find((i) => i.kind === "message" && i.message.id >= open.id)?.key : undefined;

  useEffect(() => {
    if (!open.linked || !open.id) return;
    setHighlighted(open.id);
    const t = setTimeout(() => setHighlighted((cur) => (cur === open.id ? 0 : cur)), 2600);
    return () => clearTimeout(t);
  }, [open.id, open.linked, open.n]);

  const filled = useRef(0); // pages since the reader last went up
  const loadOlder = useCallback((screens = OLDER_SCREENS) => {
    const b = box.current;
    if (!nearTop.current || !b || b.clientHeight <= 0 || b.scrollTop >= b.clientHeight * screens || filled.current >= FILL_PAGES) return;
    nearTop.current = null; // until this one is here
    filled.current++;
    void engine.loadOlder(botId, threadId);
  }, [engine, botId, threadId]);
  const goUp = useCallback(() => {
    filled.current = 0;
    loadOlder();
  }, [loadOlder]);
  const wantsOlder = shown && more && older === "";
  const nearTop = useRef<(() => void) | null>(null);
  nearTop.current = wantsOlder ? loadOlder : null;

  const loadNewer = useCallback((screens = OLDER_SCREENS) => {
    const b = box.current;
    if (!nearBottom.current || !b || b.clientHeight <= 0) return;
    const dist = b.scrollHeight - b.clientHeight - b.scrollTop;
    if (dist >= b.clientHeight * screens) return;
    nearBottom.current = null;
    void engine.loadNewer(botId, threadId);
  }, [engine, botId, threadId]);
  const goDown = useCallback(() => {
    loadNewer(Infinity);
  }, [loadNewer]);
  const wantsNewer = shown && moreNewer && newer === "";
  const nearBottom = useRef<(() => void) | null>(null);
  nearBottom.current = wantsNewer ? loadNewer : null;

  useEffect(() => {
    // at an edge there is nothing to scroll: the wheel, or a finger pull, asks for more
    const b = box.current;
    if (!b) return;
    let y = 0;
    const atBottom = (): boolean => b.scrollHeight - b.clientHeight - b.scrollTop <= 2;
    const wheel = (e: WheelEvent): void => {
      if (e.deltaY < 0 && b.scrollTop <= 0) goUp();
      else if (e.deltaY > 0 && atBottom()) goDown();
    };
    const start = (e: TouchEvent): void => { y = e.touches[0]?.clientY ?? 0; };
    const pull = (e: TouchEvent): void => {
      const cy = e.touches[0]?.clientY ?? 0;
      if (cy > y + 10 && b.scrollTop <= 0) goUp();
      else if (cy < y - 10 && atBottom()) goDown();
    };
    b.addEventListener("wheel", wheel, { passive: true });
    b.addEventListener("touchstart", start, { passive: true });
    b.addEventListener("touchmove", pull, { passive: true });
    return () => {
      b.removeEventListener("wheel", wheel);
      b.removeEventListener("touchstart", start);
      b.removeEventListener("touchmove", pull);
    };
  }, [goUp, goDown]);

  const shownRef = useRef(shown);
  shownRef.current = shown;

  useLayoutEffect(() => {
    if (!box.current || !content.current) return;
    const s = new Scroller(box.current, content.current, {
      end: (v) => {
        setAtEnd(v);
        if (v) setNews(false);
      },
      moved: (byReader) => {
        engine.placed(threadId, s.current(), byReader === true);
        if (byReader) {
          filled.current = 0;
          if (shownRef.current && s.atEnd) engine.reachedTail(botId, threadId);
        }
        nearTop.current?.();
        nearBottom.current?.();
      },
    });
    scroller.current = s;
    const b = box.current;
    const hold = (e: Event): void => { if (e.target instanceof Element) s.hold(e.target); };
    b.addEventListener("bots-next:hold", hold);
    b.addEventListener("copy", copyWithDetails);
    return () => {
      b.removeEventListener("bots-next:hold", hold);
      b.removeEventListener("copy", copyWithDetails);
      s.close();
    };
  }, [engine, botId, threadId]);

  // the first time there is something to show, go to what is new, or where the reader was
  const restored = useRef(false);
  const here = thread.ready || thread.updating === true;
  const seenMessage = useRef(0);
  const opened = useRef(0);
  useLayoutEffect(() => {
    const fresh = lastMessage > seenMessage.current;
    seenMessage.current = lastMessage;
    const first = !restored.current && here;
    const marked = open.n !== opened.current;
    opened.current = open.n;
    if (first) restored.current = true;
    if (marked && open.back) {
      scroller.current?.restore(engine.places.get(threadId));
    } else if (marked && open.toEnd) {
      scroller.current?.toEnd();
      if (shownRef.current && !moreNewer) engine.reachedTail(botId, threadId);
    } else if (marked && open.id && open.jump) {
      scroller.current?.openAt(open.id);
    } else if (first) {
      scroller.current?.restore(engine.places.get(threadId));
    } else if (fresh) {
      scroller.current?.arrived(marked ? open.id : 0);
    } else {
      scroller.current?.settle();
    }
  }, [items, from, unfolded, lastMessage, here, open, more, older, engine, threadId]);
  const drawn = shown && (thread.ready || (here && lastMessage > 0));
  useLayoutEffect(() => {
    if (drawn) engine.drawn(threadId);
  }, [drawn, thread, engine, threadId]);
  useEffect(() => {
    if (wantsOlder) loadOlder(FILL_SCREENS); // short enough to be near its top already
  }, [wantsOlder, items, loadOlder]);
  useEffect(() => {
    if (wantsNewer) loadNewer(FILL_SCREENS); // short enough to be near its bottom already
  }, [wantsNewer, items, loadNewer]);
  const showed = useRef(false);
  const wasWindowed = useRef(thread.windowed);
  const seenOpen = useRef(open.n);
  const seenLastId = useRef(thread.lastId);
  useEffect(() => {
    const jumped = open.n !== seenOpen.current;
    seenOpen.current = open.n;
    const grew = thread.lastId > seenLastId.current && seenLastId.current > 0;
    seenLastId.current = thread.lastId;
    if (jumped || thread.windowed || wasWindowed.current) {
      setNews(false);
      wasWindowed.current = thread.windowed;
      showed.current = restored.current;
      return;
    }
    if (showed.current && grew && scroller.current && !scroller.current.atEnd) setNews(true); // only when a new message arrives at the tail
    showed.current = restored.current;
  }, [newest, thread.windowed, thread.lastId, open.n]);

  const toEnd = useCallback(() => {
    engine.jumpToLatest(botId, threadId);
    if (!moreNewer) {
      engine.placed(threadId, { end: true }, true);
      scroller.current?.toEnd();
      if (shownRef.current) engine.reachedTail(botId, threadId);
    }
  }, [moreNewer, engine, botId, threadId]);
  const resizing = useCallback((fn: () => void) => (scroller.current ? scroller.current.resizing(fn) : fn()), []);
  const toggle = useCallback((fold: FoldItem) => {
    engine.haptics.play("tick");
    scroller.current?.keep(fold.key);
    setUnfolded((was) => (isOpen(fold, was) ? new Set([...was].filter((id) => id < fold.from || id > fold.to)) : new Set(was).add(fold.to)));
  }, [engine]);
  const paused = bot?.status === "paused";
  const retry = useCallback((turnId: string) => engine.retryTurn(botId, turnId, paused), [engine, botId, paused]);
  const chat = useMemo(() => bot && { bot, threadId }, [bot, threadId]);
  const retryLabel = bot?.archived ? "" : paused ? "Resume and retry" : "Retry";
  const sendFromCard = useCallback((text: string) => engine.send(botId, threadId, text, []), [engine, botId, threadId]);

  if (!bot || !chat) return null;
  const row = (i: Exclude<ChatItem, FoldItem>, key?: string): ReactNode => {
    const id = i.kind === "message" ? i.message.id : 0;
    return <Row key={key} chat={chat} item={i} saved={thread.updating === true && i.kind === "message" && Boolean(i.post || i.message.cards?.length)} highlighted={id > 0 && highlighted === id} find={id > 0 && linked === id ? find : ""} foundAt={id > 0 && linked === id ? open.n : 0}
      send={sendFromCard} retry={retry} retryLabel={retryLabel} />;
  };
  const main = threadId === bot.defaultThreadId;
  const goals = threadGoals(thread, threadId, main);
  const background = thread.bot?.ownerMain && !offlineSnapshot ? thread.bot.background : undefined;
  return (
    <section aria-label={`Chat with ${bot.name}`} data-pane={threadId} data-shown={shown || undefined} inert={!shown}
      className={cx("absolute inset-0 flex min-w-0 flex-col bg-bg", !shown && "invisible")}>
      <Header bot={bot} threadId={threadId} thread={thread} />
      {offlineSnapshot && <Banner data-offline-banner>{formatOfflineUpdated(offlineUpdated)}</Banner>}
      {!offlineSnapshot && goals.length > 0 && (
        <GoalStrips bot={bot} goals={goals} threadId={threadId} />
      )}
      {background && (main ? background.working + background.queued > 0 && <BackgroundLine bot={bot} background={background} />
        : threadId === background.threadId && (
          <Link to={{ bot: Engine.refOf(bot) }} className={ASIDE}>
            <span className="min-w-0 flex-1 truncate">Its work for others and on its own</span><span className="shrink-0 font-medium text-fg-2">Main chat</span>
          </Link>
        ))}
      {bot.archived ? <><Banner>This bot is archived: its history stays readable, and it takes no more turns.</Banner>
        {!offlineSnapshot && shown && <Unarchive bot={bot} center className="shrink-0 border-0 border-b border-solid border-line px-4 py-2 text-center" />}</>
        : bot.status === "paused" && <Banner>This bot is paused: messages wait until you resume it in Settings.</Banner>}
      <div className="relative min-h-0 flex-1">
        <div ref={box} className="chat-scroll absolute inset-0" data-chat tabIndex={-1}>
          <div ref={content} role="log" aria-live={from ? "off" : "polite"} className={cx("mx-auto flex min-h-full max-w-[46rem] flex-col gap-4 px-4 py-6 md:px-6", (more || from > 0 || thread.pagedBefore > 0) && "justify-end")}>
            {more && thread.ready && <Older failed={older === "failed"} waits={older === "" && filled.current >= FILL_PAGES} retry={() => void engine.loadOlder(botId, threadId)} load={goUp} />}
            <OutlinerPlaces messages={thread.messages}>{rows.map((item) => (
              <Fragment key={item.key}>
                {item.key === newAt && <NewLine />}
                {item.kind !== "fold" ? row(item) : (
                  <>
                    <FoldRow item={item} open={isOpen(item, unfolded)} toggle={toggle} />
                    {isOpen(item, unfolded) && (
                      <>
                        {item.items.map((i) => i.kind !== "fold" && row(i, i.key))}
                        <button type="button" onClick={() => toggle(item)} data-fold-close
                          className="tap flex items-center justify-center gap-1.5 self-center rounded-full px-3.5 py-1 text-[13px] font-medium text-fg-2 hover:bg-raised">
                          <span className="inline-flex rotate-180"><Icon name="chevron" size={14} /></span>Fold {item.count === 1 ? "it" : `these ${item.count} messages`}
                        </button>
                      </>
                    )}
                  </>
                )}
              </Fragment>
            ))}</OutlinerPlaces>
            {moreNewer && thread.ready && <Newer failed={newer === "failed"} retry={() => void engine.loadNewer(botId, threadId)} />}
            {!items.length && <p className="m-auto text-center text-[14.5px] text-muted">{gone ? "This thread is not here any more." : thread.ready ? "No messages in this thread yet. Say hello." : offlineSnapshot ? "Not saved on this device. Connect to load this chat." : "Loading…"}</p>}
          </div>
        </div>
        {jump && <Reaching key={jump.id} failed={jump.failed} retry={() => engine.jumpToMessage(botId, threadId, jump.id)} dismiss={() => engine.jump(null)} />}
        {(!atEnd || moreNewer) && (
          <button type="button" onClick={toEnd} data-to-end
            className="tap absolute bottom-3 left-1/2 inline-flex h-9 -translate-x-1/2 items-center gap-1.5 rounded-full border border-solid border-line-strong bg-panel px-3.5 text-[13px] font-medium shadow-md">
            <Icon name="down" size={15} />{(thread.windowed ? thread.windowHasNew : news) ? "New messages" : "Latest"}
          </button>
        )}
      </div>
      {!bot.archived && (
        <div className="shrink-0 px-2.5 pb-[calc(.6rem+env(safe-area-inset-bottom,0px))] pt-1.5 md:px-6 in-data-keyboard:pb-2">
          <Composer bot={bot} threadId={threadId} shown={shown} onSend={toEnd} resizing={resizing} />
        </div>
      )}
    </section>
  );
});

/** NewLine is above the first message that was unread when the chat was opened. */
function NewLine(): ReactNode {
  return (
    <div role="separator" aria-label="New messages" data-new-line className="-mb-1 flex items-center gap-3 text-[12px] font-semibold leading-4 text-orange">
      <span className="h-px flex-1 bg-line-strong" />New<span className="h-px flex-1 bg-line-strong" />
    </div>
  );
}

/** Older holds the place, and the height, of the messages before these while they load, or wait to be asked for. */
function Older({ failed, waits, retry, load }: { failed: boolean; waits: boolean; retry: () => void; load: () => void }): ReactNode {
  const button = "tap rounded-full border border-solid border-line-strong px-3.5 py-1 font-semibold text-fg hover:bg-raised";
  return (
    <div data-older={failed ? "failed" : waits ? "waits" : "loading"} role="status" className="flex h-11 shrink-0 items-center justify-center gap-2 text-[13px] text-muted">
      {failed ? <>Older messages did not load.<button type="button" onClick={retry} className={button}>Retry</button></> : waits ? <button type="button" onClick={load} className={button}>Load older messages</button> : "Loading older messages…"}
    </div>
  );
}

/** Newer holds the place of messages after a jumped-to window while they load. */
function Newer({ failed, retry }: { failed: boolean; retry: () => void }): ReactNode {
  const button = "tap rounded-full border border-solid border-line-strong px-3.5 py-1 font-semibold text-fg hover:bg-raised";
  return (
    <div data-newer={failed ? "failed" : "loading"} role="status" className="flex h-11 shrink-0 items-center justify-center gap-2 text-[13px] text-muted">
      {failed ? <>Newer messages did not load.<button type="button" onClick={retry} className={button}>Retry</button></> : "Loading newer messages…"}
    </div>
  );
}

/** Reaching says that the message the reader goes to is still loading, or did not load. One that comes quickly says nothing. */
function Reaching({ failed, retry, dismiss }: { failed: boolean; retry: () => void; dismiss: () => void }): ReactNode {
  const [slow, setSlow] = useState(false);
  useEffect(() => {
    const t = setTimeout(() => setSlow(true), REACHING_MS);
    return () => clearTimeout(t);
  }, []);
  if (!failed && !slow) return null;
  return (
    <div data-jump={failed ? "failed" : "loading"} role="status"
      className="absolute left-1/2 top-3 z-10 flex min-h-9 w-max max-w-[calc(100%-1.5rem)] -translate-x-1/2 items-center gap-2 rounded-full border border-solid border-line-strong bg-panel py-1 pl-3.5 pr-3.5 text-[13px] text-fg-2 shadow-md">
      {failed ? <>That message did not load.<button type="button" onClick={retry} className="tap rounded-full border border-solid border-line-strong px-3 py-0.5 font-semibold text-fg hover:bg-raised">Retry</button>
        <IconButton icon="close" label="Dismiss" onClick={dismiss} className="-mr-2.5" /></> : "Loading that message…"}
    </div>
  );
}

function Banner({ children, ...rest }: { children: ReactNode; "data-offline-banner"?: boolean }): ReactNode {
  return <p {...rest} className="shrink-0 border-0 border-b border-solid border-line px-4 py-2 text-center text-[13px] text-muted">{children}</p>;
}

const ASIDE = "tap flex shrink-0 items-center gap-2 border-0 border-b border-solid border-line px-4 py-1.5 text-[13px] text-muted no-underline hover:bg-subtle hover:text-muted";

/** BackgroundLine says quietly that the bot works on something else than this chat, and opens where. */
function BackgroundLine({ bot, background: b }: { bot: BotRosterRow; background: BotStreamBackground }): ReactNode {
  const more = b.working > 1 ? ` and ${b.working - 1} more` : "";
  return (
    <Link to={{ bot: Engine.refOf(bot), thread: b.threadId }} className={ASIDE}>
      <span data-background-line className="flex min-w-0 flex-1 items-center gap-2">
        <span className={cx("size-2 shrink-0 rounded-full", b.working ? "breathe bg-green" : "bg-faint")} />
        <span className="shrink-0">{b.working ? "Working in the background" : "Work waits in the background"}</span>
        {b.working > 0 && (b.doing || more) && <span className="min-w-0 truncate text-faint">{b.doing || "Messages"}{more}</span>}
      </span>
      <span className="inline-flex shrink-0 -rotate-90"><Icon name="chevron" size={14} /></span>
    </Link>
  );
}

function Header({ bot, threadId, thread: chat }: { bot: BotRosterRow; threadId: string; thread: ThreadState }): ReactNode {
  const engine = useEngine();
  const ref = Engine.refOf(bot);
  const thread = threadId === bot.defaultThreadId ? "" : threadId;
  const offline = useApp((s) => s.offline);
  const offlineUpdated = useApp((s) => s.offlineUpdated);
  const offlineSnapshot = offlineUpdated !== "";
  const known = chat.ready && !offline && !offlineSnapshot;
  const live = known ? liveStatus(chat) : null;
  const status = known ? threadStatus(chat) : "";
  let line: ReactNode;
  if (offlineSnapshot) line = "Offline";
  else if (offline) line = "Reconnecting…";
  else if (chat.updating) line = <span data-updating className="inline-block rounded-full bg-raised px-2 text-[11px] leading-4 text-fg-2">Updating…</span>;
  else if (live) {
    line = (
      <span className="flex min-w-0 items-center gap-1.5 text-fg-2">
        <span className="breathe size-1.5 shrink-0 rounded-full bg-green" /><span className="truncate" data-live-text>{live.text}</span><span className="inline-flex shrink-0"><Icon name="chevron" size={12} /></span>
      </span>
    );
  } else line = status || <span className={cx(!bot.modelIsGroup && "font-mono text-[11px]")}>{bot.model}</span>;
  return (
    <header className="flex min-h-[52px] pointer-coarse:min-h-14 shrink-0 items-center gap-1 border-0 border-b border-solid border-line px-1.5 pt-[env(safe-area-inset-top,0px)] md:pl-4">
      <IconButton icon="back" label="Back to Bots" className="md:hidden" onClick={() => engine.router.go({})} />
      <span className="mr-1.5 inline-flex max-md:-ml-1"><Avatar bot={bot} size="sm" offline={!known} /></span>
      <div className="relative flex min-h-11 min-w-0 flex-1 flex-col justify-center">
        <ThreadMenu bot={bot} threadId={threadId} half={live !== null} />
        {live && <LiveLog bot={bot} threadId={threadId} live={live} />}
        {/* the steps of a turn come every few seconds: read out on demand (LiveLog's button), not each as it comes */}
        <div className="pointer-events-none relative truncate text-xs text-muted" role="status" aria-live={live ? "off" : undefined} data-status>{line}</div>
      </div>
      {!bot.archived && <IconButton icon="compose" label="New chat" disabled={offlineSnapshot} title={offlineSnapshot ? "Unavailable offline" : "New chat: a fresh conversation; the bot keeps its memory"} onClick={() => void engine.newThread(bot)} />}
      <IconButton icon="panel" label="Workspace" disabled={offlineSnapshot} title={offlineSnapshot ? "Unavailable offline" : "Workspace: goals, pages, memory, skills and routines"} onClick={() => engine.router.go({ bot: ref, thread, tab: "pages" })} />
      <IconButton icon="gear" label="Bot settings" disabled={offlineSnapshot} title={offlineSnapshot ? "Unavailable offline" : "Bot settings"} onClick={() => engine.router.go({ bot: ref, thread, tab: "settings" })} />
    </header>
  );
}

const POP_ITEM = "tap flex w-full items-center gap-2.5 rounded-lg px-2.5 py-2 text-left text-[14px] text-fg no-underline hover:bg-raised";

/** useDismiss closes what a button of root opened, on a press outside root or Escape. */
function useDismiss(open: boolean, close: () => void, root: RefObject<HTMLElement | null>, button: RefObject<HTMLElement | null>): void {
  const latest = useRef(close);
  latest.current = close;
  useEffect(() => {
    if (!open) return;
    const outside = (e: Event): void => {
      if (!root.current?.contains(e.target as Node)) latest.current();
    };
    const escape = (e: KeyboardEvent): void => {
      if (e.key !== "Escape") return;
      latest.current();
      button.current?.focus();
    };
    document.addEventListener("pointerdown", outside);
    document.addEventListener("keydown", escape);
    return () => {
      document.removeEventListener("pointerdown", outside);
      document.removeEventListener("keydown", escape);
    };
  }, [open, root, button]);
}

/** LiveLog makes the header's lower half, where the running turn's step is, open what the turn has done so far. */
function LiveLog({ bot, threadId, live }: { bot: BotRosterRow; threadId: string; live: LiveStatus }): ReactNode {
  const engine = useEngine();
  const [open, setOpen] = useState(false);
  const root = useRef<HTMLDivElement>(null);
  const button = useRef<HTMLButtonElement>(null);
  useDismiss(open, () => setOpen(false), root, button);
  const { turn, text, steps } = live;
  return (
    <div ref={root}>
      <button ref={button} type="button" data-live-status aria-expanded={open} aria-label={`Live activity: ${text}`} onClick={() => { engine.haptics.play("tick"); setOpen(!open); }}
        className="absolute inset-x-0 -bottom-1 top-1/2 rounded-lg pointer-coarse:-bottom-1.5" />
      {open && (
        <div role="region" aria-label="Live activity" data-live-log
          className="absolute -left-1 max-md:-left-10 top-[calc(100%+6px)] z-20 w-80 max-w-[calc(100vw-4.5rem)] rounded-2xl border border-solid border-line-strong bg-panel p-3 text-[13px] shadow-md">
          <div className="flex items-center gap-2 text-muted">
            <span className="breathe size-2 shrink-0 rounded-full bg-green" />
            <span className="min-w-0 flex-1 font-semibold text-fg wrap-anywhere">{text}</span>
            {turn.startedAt && <Elapsed since={turn.startedAt} />}
          </div>
          {steps.length > 0 && (
            // reversed, so it starts, and stays, at its end: the newest step
            <div className="mt-2 flex max-h-[min(18rem,40dvh)] flex-col-reverse overflow-y-auto overscroll-contain">
              <ul className="ml-1 grid gap-1.5 border-0 border-l border-solid border-line pl-3">
                {steps.map((s) => <li key={s.seq} className={cx("wrap-anywhere", s.said ? "text-fg-2" : "text-muted")}>{s.text}</li>)}
              </ul>
            </div>
          )}
          {!bot.archived && (
            <button type="button" data-live-stop onClick={() => void engine.stopTurn(bot.id, threadId)}
              className="tap mt-2.5 w-full rounded-full border border-solid border-line-strong px-3.5 py-1 text-center font-semibold text-fg hover:bg-raised">Stop</button>
          )}
        </div>
      )}
    </div>
  );
}

/** ThreadMenu opens from the bot's name and the line under it, or, half, from the name alone. */
function ThreadMenu({ bot, threadId, half }: { bot: BotRosterRow; threadId: string; half: boolean }): ReactNode {
  const engine = useEngine();
  const [open, setOpen] = useState(false);
  const root = useRef<HTMLDivElement>(null);
  const button = useRef<HTMLButtonElement>(null);
  const threads = useApp((s) => s.threadLists[bot.id]) ?? [];
  const current = threads.find((t) => t.id === threadId);
  const ref = Engine.refOf(bot);
  // what the menu says changes when any of the bot's threads gets a message or a turn moves on
  const stamp = useApp((s) => {
    const t = s.threads[threadId];
    const b = t?.bot;
    return JSON.stringify([bot.label, bot.lastMessageAt, bot.goalStatus, b?.activeTurnId, b?.activeTurnStatus, b?.queuedTurns, b?.workingThreads, b?.goals?.map((g) => g.id + g.status), t?.turns.map((x) => x.status)]);
  });
  useEffect(() => {
    if (open) void engine.loadThreads(bot.id, threadId);
  }, [open, engine, bot.id, threadId, stamp]);
  useDismiss(open, () => setOpen(false), root, button);
  const close = (): void => setOpen(false);
  return (
    <div ref={root}>
      <button ref={button} type="button" aria-expanded={open} aria-label={`${bot.name}: threads`} onClick={() => { engine.haptics.play("tick"); setOpen(!open); }} className={cx("absolute rounded-lg", half ? "inset-x-0 -top-1 bottom-1/2 pointer-coarse:-top-1.5" : "inset-0")} />
      <div className="pointer-events-none relative flex max-w-full items-center gap-1.5">
        <h1 className="truncate text-[17px] font-semibold leading-tight">{bot.name}</h1>
        {current && !current.main && <span className="truncate text-[13px] text-muted">{threadName(current)}</span>}
        <span className={cx("inline-flex text-muted transition-transform", open && "rotate-180")}><Icon name="chevron" size={15} /></span>
      </div>
      {open && (
        <div className="absolute -left-1 max-md:-left-10 top-[calc(100%+6px)] z-20 max-h-[min(28rem,70dvh)] w-72 max-w-[calc(100vw-1.5rem)] overflow-y-auto rounded-2xl border border-solid border-line-strong bg-panel p-1.5 shadow-md" data-thread-menu>
          <div className="px-2.5 pb-1 pt-1.5 text-[11.5px] font-medium text-muted">Threads</div>
          {threads.map((t) => (
            <Link key={t.id} to={{ bot: ref, thread: t.main ? "" : t.id }} current={t.id === threadId} onGo={close} className={cx(POP_ITEM, t.id === threadId && "font-semibold")}>
              <span className="inline-flex text-muted"><Icon name="thread" size={16} /></span>
              <span className="min-w-0 flex-1">
                <span className="block truncate">{threadName(t)}</span>
                {t.goal && <span className="block truncate text-xs font-normal text-muted">{t.asks ? <span className="text-orange">Needs your answer: </span> : "Goal: "}{t.goal}</span>}
              </span>
              {t.status && <span className={cx("text-xs font-normal", t.status === "running" ? "text-green" : "text-muted")}>{t.status === "running" ? "Working" : "Queued"}</span>}
            </Link>
          ))}
          <LivingPages bot={bot} onGo={close} />
        </div>
      )}
    </div>
  );
}

function LivingPages({ bot, onGo }: { bot: BotRosterRow; onGo: () => void }): ReactNode {
  const { rows } = useQuery(livingPagesQuery(bot.id));
  if (!rows?.length) return null;
  return (
    <>
      <div className="mx-1 my-1 h-px bg-line" />
      <div className="px-2.5 pb-1 pt-1.5 text-[11.5px] font-medium text-muted">Living pages</div>
      {rows.map(([name]) => (
        <Link key={String(name)} to={{ bot: Engine.refOf(bot), page: String(name) }} onGo={onGo} className={POP_ITEM}>
          <span className="inline-flex text-muted"><Icon name="page" size={16} /></span><span className="truncate">{String(name)}</span>
        </Link>
      ))}
    </>
  );
}

/** GoalStrips are the chat's goals under its header. Of more than two the first shows, and a line that opens the rest. */
function GoalStrips({ bot, goals, threadId }: { bot: BotRosterRow; goals: BotStreamGoal[]; threadId: string }): ReactNode {
  const engine = useEngine();
  const [open, setOpen] = useState(false);
  const fold = goals.length > 2;
  const rest = goals.slice(1);
  const asking = rest.filter((g) => g.status === "needs_input").length;
  const more = asking ? `${asking} more ${asking === 1 ? "goal needs" : "goals need"} your answer` : `${rest.length} more goals`;
  const strip = (g: BotStreamGoal, lines: number): ReactNode => <GoalStrip key={g.id} bot={bot} goal={g} threadId={threadId} lines={lines} />;
  return (
    <div className="shrink-0" data-goal-strips>
      {goals[0] && strip(goals[0], goals.length > 1 ? 2 : 4)}
      {fold && (
        <button type="button" aria-expanded={open} onClick={() => { engine.haptics.play("tick"); setOpen(!open); }} data-more-goals
          className={cx("tap flex w-full items-center justify-center gap-1 border-0 border-b border-solid border-line px-4 py-1.5 text-[13px] font-semibold", asking ? "bg-orange-bg text-orange" : "bg-subtle text-fg-2")}>
          {more}<span className={cx("inline-flex transition-transform", open && "rotate-180")}><Icon name="chevron" size={15} /></span>
        </button>
      )}
      {fold ? open && <div className="goal-more overflow-y-auto overscroll-contain">{rest.map((g) => strip(g, 2))}</div> : rest.map((g) => strip(g, 1))}
    </div>
  );
}

/** Question is what a goal asks: its first lines, and all of it on a tap when there is more. */
function Question({ text, lines }: { text: string; lines: number }): ReactNode {
  const engine = useEngine();
  const ref = useRef<HTMLDivElement>(null);
  const [open, setOpen] = useState(false);
  const [cut, setCut] = useState(false);
  useEffect(() => setOpen(false), [text]);
  useLayoutEffect(() => {
    const el = ref.current;
    if (!el || open) return;
    const look = (): void => setCut(el.scrollHeight > el.clientHeight + 1);
    look();
    if (typeof ResizeObserver !== "function") return;
    const seen = new ResizeObserver(look);
    seen.observe(el);
    return () => seen.disconnect();
  }, [text, lines, open]);
  const words = "min-w-0 whitespace-pre-line text-[14.5px] font-medium leading-snug wrap-anywhere";
  const toggle = (label: string): ReactNode => (
    <span className="inline-flex shrink-0 items-center gap-0.5 text-[13px] font-semibold text-orange">{label}<span className={cx("inline-flex", open && "rotate-180")}><Icon name="chevron" size={14} /></span></span>
  );
  if (open) {
    return (
      <>
        <div data-question tabIndex={0} role="region" aria-label="The whole question" className={cx(words, "goal-question overflow-y-auto overscroll-contain")}>{text}</div>
        <button type="button" aria-expanded onClick={() => { engine.haptics.play("tick"); setOpen(false); }} className="tap flex w-full items-center justify-end">{toggle("Show less")}</button>
      </>
    );
  }
  return (
    <div className={cx("relative flex items-center gap-2.5", cut && "tap")}>
      <div ref={ref} data-question className={cx(words, "flex-1", { 1: "line-clamp-1", 2: "line-clamp-2", 4: "line-clamp-4" }[lines])}>{text}</div>
      {cut && (
        <>
          {toggle("Show all")}
          {/* the whole of the question opens it */}
          <button type="button" aria-expanded={false} aria-label="Show the whole question" onClick={() => { engine.haptics.play("tick"); setOpen(true); }} className="absolute inset-0" />
        </>
      )}
    </div>
  );
}

function GoalStrip({ bot, goal, threadId, lines }: { bot: BotRosterRow; goal: BotStreamGoal; threadId: string; lines: number }): ReactNode {
  const engine = useEngine();
  const goals = (): void => engine.router.go({ bot: Engine.refOf(bot), thread: threadId === bot.defaultThreadId ? "" : threadId, tab: "goals" });
  const elsewhere = goal.threadId !== threadId;
  const open = (): void => (elsewhere ? engine.router.go({ bot: Engine.refOf(bot), thread: goal.threadId === bot.defaultThreadId ? "" : goal.threadId }) : goals());
  const strip = "flex shrink-0 items-center gap-2.5 border-0 border-b border-solid border-line px-4 py-1.5";
  if (goal.status === "needs_input") {
    return (
      <div data-goal-strip={goal.id} className="border-0 border-b border-solid border-line bg-orange-bg px-4 pb-1 pt-0.5 md:pb-2 md:pt-1.5">
        {/* Answer is beside the title, so it stays in view however long the question is */}
        <div className="flex items-center gap-2.5">
          <button type="button" aria-label={`Goal: ${goal.title}. Open goals`} className="tap flex min-w-0 flex-1 items-center gap-2 text-left text-[12.5px]" onClick={goals}>
            <span className="size-2 shrink-0 rounded-full bg-orange" />
            <span className="shrink-0 font-semibold text-orange">{goalStatus(goal.status)}</span>
            <span className="truncate text-fg-2">{goal.title}</span>
          </button>
          {!bot.archived && <AnswerButton bot={bot} goal={goal} />}
        </div>
        <Question text={goal.question} lines={lines} />
      </div>
    );
  }
  return (
    <div data-goal-strip={goal.id} className={cx(strip, "bg-subtle")}>
      <button type="button" aria-label={`Goal: ${goal.title}. Open ${elsewhere ? "its thread" : "goals"}`} className="tap flex min-w-0 flex-1 items-center gap-2 text-[13px]" onClick={open}>
        <span className="breathe size-2 shrink-0 rounded-full bg-green" />
        <span className="shrink-0 font-semibold">{goalStatus(goal.status)}</span>
        <span className="truncate font-medium">{goal.title}</span>
        <span className="hidden truncate text-xs text-muted md:inline">{goalStats(goal)}</span>
      </button>
      <button type="button" className="tap shrink-0 rounded-full border border-solid border-line-strong bg-panel px-3 py-1 text-xs font-medium"
        onClick={() => { engine.haptics.play("tick"); void engine.goalAction(bot.id, goal.id, "pause"); }}>Pause</button>
    </div>
  );
}
