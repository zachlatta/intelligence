// Channels: topics that the reader and their bots talk in (README, Bots: Channels). The channels, the
// topics and the open topic are side by side on a wide screen, and one after the other on a phone.

import { memo, useEffect, useLayoutEffect, useMemo, useRef, useState, type FormEvent, type ReactNode, type RefObject } from "react";
import type { BotRosterRow, CommsCheckedRef, CommsMessage, CommsOverview, CommsTopic } from "../api/types.gen";
import { ChannelsLive, FILTERS, inFilter, mentionAt, mentionPieces, topicsOf, type Filter } from "./channels_data";
import type { Engine } from "./engine";
import { Field } from "./forms";
import { patchHTML } from "./html";
import { McpApp } from "./message";
import { isOutlinerCard, OutlinerCard, OutlinerPlaces } from "./outliner_card";
import { parseRoute, type Route } from "./router";
import { useStore } from "./store";
import { Avatar, cx, Dialog, Icon, IconButton, Link, Time, useApp, useEngine } from "./ui";
import { touchOnly } from "./viewport";
import { Views } from "./views";

const EMOJI = ["✅", "👀", "👍", "❤️", "🎉", "❓"];
const NEAR_END = 80;
const lives = new WeakMap<Engine, ChannelsLive>(); // what was shown stays, for when the reader comes back

function liveOf(engine: Engine): ChannelsLive {
  let live = lives.get(engine);
  if (!live) lives.set(engine, live = new ChannelsLive(engine));
  return live;
}

const HEADER = "flex min-h-[52px] shrink-0 items-center gap-2 border-0 border-b border-solid border-line px-3 pt-[env(safe-area-inset-top,0px)]";
const PILL = "tap inline-flex shrink-0 items-center justify-center gap-1 rounded-full border border-solid px-3 py-1 text-[13px] font-medium";

export function Channels(): ReactNode {
  const engine = useEngine();
  const live = liveOf(engine);
  const { channel, topic } = useApp((s) => s.route);
  const overview = useStore(live.store, (s) => s.overview);
  const [adding, setAdding] = useState<"" | "channel" | "topic">("");
  useEffect(() => live.open(topic), [live, topic]);
  useEffect(() => {
    const awake = (): void => live.awake();
    document.addEventListener("visibilitychange", awake);
    window.addEventListener("online", awake);
    window.addEventListener("pageshow", awake);
    return () => {
      document.removeEventListener("visibilitychange", awake);
      window.removeEventListener("online", awake);
      window.removeEventListener("pageshow", awake);
      live.close();
    };
  }, [live]);
  return (
    <div data-channels className="absolute inset-0 flex bg-bg md:static md:min-w-0 md:flex-1">
      <Rail live={live} overview={overview} channel={channel} shown={!channel} add={() => setAdding("channel")} />
      <Topics live={live} overview={overview} channel={channel} topic={topic} add={() => setAdding("topic")} />
      <section aria-label="Topic" className={cx("relative min-w-0 flex-1 flex-col", topic ? "flex" : "hidden lg:flex")}>
        {topic ? <Thread key={topic} live={live} overview={overview} channel={channel} id={topic} />
          : <div className="flex flex-1 flex-col items-center justify-center gap-3 p-8 text-center text-muted">
              <p className="max-w-80">Pick a topic, or start one. Write <strong className="text-fg">@bot</strong> to ask a bot, <strong className="text-fg">@_bot</strong> to only let it know.</p>
              <button type="button" className="btn" onClick={() => setAdding("topic")}>New topic</button>
            </div>}
      </section>
      {adding === "channel" && <NewChannel live={live} onClose={() => setAdding("")} />}
      {adding === "topic" && overview && <NewTopic live={live} overview={overview} channel={channel} onClose={() => setAdding("")} />}
    </div>
  );
}

/** Switch is an on-off control that takes effect at once. */
function Switch({ on, label, name, disabled, change }: { on: boolean; label: ReactNode; name: string; disabled?: boolean; change: (on: boolean) => Promise<boolean> }): ReactNode {
  const engine = useEngine();
  const [busy, setBusy] = useState(false);
  return (
    <button type="button" role="switch" aria-checked={on} data-switch={name} disabled={disabled || busy}
      onClick={() => {
        engine.haptics.play("tick");
        setBusy(true);
        void change(!on).finally(() => setBusy(false));
      }}
      className="tap flex w-full min-w-0 items-center gap-2.5 text-left text-[13.5px] disabled:opacity-60">
      <span className="flex min-w-0 flex-1 items-center gap-2">{label}</span>
      <span aria-hidden="true" className={cx("inline-flex h-[22px] w-[38px] shrink-0 items-center rounded-full border border-solid border-line-strong p-0.5 transition-colors", on ? "justify-end bg-accent" : "bg-raised")}>
        <span className={cx("size-4 rounded-full", on ? "bg-on-accent" : "bg-muted")} />
      </span>
    </button>
  );
}

