// The Needs you list, at the top of the roster: one row for each thing that waits on the reader, with
// what settles it. A row that cannot show all it asks opens in place first ("preview"), and what needs
// a closer look (needs_you.action "review") only opens its page.

import { useEffect, useLayoutEffect, useMemo, useRef, useState, type MouseEvent, type ReactNode } from "react";
import { querySQLRows } from "../api/client";
import { botSummaries, botWords, longChange, NO_REASON, type LongChange } from "../lib/botchange";
import type { BotRosterRow, NeedsYouBotChange, NeedsYouBotMember, NeedsYouBotUpdate } from "../api/types.gen";
import { Engine } from "./engine";
import { useShownCards, WeeklyClosures } from "./history";
import { BotMascot } from "./mascot";
import { lookOf } from "./mascot_shapes";
import { cardURL, foldNeeds, needLists, NEEDS_SHOWN, previewOf, previewQuery, waited, type Need, type Preview } from "./needs";
import { parseRoute } from "./router";
import { AnswerButton, cx, Icon, Link, Time, useApp, useEngine } from "./ui";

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

interface BotGroupOutcomeItem {
  member: NeedsYouBotMember;
  status: "approved" | "rejected" | "left_out" | "failed" | "undone";
  message?: string;
}

interface BotGroupOutcomeCard {
  id: string;
  action: "approve" | "reject";
  askerLabel: string;
  changes: NeedsYouBotChange[];
  items: BotGroupOutcomeItem[];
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
  const [outcomes, setOutcomes] = useState<BotGroupOutcomeCard[]>([]);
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
  const section = useRef<HTMLElement>(null);
  const shown = [...fold.shown, ...(olderOpen ? fold.older : [])]
    .map((n) => [n.kind, n.id, n.exposureRevision ?? n.revision].join(":")).join(" ");
  useShownCards(section, !offlineSnapshot, shown);
  const weekly = alone && !offlineSnapshot ? <WeeklyClosures rows={shown} /> : null;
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
  const recordOutcome = (card: BotGroupOutcomeCard): void => {
    setOutcomes((prev) => [card, ...prev.filter((c) => c.id !== card.id)]);
  };
  const updateOutcomeStatus = (cardId: string, proposalId: string, status: BotGroupOutcomeItem["status"]): void => {
    setOutcomes((prev) => prev.map((c) => c.id !== cardId ? c : {
      ...c,
      items: c.items.map((it) => it.member.proposalId === proposalId ? { ...it, status } : it),
    }));
  };
  const dismissOutcome = (cardId: string): void => {
    setOutcomes((prev) => prev.filter((c) => c.id !== cardId));
  };
  const rows = (list: Need[]): ReactNode => (
    <ul className="flex flex-col gap-1.5">
      {list.map((n) => n.kind === "proposal" && n.operation === "bot_update" && n.botUpdate
        ? <BotUpdateNeedRow key={n.key} need={n} update={n.botUpdate} now={now} steady={steady} use={use(n)} onOutcome={recordOutcome} />
        : <NeedRow key={n.key} need={n} now={now} bot={roster.find((b) => b.id === n.botId)} steady={steady} use={use(n)} />)}
    </ul>
  );
  const count = lists.recent.length;
  const olderCount = lists.olderCount - (lists.older.length - fold.older.length);
  if (!count && !lists.olderCount && outcomes.length === 0) {
    if (offlineSnapshot) return null;
    return <>{weekly}<p data-needs data-needs-none role="status" className="px-2.5 pb-2 text-[13px] text-muted">Nothing needs you</p></>;
  }
  return (
    <section ref={section} data-needs aria-label="Needs you" className="pb-1">
      {weekly}
      <h2 className={cx("flex items-center gap-2 px-2.5 pb-1 text-[13px] font-semibold text-muted", count > 0 && "max-md:sr-only")}>{/* on a phone the switch above says it */}
        {count ? <>Needs you <span data-needs-count className="tabular-nums text-orange">{count}</span></> : "Nothing new needs you"}
      </h2>
      {outcomes.length > 0 && (
        <ul className="mb-1.5 flex flex-col gap-1.5">
          {outcomes.map((o) => (
            <BotGroupOutcomeView key={o.id} outcome={o}
              onUndo={async (proposalId) => {
                if (await engine.undoProposal(proposalId)) updateOutcomeStatus(o.id, proposalId, "undone");
              }}
              onDismiss={() => dismissOutcome(o.id)} />
          ))}
        </ul>
      )}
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
      fromPrimary={n.fromPrimaryBot && !n.postText}
    />
  );
}

