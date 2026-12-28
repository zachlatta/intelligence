// The roster: every bot, live, in the order people expect of an inbox. The left column on a wide
// screen, the whole screen on a phone.

import { useEffect, useLayoutEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { NetworkError, querySQLRows } from "../api/client";
import type { BotRosterRow } from "../api/types.gen";
import { matchesRosterFilter } from "../bots/logic";
import { Engine } from "./engine";
import { NeedsYou } from "./needsyou";
import { formatOfflineUpdated } from "./offline_cache";
import { hitSpeaker, messageSearchQuery, MIN_MESSAGE_QUERY, parseSearchRow, snippetSegments, type MessageHit } from "./search";
import { AnswerButton, Avatar, cx, Icon, IconButton, Link, Time, useApp, useEngine } from "./ui";
import { StillOpen } from "./still_open";
import { Views } from "./views";

const SEARCH_DEBOUNCE_MS = 60;
/** A search whose connection was lost is asked for once more after this: a phone that changes networks drops it. */
const SEARCH_AGAIN_MS = 500;
const SEARCH_PAGE_SIZE = 50;
const SEARCH_QUERY_KEY = "bots-next:search-query";
const SEARCH_SCROLL_KEY = "bots-next:search-scroll";

function readSession(key: string): string {
  try {
    return sessionStorage.getItem(key) ?? "";
  } catch {
    return "";
  }
}

function writeSession(key: string, value: string): void {
  try {
    if (value) sessionStorage.setItem(key, value);
    else sessionStorage.removeItem(key);
  } catch {
    // ignore storage errors
  }
}

/** preview is a row's second line, and how it reads. */
export function preview(b: BotRosterRow, offline = false): { text: string; tone: "live" | "ask" | "" } {
  if (!offline) {
    // a goal that runs meanwhile does not hide one that waits
    if (b.waiting) return { text: `${b.waitingGoals > 1 ? `${b.waitingGoals} questions · ` : ""}${b.waiting.question}`, tone: "ask" };
    if (b.runningGoals?.length) return { text: `${b.runningGoals.length} goals: ${b.runningGoals.join(" · ")}`, tone: "live" };
    if (b.goalTitle && (b.label === "Running" || b.goalStatus === "active" || b.goalStatus === "auditing")) return { text: `Goal: ${b.goalTitle}`, tone: "live" };
    if (b.label === "Running") return { text: "Working…", tone: "live" };
  }
  if (b.preview) return { text: (b.fromOwner ? "You: " : b.lastMessageRole === "user" ? `${b.sender}: ` : "") + b.preview, tone: "" };
  return { text: b.role || "No messages yet", tone: "" };
}

/** groups splits the roster, which the server ordered, as its sections. */
export function groups(roster: BotRosterRow[], query: string): { active: BotRosterRow[]; paused: BotRosterRow[]; archived: BotRosterRow[] } {
  const found = roster.filter((b) => matchesRosterFilter(`${b.name} ${b.slug} ${b.role}`, query));
  return {
    active: found.filter((b) => !b.archived && b.status !== "paused"),
    paused: found.filter((b) => !b.archived && b.status === "paused"),
    archived: found.filter((b) => b.archived),
  };
}

export function Roster({ shown, hidden = false }: { shown: boolean; hidden?: boolean }): ReactNode {
  const engine = useEngine();
  const roster = useApp((s) => s.roster);
  const current = useApp((s) => s.route.bot);
  const onlyNeeds = useApp((s) => s.route.needs);
  const offlineUpdated = useApp((s) => s.offlineUpdated);
  const netOffline = useApp((s) => s.offline);
  const browserOnline = useOnline();
  const offline = offlineUpdated !== "";
  const noConnection = offline || netOffline || !browserOnline;
  const [query, setQuery] = useState(() => readSession(SEARCH_QUERY_KEY));
  const trimmed = query.trim();
  const { hits, hasMore, searching, loadingMore, searchedQuery, error: searchError, loadMore } = useMessageSearch(trimmed, noConnection);
  const navRef = useRef<HTMLElement>(null);
  const savedScroll = useRef(Number(readSession(SEARCH_SCROLL_KEY)) || 0);
  useMinute();
  useEffect(() => {
    writeSession(SEARCH_QUERY_KEY, query);
    if (!query) {
      savedScroll.current = 0;
      writeSession(SEARCH_SCROLL_KEY, "");
    }
  }, [query]);
  useLayoutEffect(() => {
    if (!shown || !navRef.current || !trimmed || savedScroll.current <= 0) return;
    navRef.current.scrollTop = savedScroll.current;
  }, [shown, trimmed, hits.length]);
  const { active, paused, archived } = useMemo(() => groups(roster, query), [roster, query]);
  const hasBots = active.length > 0 || paused.length > 0 || archived.length > 0;
  const primary = active.find((b) => b.primary);
  const list = (bots: BotRosterRow[]): ReactNode => (
    <ul className="flex flex-col gap-0.5">
      {bots.map((b) => <RosterRow key={b.id} bot={b} hero={b === primary && !trimmed} current={current !== "" && engine.botOf(current, roster)?.id === b.id} offline={offline} />)}
    </ul>
  );
  return (
    <aside aria-label="Bot roster" data-roster hidden={hidden}
      className={cx("absolute inset-0 z-10 flex flex-col border-0 border-solid border-line bg-bg pt-[calc(10px+env(safe-area-inset-top,0px))] md:static md:border-r md:bg-subtle md:w-[18.5rem] md:shrink-0", !shown && "max-md:invisible")}>
      <div className="flex shrink-0 items-center gap-2 px-3">
        <h1 className="sr-only">Bots</h1>
        <span className="size-9 shrink-0 pointer-coarse:size-11" />{/* the page switcher's place (bots_next.css) */}
        <label className="search-pill m-0 flex h-9 min-w-0 flex-1 items-center gap-2 rounded-full bg-raised px-3.5 font-normal text-muted pointer-coarse:h-11">
          <Icon name="search" size={16} />
          <input type="search" value={query} onChange={(e) => {
            savedScroll.current = 0;
            writeSession(SEARCH_SCROLL_KEY, "");
            if (navRef.current) navRef.current.scrollTop = 0;
            setQuery(e.target.value);
          }} placeholder="Search" aria-label="Search bots" autoComplete="off"
            className="h-full min-w-0 flex-1 border-0 bg-transparent p-0 text-[14.5px] text-fg shadow-none" />
        </label>
        <IconButton icon="person" label="About you" disabled={offline} title={offline ? "Unavailable offline" : "About you: what your bots know about you"} className="bg-raised" onClick={() => engine.router.go({ about: true })} />
        <IconButton icon="plus" label="New bot" disabled={offline} title={offline ? "Unavailable offline" : "New bot"} className="bg-raised" onClick={() => engine.router.go({ creating: true })} />
      </div>
      <Views className="mx-3 mt-2 max-md:mt-1.5" />
      {offline && (
        <p data-offline-banner role="status" className="mx-3 mt-2 rounded-xl bg-raised px-3 py-1.5 text-center text-[12.5px] font-medium text-muted">
          {formatOfflineUpdated(offlineUpdated)}
        </p>
      )}
      <nav ref={navRef} aria-label="Bots" onScroll={(e) => {
        if (!trimmed) return;
        const top = Math.round(e.currentTarget.scrollTop);
        savedScroll.current = top;
        writeSession(SEARCH_SCROLL_KEY, top > 0 ? String(top) : "");
      }} className="min-h-0 flex-1 overflow-y-auto overscroll-contain px-2 pb-[calc(1.25rem+env(safe-area-inset-bottom,0px))] pt-2.5 max-md:pt-1.5">
        {!trimmed && <NeedsYou />}
        {(!onlyNeeds || trimmed) && <>
        {primary && !trimmed && (
          <div data-hero className="flex flex-col items-center pb-1.5 pt-2 md:hidden">
            <Link to={{ bot: primary.slug }} label={`${primary.name}, your primary bot. ${preview(primary, offline).text}${primary.unread ? `. ${primary.unread} unread` : ""}`}
              className="flex w-full min-w-0 flex-col items-center gap-1 px-4 text-fg">
              <Avatar bot={primary} size="lg" offline={offline} />
              <span className="text-[17px] font-semibold">{primary.name}</span>
              <span className="flex max-w-full items-center gap-2"><SecondLine bot={primary} offline={offline} /></span>
            </Link>
            {!offline && primary.waiting && <AnswerButton bot={primary} goal={primary.waiting} className="mt-1.5" />}
          </div>
        )}
        {trimmed && hasBots && <div className="px-2.5 pb-1 pt-0.5 text-[12px] font-semibold text-muted">Bots</div>}
        {list(active)}
        {!roster.length && !trimmed && <p className="px-3 py-6 text-center text-muted">No bots yet. Tap <strong>+</strong> to make one.</p>}
        {!trimmed && !noConnection && !hidden && hasBots && <StillOpen />}
        <Group name="Paused" bots={paused} open={trimmed !== ""}>{list(paused)}</Group>
        <Group name="Archived" bots={archived} open={trimmed !== ""}>{list(archived)}</Group>
        {trimmed && (
          <MessageResults query={trimmed} searchedQuery={searchedQuery} hits={hits} hasMore={hasMore} searching={searching} loadingMore={loadingMore} error={searchError} hasBots={hasBots} offline={noConnection} loadMore={loadMore} />
        )}
        </>}
      </nav>
    </aside>
  );
}

/** useMessageSearch queries search_bot_messages() asynchronously without blocking typing; stale answers are dropped. */
function useMessageSearch(query: string, offline: boolean): { hits: MessageHit[]; hasMore: boolean; searching: boolean; loadingMore: boolean; searchedQuery: string; error: string; loadMore: () => void } {
  const [hits, setHits] = useState<MessageHit[]>([]);
  const [hasMore, setHasMore] = useState(false);
  const [searching, setSearching] = useState(false);
  const [loadingMore, setLoadingMore] = useState(false);
  const [searchedQuery, setSearchedQuery] = useState("");
  const [error, setError] = useState("");
  const seqRef = useRef(0);
  const moreCtrl = useRef<AbortController | null>(null);

  useEffect(() => {
    const seq = ++seqRef.current;
    moreCtrl.current?.abort();
    moreCtrl.current = null;
    setLoadingMore(false);
    if (query.length < MIN_MESSAGE_QUERY || offline) {
      setHits([]);
      setHasMore(false);
      setSearching(false);
      setSearchedQuery("");
      setError("");
      return;
    }
    const ctrl = new AbortController();
    setSearching(true);
    setError("");
    const ask = (again: boolean): void => {
      const sql = messageSearchQuery(query, SEARCH_PAGE_SIZE + 1, 0);
      if (!sql) return;
      querySQLRows(sql, { redirectOnUnauthorized: true, signal: ctrl.signal }).then(
        (rows) => {
          if (seq !== seqRef.current) return;
          const parsed = rows.map(parseSearchRow);
          setHasMore(parsed.length > SEARCH_PAGE_SIZE);
          setHits(parsed.slice(0, SEARCH_PAGE_SIZE));
          setSearchedQuery(query);
          setSearching(false);
        },
        (err) => {
          if (seq !== seqRef.current || ctrl.signal.aborted) return;
          if (again && err instanceof NetworkError) {
            timer = setTimeout(() => ask(false), SEARCH_AGAIN_MS);
            return;
          }
          setHits([]);
          setHasMore(false);
          setSearchedQuery(query);
          setSearching(false);
          setError("Search did not work. Try again.");
        },
      );
    };
    let timer = setTimeout(() => ask(true), SEARCH_DEBOUNCE_MS);
    return () => {
      clearTimeout(timer);
      ctrl.abort();
    };
  }, [query, offline]);

  const loadMore = (): void => {
    if (offline || searching || loadingMore || !hasMore || query.length < MIN_MESSAGE_QUERY) return;
    const seq = seqRef.current;
    const offset = hits.length;
    const sql = messageSearchQuery(query, SEARCH_PAGE_SIZE + 1, offset);
    if (!sql) return;
    const ctrl = new AbortController();
    moreCtrl.current?.abort();
    moreCtrl.current = ctrl;
    setLoadingMore(true);
    querySQLRows(sql, { redirectOnUnauthorized: true, signal: ctrl.signal }).then(
      (rows) => {
        if (seq !== seqRef.current) return;
        const parsed = rows.map(parseSearchRow);
        setHasMore(parsed.length > SEARCH_PAGE_SIZE);
        setHits((prev) => {
          const seen = new Set(prev.map((x) => x.id));
          return [...prev, ...parsed.slice(0, SEARCH_PAGE_SIZE).filter((x) => !seen.has(x.id))];
        });
        setLoadingMore(false);
      },
      () => {
        if (seq !== seqRef.current || ctrl.signal.aborted) return;
        setLoadingMore(false);
        setError("Search did not work. Try again.");
      },
    );
  };

  return { hits, hasMore, searching, loadingMore, searchedQuery, error, loadMore };
}

function MessageResults(props: { query: string; searchedQuery: string; hits: MessageHit[]; hasMore: boolean; searching: boolean; loadingMore: boolean; error: string; hasBots: boolean; offline: boolean; loadMore: () => void }): ReactNode {
  const { query, searchedQuery, hits, hasMore, searching, loadingMore, error, hasBots, offline, loadMore } = props;
  const engine = useEngine();
  const route = useApp((s) => s.route);
  if (offline) {
    return (
      <section aria-label="Matching messages" data-search-messages className={cx(hasBots && "mt-4")}>
        <div className="px-2.5 pb-1 pt-0.5 text-[12px] font-semibold text-muted">Messages</div>
        <p role="status" className="px-2.5 py-2 text-[13px] text-muted">Message search needs a connection.</p>
      </section>
    );
  }
  if (query.length < MIN_MESSAGE_QUERY) {
    return hasBots ? null : <p className="px-3 py-6 text-center text-muted">Type at least {MIN_MESSAGE_QUERY} characters to search messages.</p>;
  }
  const showEmpty = !searching && searchedQuery === query && !hasBots && hits.length === 0 && !error;
  if (showEmpty) return <p className="px-3 py-6 text-center text-muted">No matches.</p>;
  if (!searching && hits.length === 0 && !error) return null;
  const highlightFor = searchedQuery || query;
  return (
    <section aria-label="Matching messages" data-search-messages className={cx(hasBots && "mt-4")}>
      <div className="flex items-center justify-between px-2.5 pb-1 pt-0.5 text-[12px] font-semibold text-muted">
        <span>Messages</span>
        {searching && <span className="font-normal">Searching…</span>}
      </div>
      {error && <p role="alert" className="px-2.5 py-2 text-[13px] text-red">{error}</p>}
      {hits.length > 0 && (
        <ul className="flex flex-col gap-0.5">
          {hits.map((h) => {
            const botRef = h.archived ? h.botId : h.botSlug;
            const threadRef = h.isDefaultThread ? "" : h.threadId;
            const to = { bot: botRef, thread: threadRef, message: h.id, find: highlightFor };
            const parts = snippetSegments(h.snippet, highlightFor);
            const speaker = hitSpeaker(h);
            return (
              <li key={h.id} data-search-message={h.id} data-between-bots={h.betweenBots || undefined}>
                <Link to={to} onGo={() => {
                  if (route.bot === botRef && route.thread === threadRef && route.message === h.id) {
                    engine.jumpToMessage(h.botId, h.threadId, h.id);
                  }
                }} className="search-hit flex min-w-0 flex-col gap-0.5 rounded-[14px] px-2.5 py-2 text-fg hover:bg-raised/60">
                  <span className="flex items-center gap-1.5">
                    <span className="min-w-0 flex-1 truncate text-[14.5px] font-semibold">{h.botName}</span>
                    {h.archived && <span className="shrink-0 rounded-full bg-raised px-1.5 py-0.5 text-[11px] font-medium text-muted">Archived</span>}
                    <Time inbox at={h.createdAt} className="shrink-0 text-[12px] text-muted" />
                  </span>
                  <span className="line-clamp-2 text-[13.5px] leading-snug text-fg-2 wrap-anywhere">
                    <span className="font-medium text-fg">{speaker}: </span>
                    {parts.map((p, i) => (p.hit ? <mark key={i}>{p.text}</mark> : p.text))}
                  </span>
                </Link>
              </li>
            );
          })}
        </ul>
      )}
      {hasMore && (
        <div className="mt-2 flex justify-center px-2.5">
          <button type="button" data-search-more disabled={loadingMore} onClick={loadMore}
            className="tap rounded-full border border-solid border-line-strong px-3.5 py-1.5 text-[13px] font-medium text-fg hover:bg-raised disabled:opacity-60">
            {loadingMore ? "Loading more…" : "Show more messages"}
          </button>
        </div>
      )}
    </section>
  );
}

function Group({ name, bots, open, children }: { name: string; bots: BotRosterRow[]; open: boolean; children: ReactNode }): ReactNode {
  const engine = useEngine();
  if (!bots.length) return null;
  return (
    <details className="group/fold mt-4" open={open || undefined}>
      <summary className="tap flex items-center gap-1 px-2.5 py-1 text-[12.5px] font-medium text-muted" onClick={() => engine.haptics.play("tick")}>
        <span className="inline-flex -rotate-90 transition-transform group-open/fold:rotate-0"><Icon name="chevron" size={14} /></span>{name} ({bots.length})
      </summary>
      {children}
    </details>
  );
}

/** SecondLine is what a bot's row says under its name: what it asks, does or last heard, and how much is unread. */
function SecondLine({ bot, offline = false }: { bot: BotRosterRow; offline?: boolean }): ReactNode {
  const line = preview(bot, offline);
  const unread = bot.archived || offline ? 0 : bot.unread;
  return (
    <>
      <span data-preview className={cx("min-w-0 flex-1 text-[13.5px]", line.tone === "ask" ? "line-clamp-3 wrap-anywhere" : "truncate",
        line.tone === "live" ? "text-green" : line.tone === "ask" ? "font-semibold text-orange" : unread ? "text-fg-2" : "text-muted")}>{line.text}</span>
      {unread > 0 && <span data-unread aria-label={`${unread} unread ${unread === 1 ? "message" : "messages"}`} className="inline-flex h-5 min-w-5 shrink-0 items-center justify-center rounded-full bg-accent px-1.5 text-[11.5px] font-bold tabular-nums text-on-accent">{unread}</span>}
    </>
  );
}

function RosterRow({ bot, current, hero, offline }: { bot: BotRosterRow; current: boolean; hero: boolean; offline: boolean }): ReactNode {
  const unread = bot.archived || offline ? 0 : bot.unread;
  const asks = bot.archived || offline ? null : bot.waiting;
  return (
    <li data-bot={bot.slug} className={cx("flex items-center rounded-[14px]", asks !== null && "md:flex-col md:items-stretch", current ? "bg-raised" : "hover:bg-raised/60", hero && "max-md:hidden")}>
      <Link to={{ bot: Engine.refOf(bot) }} current={current} className="flex min-w-0 flex-1 items-center gap-3 rounded-[14px] px-2.5 py-2.5 text-fg hover:text-fg">
        <Avatar bot={bot} offline={offline} />
        <span className="flex min-w-0 flex-1 flex-col gap-0.5">
          <span className="flex items-center gap-2">
            <span className="min-w-0 flex-1 truncate text-[15.5px] font-semibold">{bot.name}</span>
            {bot.lastMessageAt && <Time inbox at={bot.lastMessageAt} className={cx("shrink-0 text-[12.5px]", unread ? "text-fg" : "text-muted")} />}
          </span>
          <span className="flex items-center gap-2"><SecondLine bot={bot} offline={offline} /></span>
        </span>
      </Link>
      {asks && <AnswerButton bot={bot} goal={asks} className="mr-2.5 md:mb-2.5 md:ml-16 md:self-start" />}
    </li>
  );
}

/** useOnline follows navigator.onLine so offline search responds immediately when signal drops. */
function useOnline(): boolean {
  const [online, setOnline] = useState(() => (typeof navigator === "undefined" ? true : navigator.onLine));
  useEffect(() => {
    const up = (): void => setOnline(true);
    const down = (): void => setOnline(false);
    window.addEventListener("online", up);
    window.addEventListener("offline", down);
    return () => {
      window.removeEventListener("online", up);
      window.removeEventListener("offline", down);
    };
  }, []);
  return online;
}

/** useMinute renders again each minute, so "2m" does not stay "2m". */
function useMinute(): void {
  const [, tick] = useState(0);
  useEffect(() => {
    const t = setInterval(() => tick((n) => n + 1), 60_000);
    return () => clearInterval(t);
  }, []);
}

/** Welcome fills a wide screen until a bot is picked. */
export function Welcome(): ReactNode {
  const engine = useEngine();
  const first = useApp((s) => s.roster.find((b) => !b.archived && b.status !== "paused"));
  const version = engine.boot.version;
  const pill = "tap inline-flex h-[38px] items-center rounded-full border border-solid px-4 text-[14px] font-medium";
  return (
    <section aria-label="Bots overview" className="absolute inset-0 flex flex-col items-center justify-center overflow-y-auto bg-bg p-8 text-center max-md:hidden">
      {first && <Avatar bot={first} size="lg" />}
      <h2 className="mb-1.5 mt-3.5 text-xl font-semibold">{!first ? "Make your first bot" : first.primary ? `${first.name} is ready` : "Pick a bot to chat"}</h2>
      <p className="mb-5 max-w-96 text-[14.5px] text-muted">{first ? "Each bot keeps its own memory, living pages and routines. Open one from the list, or make a new teammate."
        : "A bot is a teammate with its own memory, living pages and routines. Describe it in a sentence."}</p>
      <div className="flex flex-wrap justify-center gap-2">
        {first && <Link to={{ bot: first.slug }} className={cx(pill, "border-accent bg-accent text-on-accent hover:text-on-accent")}>Open {first.name}</Link>}
        <button type="button" className={cx(pill, "border-line-strong hover:bg-raised")} onClick={() => engine.router.go({ creating: true })}>New bot</button>
      </div>
      <p className="mt-9 text-[11.5px] text-faint" title={version}>version {version.slice(0, 7)}</p>
    </section>
  );
}