function Rail({ live, overview, channel, shown, add }: { live: ChannelsLive; overview: CommsOverview | null; channel: string; shown: boolean; add: () => void }): ReactNode {
  const engine = useEngine();
  const roster = useApp((s) => s.roster);
  const offline = useApp((s) => s.offline || s.offlineUpdated !== "");
  const bots = roster.filter((b) => !b.archived);
  const paused = overview?.paused ?? true;
  const open = overview?.channels.reduce((n, c) => n + c.openTopics, 0) ?? 0;
  const row = (to: Partial<Route>, name: string, count: number, waiting: number, current: boolean, key: string, about = "", className = ""): ReactNode => (
    <li key={key} className={className}>
      <Link to={to} current={current} label={`${name}, ${count} open${waiting ? `, ${waiting} waiting on you` : ""}`}
        className={cx("tap flex min-w-0 items-center gap-2 rounded-xl px-2.5 py-2 text-[14.5px] text-fg no-underline hover:text-fg", current ? "bg-raised font-semibold" : "hover:bg-raised/60")}>
        <span aria-hidden="true" className="text-muted">#</span>
        <span className="min-w-0 flex-1 truncate" title={about}>{name}</span>
        {waiting > 0 && <span className="shrink-0 rounded-full bg-orange-bg px-1.5 text-[11.5px] font-bold tabular-nums text-orange" title={`${waiting} waiting on you`} data-channel-waiting>{waiting}</span>}
        {count > 0 && <span className="shrink-0 text-[12.5px] tabular-nums text-muted" title={`${count} open`} data-channel-open>{count}</span>}
      </Link>
    </li>
  );
  return (
    <aside aria-label="Channels" data-rail
      className={cx("absolute inset-0 z-10 flex-col border-0 border-solid border-line bg-bg pt-[calc(10px+env(safe-area-inset-top,0px))] md:static md:flex md:w-[17rem] md:shrink-0 md:border-r md:bg-subtle", shown ? "flex" : "hidden")}>
      <div className="flex shrink-0 items-center gap-2 px-3">
        <span className="size-9 shrink-0 pointer-coarse:size-11" />{/* the page switcher's place (bots_next.css) */}
        <h1 className="min-w-0 flex-1 truncate text-[17px] font-semibold">Channels</h1>
        <button type="button" data-add-channel disabled={offline} onClick={add} className={cx(PILL, "border-line-strong hover:bg-raised disabled:opacity-50")}>+ Channel</button>
      </div>
      <Views className="mx-3 mt-2" />
      <div className="min-h-0 flex-1 overflow-y-auto overscroll-contain px-3 pb-[calc(1.25rem+env(safe-area-inset-bottom,0px))] pt-3">
        <div className="rounded-xl border border-solid border-line bg-panel px-3 py-2">
          <Switch name="pause" on={paused} disabled={!overview || offline} label={<span className="font-semibold">Pause bot wakes</span>} change={(on) => live.pause(on)} />
          <p data-pause-note className="mt-0.5 text-[12.5px] leading-snug text-muted">{paused ? "Bots can post, but their posts wake no other bot. Yours still do." : "A bot that another bot @mentions answers, within each topic's limit."}</p>
        </div>
        <ul className="mt-3 flex flex-col gap-0.5" aria-label="Channel list">
          {row({ channels: true }, "All topics", open, 0, !channel, "", "", "max-md:hidden")}
          {overview?.channels.map((c) => row({ channels: true, channel: c.slug }, c.name, c.openTopics, c.waitingTopics, c.slug === channel, c.slug, c.description))}
        </ul>
        {!overview && <p role="status" className="px-2.5 py-3 text-[13px] text-muted">{offline ? "Channels needs a connection." : "Loading…"}</p>}
        {overview && (
          <details className="group/fold mt-4" data-let-in>
            <summary className="tap flex items-center gap-1 px-1 py-1 text-[13px] font-medium text-muted" onClick={() => engine.haptics.play("tick")}>
              <span className="inline-flex -rotate-90 transition-transform group-open/fold:rotate-0"><Icon name="chevron" size={14} /></span>
              Bots let in ({bots.filter((b) => overview.enabled.includes(b.slug)).length} of {bots.length})
            </summary>
            <p className="px-1 pb-1.5 text-[12.5px] leading-snug text-muted">Topics can wake only these: no topic wakes the rest, not even you. A new bot is let in from the start.</p>
            <ul className="flex flex-col gap-1.5 px-1">
              {bots.map((b) => (
                <li key={b.id}><Switch name={b.slug} on={overview.enabled.includes(b.slug)} disabled={offline} change={(on) => live.letIn(b.id, on)}
                  label={<><Avatar bot={b} size="sm" offline /><span className="truncate">{b.name}</span></>} /></li>
              ))}
            </ul>
          </details>
        )}
      </div>
    </aside>
  );
}

function StatusPill({ status }: { status: string }): ReactNode {
  const [label, tone] = status === "waiting_owner" ? ["Needs you", "bg-orange-bg text-orange"] : status === "resolved" ? ["Resolved", "bg-green-bg text-green"] : ["Open", "bg-raised text-fg-2"];
  return <span data-status={status} className={cx("shrink-0 rounded-full px-2 py-0.5 text-[11.5px] font-semibold", tone)}>{label}</span>;
}

function botBySlug(roster: readonly BotRosterRow[], slug: string): BotRosterRow | undefined {
  return roster.find((b) => !b.archived && b.slug === slug) ?? roster.find((b) => b.slug === slug);
}