/** MiniAvatar is the bot as the roster draws it; of one that is not there, its emoji or first letter. */
function MiniAvatar({ slug, avatar, tone }: { slug: string; avatar: string; tone: number }): ReactNode {
  const bot = useApp((s) => s.roster.find((b) => b.slug === slug));
  if (bot) return <BotMascot look={lookOf(bot)} seed={slug} size={20} className="avatar" />;
  return (
    <span aria-hidden="true"
      className={cx("avatar avatar-glyph inline-flex size-5 shrink-0 items-center justify-center rounded-full text-[11px] font-semibold leading-none text-white", `tone-${tone}`)}>
      {avatar}
    </span>
  );
}

/** ExpandableText is long text on a card that is not open yet: cut, with a way to read it all there. */
function ExpandableText({ text, limit = 180, className }: { text: string; limit?: number; className?: string }): ReactNode {
  const [more, setMore] = useState(false);
  if (text.length <= limit) return <span className={cx("wrap-anywhere", className)}>{text}</span>;
  return (
    <span className={cx("wrap-anywhere", className)}>
      {more ? text : text.slice(0, limit).trimEnd()}{" "}
      <button type="button" onClick={(e) => { e.stopPropagation(); setMore(!more); }}
        className="inline border-0 bg-transparent p-0 text-[12px] font-semibold text-link underline">
        {more ? "Show less" : "Show all"}
      </button>
    </span>
  );
}

/** AskerHeader renders who asked truthfully: verified bot, linked run, agent title, claimed (never as proof), or unknown with host & time. */
function AskerHeader({ need: n, wait }: { need: Need; wait: { short: string; long: string } }): ReactNode {
  let heading: ReactNode;
  let sub: ReactNode = null;
  if (n.askerKind === "run" && n.askerRunId) {
    heading = (
      <span data-asker className="min-w-0 flex-1 text-[14px] font-semibold leading-snug text-fg wrap-anywhere">
        Run:{" "}
        <a href={`/workflow-runs/${encodeURIComponent(n.askerRunId)}`} onClick={(e) => e.stopPropagation()}
          className="text-fg underline decoration-line-strong underline-offset-2 hover:text-link">
          {n.asker || "Workflow run"}
        </a>
      </span>
    );
  } else if (n.askerKind === "claimed") {
    const name = n.askerClaimed || n.asker;
    heading = (
      <span data-asker className="min-w-0 flex-1 text-[14px] font-semibold leading-snug text-fg wrap-anywhere">
        {n.askerRunId ? (
          <a href={`/workflow-runs/${encodeURIComponent(n.askerRunId)}`} onClick={(e) => e.stopPropagation()}
            className="text-fg underline decoration-line-strong underline-offset-2 hover:text-link">{name}</a>
        ) : name}{" "}
        <span data-asker-claimed className="ml-1 inline-flex items-center rounded-full bg-orange-bg px-1.5 py-0.5 text-[11px] font-semibold text-orange align-middle">claimed</span>
      </span>
    );
    sub = (
      <span data-asker-note className="text-[12px] text-muted wrap-anywhere">
        {n.askerRunId ? "Run named" : "Name claimed"} by the filer, not verified{n.askerHost ? ` · ${n.askerHost}` : ""} · <Time at={n.askedAt} />
      </span>
    );
  } else if (n.askerKind === "unknown") {
    heading = <span data-asker className="min-w-0 flex-1 text-[14px] font-semibold leading-snug text-fg wrap-anywhere">Unknown asker</span>;
    sub = (
      <span data-asker-note className="text-[12px] text-muted wrap-anywhere">
        The asker did not say who it is{n.askerHost ? ` · ${n.askerHost}` : ""} · <Time at={n.askedAt} />
      </span>
    );
  } else {
    heading = (
      <span data-asker className="min-w-0 flex-1 text-[14px] font-semibold leading-snug text-fg wrap-anywhere">
        {n.asker}
        {n.askerKind === "agent" && n.askerHost && <span className="ml-1.5 text-[12px] font-normal text-muted">· {n.askerHost}</span>}
      </span>
    );
  }
  return (
    <div className="flex min-w-0 flex-col gap-0.5">
      <div className="flex items-start gap-2">
        {heading}
        <time dateTime={n.askedAt} title={`Waits for ${wait.long}`} aria-label={`waits for ${wait.long}`}
          className="shrink-0 pt-0.5 text-[12px] tabular-nums text-muted">{wait.short}</time>
      </div>
      {sub}
    </div>
  );
}

