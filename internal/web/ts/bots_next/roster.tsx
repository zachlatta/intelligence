// The roster: every bot, live, in the order people expect of an inbox. The left column on a wide
// screen, the whole screen on a phone.

import { useEffect, useMemo, useState, type ReactNode } from "react";
import type { BotRosterRow } from "../api/types.gen";
import { matchesRosterFilter } from "../bots/logic";
import { Engine } from "./engine";
import { NeedsYou } from "./needsyou";
import { formatOfflineUpdated } from "./offline_cache";
import { AnswerButton, Avatar, cx, Icon, IconButton, Link, Time, useApp, useEngine } from "./ui";

/** preview is a row's second line, and how it reads. */
export function preview(b: BotRosterRow, offline = false): { text: string; tone: "live" | "ask" | "" } {
  if (!offline) {
    // a goal that runs meanwhile does not hide one that waits
    if (b.waiting) return { text: `${b.waitingGoals > 1 ? `${b.waitingGoals} questions · ` : ""}${b.waiting.question}`, tone: "ask" };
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

export function Roster({ shown }: { shown: boolean }): ReactNode {
  const engine = useEngine();
  const roster = useApp((s) => s.roster);
  const current = useApp((s) => s.route.bot);
  const offlineUpdated = useApp((s) => s.offlineUpdated);
  const offline = offlineUpdated !== "";
  const [query, setQuery] = useState("");
  useMinute();
  const { active, paused, archived } = useMemo(() => groups(roster, query), [roster, query]);
  const primary = active.find((b) => b.primary);
  const list = (bots: BotRosterRow[]): ReactNode => (
    <ul className="flex flex-col gap-0.5">
      {bots.map((b) => <RosterRow key={b.id} bot={b} hero={b === primary && !query} current={current !== "" && engine.botOf(current, roster)?.id === b.id} offline={offline} />)}
    </ul>
  );
  return (
    <aside aria-label="Bot roster" data-roster
      className={cx("absolute inset-0 z-10 flex flex-col border-0 border-solid border-line bg-bg pt-[calc(10px+env(safe-area-inset-top,0px))] md:static md:border-r md:bg-subtle md:w-[18.5rem] md:shrink-0", !shown && "max-md:invisible")}>
      <div className="flex shrink-0 items-center gap-2 px-3">
        <h1 className="sr-only">Bots</h1>
        <span className="size-9 shrink-0 pointer-coarse:size-11" />{/* the page switcher's place (bots_next.css) */}
        <label className="search-pill m-0 flex h-9 min-w-0 flex-1 items-center gap-2 rounded-full bg-raised px-3.5 font-normal text-muted pointer-coarse:h-11">
          <Icon name="search" size={16} />
          <input type="search" value={query} onChange={(e) => setQuery(e.target.value)} placeholder="Search" aria-label="Search bots" autoComplete="off"
            className="h-full min-w-0 flex-1 border-0 bg-transparent p-0 text-[14.5px] text-fg shadow-none" />
        </label>
        <IconButton icon="plus" label="New bot" disabled={offline} title={offline ? "Unavailable offline" : "New bot"} className="bg-raised" onClick={() => engine.router.go({ creating: true })} />
      </div>
      {offline && (
        <p data-offline-banner role="status" className="mx-3 mt-2 rounded-xl bg-raised px-3 py-1.5 text-center text-[12.5px] font-medium text-muted">
          {formatOfflineUpdated(offlineUpdated)}
        </p>
      )}
      <nav aria-label="Bots" className="min-h-0 flex-1 overflow-y-auto overscroll-contain px-2 pb-[calc(1.25rem+env(safe-area-inset-bottom,0px))] pt-2.5">
        {!query && <NeedsYou />}
        {primary && !query && (
          <div data-hero className="flex flex-col items-center pb-4 pt-4 md:hidden">
            <Link to={{ bot: primary.slug }} label={`${primary.name}, your primary bot. ${preview(primary, offline).text}${primary.unread ? `. ${primary.unread} unread` : ""}`}
              className="flex w-full min-w-0 flex-col items-center gap-1.5 px-4 text-fg">
              <Avatar bot={primary} size="lg" offline={offline} />
              <span className="text-[17px] font-semibold">{primary.name}</span>
              <span className="flex max-w-full items-center gap-2"><SecondLine bot={primary} offline={offline} /></span>
            </Link>
            {!offline && primary.waiting && <AnswerButton bot={primary} goal={primary.waiting} className="mt-2.5" />}
          </div>
        )}
        {list(active)}
        {!roster.length && <p className="px-3 py-6 text-center text-muted">No bots yet. Tap <strong>+</strong> to make one.</p>}
        {roster.length > 0 && query && !active.length && !paused.length && !archived.length && <p className="px-3 py-6 text-center text-muted">No bot matches.</p>}
        <Group name="Paused" bots={paused} open={query !== ""}>{list(paused)}</Group>
        <Group name="Archived" bots={archived} open={query !== ""}>{list(archived)}</Group>
      </nav>
    </aside>
  );
}

function Group({ name, bots, open, children }: { name: string; bots: BotRosterRow[]; open: boolean; children: ReactNode }): ReactNode {
  if (!bots.length) return null;
  return (
    <details className="group/fold mt-4" open={open || undefined}>
      <summary className="tap flex items-center gap-1 px-2.5 py-1 text-[12.5px] font-medium text-muted">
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