/** Faces are the bots of a topic, by slug. */
function Faces({ slugs }: { slugs: readonly string[] }): ReactNode {
  const roster = useApp((s) => s.roster);
  if (!slugs.length) return null;
  const names = slugs.map((s) => botBySlug(roster, s)?.name ?? s);
  return (
    <span className="flex shrink-0 items-center" title={names.join(", ")} data-faces={slugs.join(" ")}>
      <span className="sr-only">With {names.join(", ")}</span>
      {slugs.slice(0, 4).map((slug, i) => {
        const b = botBySlug(roster, slug);
        return <span key={slug} className={cx("inline-flex rounded-full ring-2 ring-bg", i > 0 && "-ml-1.5")}>{b ? <Avatar bot={b} size="sm" offline /> : <span className="inline-flex size-6 items-center justify-center rounded-full bg-raised text-xs">?</span>}</span>;
      })}
      {slugs.length > 4 && <span className="ml-1 text-[12px] text-muted">+{slugs.length - 4}</span>}
    </span>
  );
}

const turnsUsed = (t: CommsTopic): ReactNode => (
  <span data-turns className="shrink-0 tabular-nums" title={`Bots' posts have woken bots ${t.botTurnsUsed} times here; at ${t.maxBotTurns} they wake no more until you write, or your primary bot allows more`}>{t.botTurnsUsed}/{t.maxBotTurns}</span>
);