/** MoreWaiting is how many more decisions of the bot wait behind this one. */
function MoreWaiting({ count }: { count: number }): ReactNode {
  return <span data-more-waiting className="text-[12.5px] text-muted">{count} more {count === 1 ? "waits" : "wait"}</span>;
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

/** DiffLines is a line diff, whole: it scrolls inside its box, as a run's prompt does. */
function DiffLines({ label, diff }: { label: string; diff: string }): ReactNode {
  return (
    <div data-effect-diff tabIndex={0} role="region" aria-label={`${label}: the lines that change`}
      className="mt-1 max-h-[40dvh] overflow-y-auto overscroll-contain rounded-[8px] border border-solid border-line bg-raised px-2 py-1.5 font-mono text-[11.5px] leading-normal">
      {diff.split("\n").map((line, i) => (
        <div key={i} className={cx("whitespace-pre-wrap wrap-anywhere", line.startsWith("+") ? "text-green" : line.startsWith("-") ? "text-red" : "text-muted")}>{line}</div>
      ))}
    </div>
  );
}

/** GroupReasons says why, once when the whole group has one reason, else for each bot. */
function GroupReasons({ members, opened }: { members: NeedsYouBotMember[]; opened: boolean }): ReactNode {
  const reasons = botWords(members, (m) => m.reason);
  const words = (text: string): ReactNode => (opened ? text : <ExpandableText text={text} limit={220} />);
  if (reasons.length === 1) {
    return reasons[0]!.text ? (
      <p data-need-reason className="m-0 text-[13px] leading-snug text-fg-2 wrap-anywhere">
        <span className="font-semibold text-fg">Why:</span> {words(reasons[0]!.text)}
      </p>
    ) : null;
  }
  return (
    <div data-need-reasons className="text-[13px] leading-snug text-fg-2 wrap-anywhere">
      <span className="font-semibold text-fg">Why, for each bot:</span>
      <ul className="flex flex-col gap-0.5">
        {reasons.map((r) => <li key={r.text}><strong className="font-semibold text-fg">{r.bots}:</strong> {r.text ? words(r.text) : NO_REASON}</li>)}
      </ul>
    </div>
  );
}

/** ChangeEffectList says what changes: both values, or for a file or long text (long, by key) how much, and once opened its lines. */
function ChangeEffectList({ changes, long, opened }: { changes: NeedsYouBotChange[]; long: Map<string, LongChange>; opened: boolean }): ReactNode {
  return (
    <ul data-bot-effects className="flex flex-col gap-1.5">
      {changes.map((c) => {
        const text = long.get(c.key);
        return <li key={c.key} data-effect-key={c.key} className="rounded-[10px] border border-solid border-line bg-bg px-2.5 py-1.5 text-[13px] leading-snug">
          {c.effect && <div data-effect-sentence className="font-medium text-fg wrap-anywhere">{c.effect}</div>}
          <div data-effect-values className={cx("text-[12.5px] text-fg-2 wrap-anywhere", c.effect && "mt-0.5")}>
            <span className="font-medium text-muted">{c.label}:</span>{" "}
            {text ? text.size : <>
              <code className="rounded bg-raised px-1 py-0.5 text-[11.5px]">{c.old}</code>
              {" → "}
              <code className="rounded bg-raised px-1 py-0.5 text-[11.5px]">{c.new}</code>
            </>}
          </div>
          {opened && text?.diff && <DiffLines label={c.label} diff={text.diff} />}
        </li>;
      })}
    </ul>
  );
}

/** summarizeGroupAdvice collapses identical advice across a group into one line, or keeps every differing advice visible. */
function GroupAdviceSummary({ members }: { members: NeedsYouBotMember[] }): ReactNode {
  const withAdvice = members.filter((m) => (m.adviceVerdict && m.adviceReason) || m.fromPrimaryBot);
  if (withAdvice.length === 0) return null;
  const sig = (m: NeedsYouBotMember): string =>
    `${m.adviceBotName}|${m.adviceVerdict}|${m.adviceReason}|${m.adviceAboutSelf}|${m.fromPrimaryBot}`;
  const allSame = withAdvice.length === members.length && withAdvice.every((m) => sig(m) === sig(withAdvice[0]!));
  if (allSame) {
    const first = withAdvice[0]!;
    return (
      <AdviceLine
        botName={first.adviceBotName}
        verdict={first.adviceVerdict}
        reason={first.adviceReason}
        aboutSelf={first.adviceAboutSelf}
        fromPrimary={first.fromPrimaryBot}
      />
    );
  }
  return (
    <div data-group-advice-list className="flex flex-col gap-0.5">
      {withAdvice.map((m) => (
        <AdviceLine
          key={m.proposalId}
          prefix={members.length > 1 ? m.botName : undefined}
          botName={m.adviceBotName}
          verdict={m.adviceVerdict}
          reason={m.adviceReason}
          aboutSelf={m.adviceAboutSelf}
          fromPrimary={m.fromPrimaryBot}
        />
      ))}
    </div>
  );
}

function BotUpdateNeedRow({ need: n, update, now, steady, use, onOutcome }: {
  need: Need;
  update: NeedsYouBotUpdate;
  now: number;
  steady: () => boolean;
  use: Use;
  onOutcome: (card: BotGroupOutcomeCard) => void;
}): ReactNode {
  const engine = useEngine();
  const { opened, busy, setOpened, setBusy } = use;
  // a bot's own words about its request say more than that it is its own
  const members = useMemo(() => (n.postText ? update.members.map((m) => ({ ...m, fromPrimaryBot: false })) : update.members), [update.members, n.postText]);
  const isGroup = members.length > 1;
  // Snapshot of the exact members when opened so newly arriving proposals are never silently approved with this card.
  const [snapshot, setSnapshot] = useState<NeedsYouBotMember[] | null>(null);
  const [excluded, setExcluded] = useState<Record<string, true>>({});
  const openedAt = useRef(0);

  const activeMembers = opened && snapshot ? snapshot : members;
  const selectedMembers = activeMembers.filter((m) => !excluded[m.proposalId]);
  const wait = waited(n.askedAt, now);
  const card = cardURL(n);
  const long = useMemo(() => new Map(update.changes.flatMap((c) => {
    const text = longChange(c);
    return text ? [[c.key, text] as const] : [];
  })), [update.changes]);
  // what cannot be read here is not approved here
  const unreadable = [...long.values()].some((c) => c.tooLarge);

  const toggleOpen = (): void => {
    if (!opened && !steady()) return;
    engine.haptics.play("tick");
    if (!opened) {
      setSnapshot(members);
      setExcluded({});
      openedAt.current = performance.now();
      setOpened(true);
    } else {
      setOpened(false);
    }
  };

  const toggleMember = (proposalId: string): void => {
    engine.haptics.play("tick");
    setExcluded((prev) => {
      if (prev[proposalId]) {
        const { [proposalId]: _, ...rest } = prev;
        return rest;
      }
      return { ...prev, [proposalId]: true };
    });
  };

  const submitDecision = (yes: boolean): void => {
    if (busy || selectedMembers.length === 0) return;
    if (performance.now() - openedAt.current < MOVED_MS) return;
    setBusy(true);
    const ids = selectedMembers.map((m) => m.proposalId);
    const revisions: Record<string, number> = {};
    for (const m of selectedMembers) {
      if (m.revision > 0) revisions[m.proposalId] = m.revision;
    }
    const selSet = new Set(ids);
    const snapCopy = [...activeMembers];
    void engine.decideBotUpdateGroup(ids, revisions, yes).then((results) => {
      if (!results) return;
      const byId = new Map(results.map((r) => [r.id, r]));
      const items: BotGroupOutcomeItem[] = snapCopy.map((m) => {
        const res = byId.get(m.proposalId);
        if (!res) return { member: m, status: selSet.has(m.proposalId) ? "failed" : "left_out" };
        if (res.status === "approved") return { member: m, status: "approved" };
        if (res.status === "rejected") return { member: m, status: "rejected" };
        return { member: m, status: "failed", message: res.message || res.status };
      });
      const askerLabel = n.askerKind === "unknown"
        ? `Unknown asker${n.askerHost ? ` (${n.askerHost})` : ""}`
        : n.askerKind === "claimed" ? `${n.askerClaimed || n.asker} (claimed)` : n.asker;
      onOutcome({
        id: `${n.key}:${Date.now()}`,
        action: yes ? "approve" : "reject",
        askerLabel,
        changes: update.changes,
        items,
      });
      setOpened(false);
    }).finally(() => setBusy(false));
  };

  const summaries = botSummaries(activeMembers);

  return (
    <li data-need="proposal" data-need-op="bot_update" data-need-id={n.id} data-revision={n.exposureRevision ?? n.revision} data-group-count={activeMembers.length}
      className="flex flex-col gap-2 rounded-[14px] border border-solid border-line bg-raised px-3 py-2.5">
      <div className="flex flex-col gap-1.5">
        <AskerHeader need={n} wait={wait} />
        <div className="flex flex-wrap items-center gap-1.5 text-[13px] font-semibold text-fg">
          <span>{isGroup ? `Change ${activeMembers.length} bots` : `Change ${activeMembers[0]?.botName || "a bot"}`}</span>
          {update.ownerOnly && <span className="rounded-full bg-bg px-2 py-0.5 text-[11px] font-semibold text-fg-2 border border-solid border-line">Owner only</span>}
        </div>
        {n.postText && <PostWords need={n} />}
        {n.waiting > 0 && <MoreWaiting count={n.waiting} />}
        <GroupReasons members={activeMembers} opened={opened} />
        <ChangeEffectList changes={update.changes} long={long} opened={opened} />
        {!opened && (
          <div data-bot-pills className="flex flex-wrap gap-1.5 pt-0.5">
            {members.map((m) => (
              <span key={m.proposalId} className="inline-flex items-center gap-1.5 rounded-full border border-solid border-line bg-bg py-0.5 pl-1 pr-2 text-[12.5px] font-medium text-fg">
                <MiniAvatar slug={m.botSlug} avatar={m.avatar} tone={m.tone} />
                <span className="wrap-anywhere">{m.botName}</span>
              </span>
            ))}
          </div>
        )}
        {!opened && <GroupAdviceSummary members={members} />}
      </div>

      {opened && (
        <div data-whole className="flex min-w-0 flex-col gap-2.5 border-0 border-t border-solid border-line pt-2 text-[13px]">
          {summaries.length > 0 && (
            <div data-filer-words className="rounded-[10px] border border-dashed border-line-strong bg-bg px-2.5 py-2 text-[12.5px] leading-snug text-fg-2">
              <div className="mb-1 text-[11px] font-semibold uppercase tracking-wide text-muted">Filer’s words</div>
              <ul className="flex flex-col gap-1">
                {summaries.map((s) => <li key={s.bots} className="whitespace-pre-wrap wrap-anywhere">{s.bots && <strong className="text-fg">{s.bots}: </strong>}{s.text}</li>)}
              </ul>
            </div>
          )}

          <div className="flex flex-col gap-1.5">
            {isGroup && (
              <div className="flex items-center justify-between gap-2 text-[12px] text-muted">
                <span>Select bots ({selectedMembers.length} of {activeMembers.length}) — untick to leave open</span>
              </div>
            )}
            <ul data-bot-checklist className="flex flex-col gap-1.5">
              {activeMembers.map((m) => {
                const ticked = !excluded[m.proposalId];
                return (
                  <li key={m.proposalId} data-group-member={m.proposalId}
                    className={cx("flex flex-col gap-1 rounded-[10px] border border-solid border-line bg-bg px-2.5 py-1.5", !ticked && "opacity-70")}>
                    <div className="flex items-center gap-2">
                      {isGroup ? (
                        <label className="m-0 flex min-w-0 flex-1 cursor-pointer items-center gap-2 font-semibold text-fg">
                          <input type="checkbox" checked={ticked} disabled={busy} onChange={() => toggleMember(m.proposalId)}
                            className="size-4 shrink-0 accent-accent" />
                          <MiniAvatar slug={m.botSlug} avatar={m.avatar} tone={m.tone} />
                          <span className="wrap-anywhere">{m.botName}</span>
                        </label>
                      ) : (
                        <span className="flex min-w-0 flex-1 items-center gap-2 font-semibold text-fg">
                          <MiniAvatar slug={m.botSlug} avatar={m.avatar} tone={m.tone} />
                          <span className="wrap-anywhere">{m.botName}</span>
                        </span>
                      )}
                      {!ticked && <span data-left-out className="shrink-0 text-[11.5px] font-medium text-muted">Stays open</span>}
                    </div>
                    <AdviceLine
                      botName={m.adviceBotName}
                      verdict={m.adviceVerdict}
                      reason={m.adviceReason}
                      aboutSelf={m.adviceAboutSelf}
                      fromPrimary={m.fromPrimaryBot}
                    />
                  </li>
                );
              })}
            </ul>
          </div>

          {unreadable && <p data-too-large className="m-0 text-[12.5px] text-orange">This change is too large to show here. Read it on its page to approve it.</p>}
          <div className="flex flex-wrap items-center gap-2">
            {!unreadable && <button type="button" data-approve disabled={busy || selectedMembers.length === 0}
              onClick={() => submitDecision(true)} className={primaryPill}>
              {isGroup ? `Approve (${selectedMembers.length})` : "Approve"}
            </button>}
            <button type="button" data-not-now disabled={busy || selectedMembers.length === 0}
              onClick={() => submitDecision(false)} className={quietPill}>
              Not now
            </button>
            <button type="button" disabled={busy} onClick={toggleOpen} className="tap px-1.5 text-[13px] text-muted pointer-coarse:min-h-11">Close</button>
            <a data-page href={card} className="tap ml-auto inline-flex items-center px-1 text-[13px] text-muted pointer-coarse:min-h-11">Open its page</a>
          </div>
        </div>
      )}

      {!opened && (
        <div className="flex flex-wrap items-center gap-2">
          <button type="button" data-look onClick={toggleOpen} className={primaryPill}>Read</button>
          <a data-page href={card} className="tap ml-auto inline-flex items-center px-1 text-[13px] text-muted pointer-coarse:min-h-11">Open its page</a>
        </div>
      )}
    </li>
  );
}

function BotGroupOutcomeView({ outcome, onUndo, onDismiss }: {
  outcome: BotGroupOutcomeCard;
  onUndo: (proposalId: string) => Promise<void>;
  onDismiss: () => void;
}): ReactNode {
  const [undoing, setUndoing] = useState<Record<string, true>>({});
  const okCount = outcome.items.filter((i) => i.status === (outcome.action === "approve" ? "approved" : "rejected")).length;
  const failCount = outcome.items.filter((i) => i.status === "failed").length;
  const leftCount = outcome.items.filter((i) => i.status === "left_out").length;
  return (
    <li data-bot-group-outcome className="flex flex-col gap-2 rounded-[14px] border border-solid border-line-strong bg-raised px-3 py-2.5 text-[13px]">
      <div className="flex items-start justify-between gap-2">
        <div className="min-w-0">
          <div className="font-semibold text-fg wrap-anywhere">
            {outcome.action === "approve" ? "Bot changes applied" : "Turned down for now"}
            {failCount > 0 && <span className="ml-1.5 text-red">· {failCount} failed</span>}
            {leftCount > 0 && <span className="ml-1.5 font-normal text-muted">· {leftCount} left open</span>}
          </div>
          <div className="text-[12px] text-muted wrap-anywhere">
            {outcome.askerLabel} · {okCount} {outcome.action === "approve" ? "applied" : "declined"}
          </div>
        </div>
        <button type="button" data-dismiss-outcome onClick={onDismiss} className="tap shrink-0 rounded-full border border-solid border-line-strong px-2.5 py-0.5 text-[12px] font-medium text-fg">Done</button>
      </div>
      <ul className="flex flex-col gap-1">
        {outcome.items.map((it) => (
          <li key={it.member.proposalId} data-outcome-member={it.member.proposalId} data-outcome-status={it.status}
            className="flex flex-wrap items-center gap-2 rounded-[10px] border border-solid border-line bg-bg px-2.5 py-1.5">
            <MiniAvatar slug={it.member.botSlug} avatar={it.member.avatar} tone={it.member.tone} />
            <span className="font-semibold text-fg wrap-anywhere">{it.member.botName}</span>
            <span className={cx("ml-auto text-[12px] font-semibold wrap-anywhere",
              it.status === "approved" && "text-green",
              it.status === "failed" && "text-red",
              (it.status === "rejected" || it.status === "left_out" || it.status === "undone") && "text-muted")}>
              {it.status === "approved" && "Applied"}
              {it.status === "rejected" && "Not now"}
              {it.status === "left_out" && "Left open"}
              {it.status === "undone" && "Undone"}
              {it.status === "failed" && `Failed: ${it.message || "could not apply"}`}
            </span>
            {it.status === "approved" && (
              <button type="button" data-undo-member={it.member.proposalId} disabled={Boolean(undoing[it.member.proposalId])}
                onClick={() => {
                  setUndoing((p) => ({ ...p, [it.member.proposalId]: true }));
                  void onUndo(it.member.proposalId).finally(() => setUndoing((p) => {
                    const { [it.member.proposalId]: _, ...rest } = p;
                    return rest;
                  }));
                }}
                className="tap rounded-full border border-solid border-line-strong px-2.5 py-0.5 text-[12px] font-semibold text-fg disabled:opacity-50">
                Undo
              </button>
            )}
          </li>
        ))}
      </ul>
    </li>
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
  const more = n.waiting > 0 && <MoreWaiting count={n.waiting} />;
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
    <li data-need={n.kind} data-need-id={n.id} data-revision={n.exposureRevision ?? n.revision} className={cx("flex flex-col gap-1.5 rounded-[14px] border border-solid border-line bg-raised px-3 py-2", beside && "max-md:flex-row max-md:items-center max-md:gap-3 max-md:*:first:flex-1")}>
      {n.postText ? <div className="flex min-w-0 flex-col gap-1">{main}<PostWords need={n} />{more}</div> : main}
      {topic && (cut || opened) && (
        <button type="button" data-more-words aria-expanded={opened} onClick={toggle}
          className="tap flex items-center text-[12.5px] font-medium text-muted pointer-coarse:min-h-11">{opened ? "Less" : "More"}</button>
      )}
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