function Topics({ live, overview, channel, topic, add }: { live: ChannelsLive; overview: CommsOverview | null; channel: string; topic: string; add: () => void }): ReactNode {
  const engine = useEngine();
  const filter = useStore(live.store, (s) => s.filter);
  const roster = useApp((s) => s.roster);
  const all = overview?.topics ?? [];
  const list = useMemo(() => topicsOf(all, channel, filter), [all, channel, filter]);
  const here = overview?.channels.find((c) => c.slug === channel);
  const name = channel ? (here?.name ?? channel) : "All topics";
  const who = (t: CommsTopic): string => (t.lastSender === "owner" ? "You: " : t.lastSender && t.lastSender !== "system" ? `${botBySlug(roster, t.lastSender)?.name ?? t.lastSender}: ` : "");
  const count = (f: Filter): number => all.filter((t) => (!channel || t.channel === channel) && inFilter(t, f)).length;
  return (
    <section aria-label="Topics" data-topics
      className={cx("min-w-0 flex-col border-0 border-solid border-line max-md:absolute max-md:inset-0 max-md:bg-bg md:flex-1 lg:flex lg:w-[20rem] lg:flex-none lg:border-r", topic ? "hidden" : channel ? "flex" : "hidden md:flex")}>
      <header className={HEADER}>
        <IconButton icon="back" label="Back to Channels" className="-ml-1.5 md:hidden" onClick={() => engine.router.back({ channels: true })} />
        <div className="min-w-0 flex-1"><h2 className="truncate text-[16px] font-semibold leading-tight">{channel && <span className="text-muted"># </span>}{name}</h2>
          {here?.description && <p className="truncate text-[12.5px] text-muted">{here.description}</p>}</div>
        <button type="button" data-new-topic disabled={!overview} onClick={add} className={cx(PILL, "border-accent bg-accent text-on-accent disabled:opacity-50")}>New topic</button>
      </header>
      <div role="group" aria-label="Filter topics" className="flex shrink-0 gap-1.5 overflow-x-auto px-3 py-2">
        {FILTERS.map(([key, label]) => {
          const n = count(key);
          return (
            <button key={key} type="button" data-filter={key} aria-pressed={filter === key} onClick={() => { engine.haptics.play("tick"); live.store.set({ filter: key }); }}
              className={cx(PILL, filter === key ? "border-accent bg-raised" : "border-line-strong text-fg-2 hover:bg-raised")}>{label}{n > 0 && <span className={cx("tabular-nums", key === "waiting_owner" ? "text-orange" : "text-muted")}>{n}</span>}</button>
          );
        })}
      </div>
      <ul className="min-h-0 flex-1 overflow-y-auto overscroll-contain px-2 pb-[calc(1.25rem+env(safe-area-inset-bottom,0px))]" aria-label="Topic list">
        {list.map((t) => (
          <li key={t.id} data-topic={t.id}>
            <Link to={{ channels: true, channel: t.channel, topic: t.id }} current={t.id === topic}
              className={cx("flex min-w-0 flex-col gap-1 rounded-[14px] px-2.5 py-2.5 text-fg no-underline hover:text-fg", t.id === topic ? "bg-raised" : "hover:bg-raised/60")}>
              <span className="flex items-center gap-2">
                <span className={cx("min-w-0 flex-1 truncate text-[14.5px]", t.unread ? "font-bold" : "font-semibold")}>{t.title}</span>
                {t.unread > 0 && <span data-topic-unread aria-label={`${t.unread} unread`} className="inline-flex h-[18px] min-w-[18px] shrink-0 items-center justify-center rounded-full bg-accent px-1 text-[11px] font-bold tabular-nums text-on-accent">{t.unread}</span>}
                <Time inbox at={t.lastMessageAt} className="shrink-0 text-[12.5px] text-muted" />
              </span>
              <span className="truncate text-[13px] text-muted" data-topic-preview>{who(t)}{t.preview}</span>
              <span className="flex items-center gap-2 text-[12px] text-muted">
                <StatusPill status={t.status} />
                <Faces slugs={t.bots} />
                {t.working.length > 0 && <span className="truncate text-green">Working…</span>}
                <span className="ml-auto flex min-w-0 items-center gap-2">{!channel && <span className="truncate">#{t.channel}</span>}{turnsUsed(t)}</span>
              </span>
            </Link>
          </li>
        ))}
        {overview && !list.length && <li className="px-3 py-8 text-center text-[13.5px] text-muted">{filter === "resolved" ? "Nothing resolved yet." : filter === "waiting_owner" ? "No topic waits on you." : "No open topics. Start one."}</li>}
      </ul>
    </section>
  );
}

function Thread({ live, overview, channel, id }: { live: ChannelsLive; overview: CommsOverview | null; channel: string; id: string }): ReactNode {
  const engine = useEngine();
  const thread = useStore(live.store, (s) => s.threads[id]);
  const gone = useStore(live.store, (s) => s.gone === id);
  const [busy, setBusy] = useState(false);
  const scroller = useRef<HTMLDivElement>(null);
  useFollowEnd(scroller, thread?.messages.at(-1)?.id ?? 0);
  const t = thread?.topic;
  const back = (): void => engine.router.back({ channels: true, channel });
  const settle = (): void => {
    if (!t || busy) return;
    engine.haptics.play("tick");
    setBusy(true);
    void (t.status === "resolved" ? live.reopen(id) : live.resolve(id)).finally(() => setBusy(false));
  };
  return (
    <div data-thread={id} className="absolute inset-0 flex flex-col bg-bg">
      <header className={HEADER}>
        <IconButton icon="back" label="Back to topics" className="-ml-1.5 lg:hidden" onClick={back} />
        <div className="min-w-0 flex-1">
          <h2 className="truncate text-[16px] font-semibold leading-tight" title={t?.title}>{t?.title ?? "Topic"}</h2>
          {t && <p className="flex items-center gap-1.5 truncate text-[12.5px] text-muted"><span className="truncate">#{t.channel}</span>· {turnsUsed(t)} bot turns{t.ownerBot && <span className="truncate">· carried by @{t.ownerBot}</span>}</p>}
        </div>
        {t && <span className="max-md:hidden"><StatusPill status={t.status} /></span>}
        {t && <button type="button" data-resolve disabled={busy} onClick={settle}
          className={cx(PILL, "disabled:opacity-50", t.status === "resolved" ? "border-line-strong hover:bg-raised" : "border-green text-green hover:bg-green-bg")}>
          {t.status === "resolved" ? "Reopen" : <>Resolve <Icon name="check" size={14} /></>}</button>}
      </header>
      <div ref={scroller} data-thread-scroll className="min-h-0 flex-1 overflow-y-auto overflow-x-hidden overscroll-contain">
        <div className="mx-auto flex max-w-[46rem] flex-col gap-5 px-4 py-5 md:px-6">
          {!thread && <p role="status" className="py-8 text-center text-muted">{gone ? "This topic is not here, or cannot be reached now." : "Loading…"}</p>}
          {thread && thread.earlier > 0 && <p className="text-center text-[12.5px] text-muted">{thread.earlier} earlier {thread.earlier === 1 ? "message is" : "messages are"} not shown here.</p>}
          {thread && <OutlinerPlaces messages={thread.messages}>{thread.messages.map((m) => <Message key={m.id} m={m} live={live} topic={id} />)}</OutlinerPlaces>}
          {t && <AtWork t={t} />}
          {t?.status === "resolved" && <p data-decision className="rounded-xl bg-green-bg px-3.5 py-2 text-[13.5px] text-fg"><strong className="text-green">Resolved.</strong> {t.decision}</p>}
          {t?.status === "waiting_owner" && <Questions list={thread?.questions ?? []} />}
        </div>
      </div>
      {thread && <div className="shrink-0 px-3 pb-[calc(0.75rem+env(safe-area-inset-bottom,0px))] pt-1">
        <TopicBox key={id} id={id} enabled={overview?.enabled ?? []} label="Reply in the topic" placeholder={t?.status === "resolved" ? "Reply to reopen it…" : "Reply… @bot asks, @_bot tells"} send={(text) => live.reply(id, text)} />
      </div>}
    </div>
  );
}

/** Questions is what the topic waits on the reader for, each question whole with who asked, however long ago. */
function Questions({ list }: { list: readonly CommsMessage[] }): ReactNode {
  const roster = useApp((s) => s.roster);
  return (
    <section data-questions aria-label="Waits on you" className="flex flex-col gap-2.5 rounded-xl bg-orange-bg px-3.5 py-2.5 text-[13.5px]">
      <p role="status" className="text-orange">{list.length > 1 ? `${list.length} questions wait on you. Your reply answers them.` : "This waits on you. Reply, or resolve it."}</p>
      {list.map((m) => (
        <div key={m.id} data-question={m.id} className="min-w-0">
          <p className="flex items-center gap-2"><span className="truncate font-semibold">{m.sender === "bot" ? (botBySlug(roster, m.bot)?.name ?? m.bot) : "Channels"}</span><Time at={m.createdAt} className="shrink-0 text-xs text-muted" /></p>
          <TopicText html={m.html} names={[...m.mentions, ...m.silent, "owner"]} mine={false} />
        </div>
      ))}
    </section>
  );
}

/** useFollowEnd keeps the newest message in view, unless the reader has scrolled up. */
function useFollowEnd(scroller: RefObject<HTMLDivElement | null>, last: number): void {
  const near = useRef(true);
  useEffect(() => {
    const el = scroller.current;
    const inner = el?.firstElementChild;
    if (!el || !inner) return;
    const seen = (): void => { near.current = el.scrollHeight - el.scrollTop - el.clientHeight < NEAR_END; };
    el.addEventListener("scroll", seen, { passive: true });
    const grown = typeof ResizeObserver === "function" ? new ResizeObserver(() => { if (near.current) el.scrollTop = el.scrollHeight; }) : null;
    grown?.observe(inner);
    grown?.observe(el);
    return () => {
      el.removeEventListener("scroll", seen);
      grown?.disconnect();
    };
  }, [scroller]);
  useLayoutEffect(() => {
    if (near.current && scroller.current) scroller.current.scrollTop = scroller.current.scrollHeight;
  }, [scroller, last]);
}

function AtWork({ t }: { t: CommsTopic }): ReactNode {
  const roster = useApp((s) => s.roster);
  const names = (slugs: readonly string[]): string => slugs.map((s) => botBySlug(roster, s)?.name ?? s).join(", ");
  if (!t.working.length && !t.queued.length) return null;
  return (
    <p role="status" data-at-work className="flex flex-wrap items-center gap-x-3 text-[13px] text-muted">
      {t.working.length > 0 && <span className="flex items-center gap-1.5"><span className="breathe size-2 rounded-full bg-green" />{names(t.working)} {t.working.length === 1 ? "is" : "are"} working on it</span>}
      {t.queued.length > 0 && <span>{names(t.queued)} will answer once free</span>}
    </p>
  );
}

const Message = memo(function Message({ m, live, topic }: { m: CommsMessage; live: ChannelsLive; topic: string }): ReactNode {
  const roster = useApp((s) => s.roster);
  if (m.sender === "system") {
    return <p data-message={m.id} data-sender="system" className="mx-auto max-w-[34rem] text-center text-[13px] text-muted wrap-anywhere">{m.body} <Time at={m.createdAt} className="whitespace-nowrap text-xs" /></p>;
  }
  const mine = m.sender === "owner";
  const bot = mine ? undefined : botBySlug(roster, m.bot);
  return (
    <article data-message={m.id} data-sender={mine ? "owner" : m.bot} className="group/msg flex min-w-0 gap-3">
      <span className="shrink-0 pt-0.5 max-md:hidden" aria-hidden="true">{bot ? <Avatar bot={bot} size="sm" offline /> : <span className="inline-flex size-6 items-center justify-center rounded-full bg-raised text-[11px] font-semibold">{mine ? "Y" : "?"}</span>}</span>
      <div className="min-w-0 flex-1">
        <div className="mb-0.5 flex items-center gap-2">
          {bot && <span className="md:hidden"><Avatar bot={bot} size="sm" offline /></span>}
          <span className="truncate text-[14px] font-semibold">{mine ? "You" : (bot?.name ?? m.bot)}</span>
          {!mine && <span className="truncate text-[12.5px] text-muted">@{m.bot}</span>}
          <Time at={m.createdAt} className="shrink-0 text-xs text-muted" />
        </div>
        {m.proposed && <p data-proposed className="mb-1 text-[12.5px] text-muted wrap-anywhere">
          Written by {m.proposed.by || "an agent"}{m.proposed.claimed && " (as it calls itself)"}, approved by {m.proposed.approvedBy || "you"} · <a href={`/workflow-proposals/${encodeURIComponent(m.proposed.id)}`}>Proposal</a></p>}
        <TopicText html={m.html} names={[...m.mentions, ...m.silent, "owner"]} mine={mine} />
        {m.refs.length > 0 && <ul aria-label="What it rests on" className="mt-2 flex flex-col items-start gap-1.5">{m.refs.map((r, i) => <li key={i} className="max-w-full"><RefChip r={r} /></li>)}</ul>}
        {m.cards.map((c) => c.appUrl && (isOutlinerCard(c) ? <OutlinerCard key={c.id} card={c} /> : <McpApp key={c.id} card={c} saved={false} send={async (text) => { await live.reply(topic, text); }} />))}
        <Reactions m={m} live={live} />
      </div>
    </article>
  );
}, (a, b) => a.live === b.live && a.topic === b.topic && sameMessage(a.m, b.m));

/** A stream sends the topic whole each time; the links of its cards are fresh in each, and mean nothing new. */
function sameMessage(a: CommsMessage, b: CommsMessage): boolean {
  const bare = (m: CommsMessage): string => JSON.stringify({ ...m, cards: m.cards.map((c) => c.id) });
  return a === b || bare(a) === bare(b);
}

/** TopicText is a message, its mentions marked. */
function TopicText({ html, names, mine }: { html: string; names: string[]; mine: boolean }): ReactNode {
  const ref = useRef<HTMLDivElement>(null);
  const known = names.join(" ");
  useLayoutEffect(() => {
    if (!ref.current) return;
    for (const n of patchHTML(ref.current, html)) markMentions(n, known.split(" "));
  }, [html, known]);
  return <div ref={ref} className={cx("prose text-[15px]", mine && "on-raised w-fit max-w-full rounded-2xl bg-raised px-3.5 py-2")} />;
}

/** markMentions wraps the names in n that the server took for mentions, outside code and links. */
export function markMentions(n: Node, names: readonly string[]): void {
  const walk = document.createTreeWalker(n, 4 /* text */);
  const texts: Text[] = [];
  if (n.nodeType === 3) texts.push(n as Text);
  while (walk.nextNode()) texts.push(walk.currentNode as Text);
  for (const t of texts) {
    if (!t.data.includes("@") || t.parentElement?.closest("code, pre, a")) continue;
    const pieces = mentionPieces(t.data, names);
    if (!pieces.some((p) => p.kind)) continue;
    t.replaceWith(...pieces.map((p) => {
      if (!p.kind) return document.createTextNode(p.text);
      const el = document.createElement("span");
      el.className = p.kind === "wakes" ? "mention" : "mention-silent";
      if (p.kind === "tells") el.title = "Told, not woken";
      el.textContent = p.text;
      return el;
    }));
  }
}

const REF_KIND: Record<string, string> = { owner_message: "You wrote", run: "Run", proposal: "Proposal", page: "Page" };

/** RefChip is what a message says it rests on, as the server found it: your own words for a message of yours, never the bot's account of them. */
function RefChip({ r }: { r: CommsCheckedRef }): ReactNode {
  const kind = r.approved ? "You approved" : (REF_KIND[r.kind] ?? r.kind);
  if (!r.verified) {
    return <span data-ref="unverified" className="inline-flex max-w-full items-center gap-1.5 rounded-xl border border-dashed border-line-strong px-2.5 py-1 text-[12.5px] text-red" title="It is not there, or it is not what the message says it is">
      Not verified: {kind.toLowerCase()} <span className="truncate font-mono">{r.id || `${r.bot}/${r.path}`}</span></span>;
  }
  const body = <>
    <span className="flex min-w-0 items-center gap-1.5"><span className="inline-flex text-green" title="Checked by Intelligence"><Icon name="check" size={13} /></span><span className="shrink-0 font-semibold">{kind}</span><span className="truncate text-muted">{r.title}</span></span>
    {r.kind === "owner_message" && r.body && <span data-ref-body className="line-clamp-3 text-[13px] text-fg-2 wrap-anywhere">“{r.body}”</span>}
  </>;
  const look = "flex max-w-full flex-col justify-center gap-0.5 pointer-coarse:min-h-11 rounded-xl border border-solid border-line-strong px-2.5 py-1.5 text-[12.5px] text-fg no-underline hover:bg-raised hover:text-fg";
  if (r.link === "/bots" || r.link.startsWith("/bots/")) return <span data-ref="verified" className="block"><Link to={parseRoute(new URL(r.link, location.origin))} className={look}>{body}</Link></span>;
  return r.link ? <a data-ref="verified" href={r.link} className={look}>{body}</a> : <span data-ref="verified" className={look}>{body}</span>;
}

function Reactions({ m, live }: { m: CommsMessage; live: ChannelsLive }): ReactNode {
  const engine = useEngine();
  const roster = useApp((s) => s.roster);
  const [open, setOpen] = useState(false);
  const root = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (!open) return;
    const outside = (e: Event): void => { if (!root.current?.contains(e.target as Node)) setOpen(false); };
    const escape = (e: KeyboardEvent): void => { if (e.key === "Escape") setOpen(false); };
    document.addEventListener("pointerdown", outside);
    document.addEventListener("keydown", escape);
    return () => {
      document.removeEventListener("pointerdown", outside);
      document.removeEventListener("keydown", escape);
    };
  }, [open]);
  const react = (emoji: string, remove: boolean): void => {
    engine.haptics.play("tick");
    setOpen(false);
    void live.react(m.id, emoji, remove);
  };
  const chip = "tap inline-flex min-h-7 items-center gap-1 pointer-coarse:min-h-11 rounded-full border border-solid px-2 text-[13px] tabular-nums";
  return (
    <div ref={root} data-reactions className="mt-1.5 flex flex-wrap items-center gap-1.5">
      {m.reactions.map((r) => {
        const own = r.by.includes("owner");
        const who = r.by.map((s) => (s === "owner" ? "you" : botBySlug(roster, s)?.name ?? s)).join(", ");
        return <button key={r.emoji} type="button" data-reaction={r.emoji} aria-pressed={own} aria-label={`${r.emoji} ${r.by.length}, from ${who}`} title={who} onClick={() => react(r.emoji, own)}
          className={cx(chip, own ? "border-accent bg-raised" : "border-line-strong hover:bg-raised")}>{r.emoji} {r.by.length}</button>;
      })}
      {open ? EMOJI.map((e) => <button key={e} type="button" data-react={e} aria-label={`React ${e}`} onClick={() => react(e, false)} className={cx(chip, "min-w-9 justify-center border-line-strong bg-panel hover:bg-raised")}>{e}</button>)
        : <button type="button" data-add-reaction aria-label="React" title="React: wakes no bot" onClick={() => setOpen(true)} className={cx(chip, "border-line-strong text-muted hover:bg-raised hover:text-fg")}>☺+</button>}
    </div>
  );
}

const drafts = new Map<string, string>(); // unsent words, by topic ("" for a new one)

/** MentionBox is a text box that offers the bots' names once an @ is typed. */
function MentionBox({ enabled, box, onText, onSend, label, placeholder, start, rows = 1 }: { enabled: readonly string[]; box: RefObject<HTMLTextAreaElement | null>; onText: (text: string) => void; onSend: () => void; label: string; placeholder: string; start: string; rows?: number }): ReactNode {
  const roster = useApp((s) => s.roster);
  const [at, setAt] = useState<ReturnType<typeof mentionAt>>(null);
  const [picked, setPicked] = useState(0);
  const found = useMemo(() => {
    if (!at) return [];
    const list = roster.filter((b) => !b.archived && (b.slug.includes(at.typed) || b.name.toLowerCase().includes(at.typed)));
    return list.sort((a, b) => Number(enabled.includes(b.slug)) - Number(enabled.includes(a.slug))).slice(0, 6);
  }, [at, roster, enabled]);
  const look = (): void => {
    const el = box.current;
    if (!el) return;
    const next = el.selectionStart === el.selectionEnd ? mentionAt(el.value, el.selectionStart) : null;
    setAt((was) => (JSON.stringify(was) === JSON.stringify(next) ? was : next));
    setPicked(0);
  };
  const fit = (): void => {
    const el = box.current;
    if (!el) return;
    el.style.height = "auto";
    el.style.height = el.value ? `${Math.min(el.scrollHeight, 176)}px` : "";
  };
  useLayoutEffect(() => {
    const el = box.current;
    if (!el) return;
    if (start) el.value = start;
    fit();
    const input = (): void => { fit(); look(); onText(el.value); };
    el.addEventListener("input", input);
    return () => el.removeEventListener("input", input);
  }, []); // the browser owns the text, as in the chat's box
  const pick = (b: BotRosterRow): void => {
    const el = box.current;
    if (!el || !at) return;
    const to = el.selectionStart;
    const name = `@${at.silent ? "_" : ""}${b.slug} `;
    el.setRangeText(name, at.start, to, "end");
    el.dispatchEvent(new Event("input"));
    setAt(null);
    el.focus();
  };
  return (
    <div className="relative min-w-0 flex-1">
      {found.length > 0 && (
        <ul role="listbox" aria-label="Bots" data-mentions className="absolute bottom-[calc(100%+10px)] left-0 z-20 w-72 max-w-[calc(100vw-3rem)] rounded-2xl border border-solid border-line-strong bg-panel p-1.5 shadow-md">
          {found.map((b, i) => (
            <li key={b.id} role="option" aria-selected={i === picked} data-mention={b.slug} onPointerDown={(e) => { e.preventDefault(); pick(b); }}
              className={cx("tap flex cursor-pointer items-center gap-2 rounded-xl px-2.5 py-1.5 text-[14px]", i === picked && "bg-raised")}>
              <Avatar bot={b} size="sm" offline /><span className="min-w-0 flex-1 truncate">{b.name} <span className="text-muted">@{b.slug}</span></span>
              {!enabled.includes(b.slug) && <span className="shrink-0 text-xs text-muted">not let in</span>}
            </li>
          ))}
        </ul>
      )}
      <textarea ref={box} rows={rows} className="composer-text" aria-label={label} placeholder={placeholder} title="Enter sends · Shift+Enter adds a line"
        onClick={look} onKeyUp={(e) => { if (e.key.startsWith("Arrow") && !found.length) look(); }} onBlur={() => setAt(null)}
        onKeyDown={(e) => {
          const n = e.nativeEvent;
          if (n.isComposing || n.keyCode === 229) return;
          if (found.length) {
            const move = e.key === "ArrowDown" ? 1 : e.key === "ArrowUp" ? -1 : 0;
            const b = found[picked];
            if (move || e.key === "Escape" || ((e.key === "Enter" || e.key === "Tab") && b)) {
              e.preventDefault();
              e.stopPropagation();
              if (move) setPicked((picked + move + found.length) % found.length);
              else if (e.key === "Escape") setAt(null);
              else if (b) pick(b);
              return;
            }
          }
          if (e.key !== "Enter" || e.shiftKey || e.altKey || n.repeat || e.defaultPrevented || (!e.metaKey && !e.ctrlKey && touchOnly())) return;
          e.preventDefault(); // also keeps submitkeys.js from sending it again
          onSend();
        }} />
    </div>
  );
}

/** TopicBox is where a reply is written. What was not sent stays in it. */
function TopicBox({ id, enabled, label, placeholder, send }: { id: string; enabled: readonly string[]; label: string; placeholder: string; send: (text: string) => Promise<boolean> }): ReactNode {
  const box = useRef<HTMLTextAreaElement>(null);
  const [empty, setEmpty] = useState(!drafts.get(id)?.trim());
  const [busy, setBusy] = useState(false);
  const sending = useRef(false);
  const submit = (): void => {
    const el = box.current;
    const text = el?.value.trim() ?? "";
    if (!el || !text || sending.current) return;
    sending.current = true;
    setBusy(true);
    void send(text).then((ok) => {
      sending.current = false;
      setBusy(false);
      if (!ok || el.value.trim() !== text) return;
      el.value = "";
      el.dispatchEvent(new Event("input"));
    });
  };
  return (
    <form data-topic-box className="mx-auto max-w-[46rem]" onSubmit={(e) => { e.preventDefault(); submit(); }}>
      <div className="flex items-end gap-0.5 rounded-[26px] border border-solid border-line-strong bg-panel p-1 pl-3 shadow-md focus-within:border-muted">
        <MentionBox enabled={enabled} box={box} label={label} placeholder={placeholder} start={drafts.get(id) ?? ""} onSend={submit}
          onText={(text) => { drafts.set(id, text); setEmpty(!text.trim()); }} />
        <button type="submit" aria-label="Send" title="Send (Enter)" disabled={empty || busy} onPointerDown={(e) => e.preventDefault()}
          className="inline-flex size-[38px] shrink-0 items-center justify-center rounded-full bg-accent text-on-accent transition-opacity disabled:opacity-30 pointer-coarse:size-11"><Icon name="send" /></button>
      </div>
    </form>
  );
}

const SHEET = "m-auto max-h-[92dvh] w-[min(34rem,100vw)] overflow-y-auto rounded-2xl border border-solid border-line bg-panel text-fg shadow-md max-md:mb-0 max-md:w-full max-md:rounded-b-none";

/** Sheet is a form over the view: its title, fields and one button, busy while send runs. */
function Sheet({ title, action, onClose, send, children }: { title: string; action: string; onClose: () => void; send: (form: FormData) => Promise<unknown>; children: ReactNode }): ReactNode {
  const [busy, setBusy] = useState(false);
  const submit = (e: FormEvent<HTMLFormElement>): void => {
    e.preventDefault();
    if (busy) return;
    setBusy(true);
    void send(new FormData(e.currentTarget)).finally(() => setBusy(false));
  };
  return (
    <Dialog label={title} onClose={onClose} className={SHEET}>
      <form onSubmit={submit} className="flex flex-col gap-4 p-5 pb-[calc(1.25rem+env(safe-area-inset-bottom,0px))]">
        <div className="flex items-center justify-between"><h2 className="text-lg font-semibold">{title}</h2><IconButton icon="close" label="Close" onClick={onClose} /></div>
        {children}
        <div className="flex justify-end gap-2"><button type="button" className="btn" onClick={onClose}>Cancel</button><button type="submit" className="btn primary" disabled={busy}>{action}</button></div>
      </form>
    </Dialog>
  );
}

const field = (form: FormData, name: string): string => String(form.get(name) ?? "").trim();

function NewChannel({ live, onClose }: { live: ChannelsLive; onClose: () => void }): ReactNode {
  const engine = useEngine();
  return (
    <Sheet title="New channel" action="Create channel" onClose={onClose} send={async (form) => {
      const made = await live.addChannel(field(form, "name"), field(form, "description"));
      if (!made) return;
      onClose();
      engine.router.go({ channels: true, channel: made.slug });
    }}>
      <Field label="Name"><input name="name" required maxLength={48} placeholder="Garden" data-autofocus /></Field>
      <Field label="What it is for" hint="optional"><input name="description" maxLength={300} /></Field>
    </Sheet>
  );
}

function NewTopic({ live, overview, channel, onClose }: { live: ChannelsLive; overview: CommsOverview; channel: string; onClose: () => void }): ReactNode {
  const engine = useEngine();
  const box = useRef<HTMLTextAreaElement>(null);
  return (
    <Sheet title="New topic" action="Post" onClose={onClose} send={async (form) => {
      const text = box.current?.value.trim() ?? "";
      if (!text) {
        box.current?.focus();
        return;
      }
      const t = await live.start(field(form, "channel"), field(form, "title"), text);
      if (!t) return;
      drafts.delete("");
      onClose();
      engine.router.go({ channels: true, channel: t.channel, topic: t.id });
    }}>
      <Field label="Channel"><select name="channel" defaultValue={channel || overview.channels[0]?.slug}>{overview.channels.map((c) => <option key={c.slug} value={c.slug}>{c.name}</option>)}</select></Field>
      <Field label="Title"><input name="title" required maxLength={200} placeholder="What is to be worked out" data-autofocus /></Field>
      <div className="rounded-xl border border-solid border-line-strong px-2.5">
        <MentionBox enabled={overview.enabled} box={box} rows={3} label="First message" placeholder="@bot asks a bot, @_bot only tells it" start={drafts.get("") ?? ""}
          onText={(text) => drafts.set("", text)} onSend={() => box.current?.form?.requestSubmit()} />
      </div>
    </Sheet>
  );
}
