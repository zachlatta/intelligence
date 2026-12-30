// What one thread's chat holds, and how each event of its stream (GET /api/bots/{id}/stream)
// changes it. Everything is keyed by thread, and every live turn by its own id: a bot may one day
// run turns in several threads at once, so nothing here assumes the bot has one. No DOM.

import type {
  BotStreamCard,
  BotSSEEventMap,
  BotStreamActivity,
  BotStreamGoal,
  BotStreamMessage,
  BotStreamPost,
  BotStreamStart,
  BotStreamState,
  BotStreamStep,
  BotStreamStop,
  BotStreamTurn,
} from "../api/types.gen";

/** A reply a turn posted: the text its live bubble showed then (not to be shown again) and what it did on the way. Of a turn cut short (cutShort), html is as much of its reply as had come. */
interface Posted {
  text: string;
  html?: string;
  steps: BotStreamStep[];
}

export interface ThreadState {
  /** ready: the stream has sent what there is; before it, an empty thread may only be loading. */
  ready: boolean;
  /** updating: messages are this device's saved copy, shown until the stream is ready; nothing else here is known yet, so no card or post in them can be used. */
  updating?: boolean;
  messages: BotStreamMessage[]; // by id, each once
  turns: BotStreamTurn[]; // this thread's newest, newest first, and older ones whose work a reply here still names
  starts: BotStreamStart[]; // its turns that could not start, newest first
  stops: BotStreamStop[]; // its turns that the reader stopped, newest first
  bot: BotStreamState | null; // what the bot is doing in this thread, and which of its threads are at work
  live: Record<string, BotStreamActivity>; // by turn
  posted: Record<string, Posted>; // by turn
  firstId: number; // the thread's very first message: older ones than messages[0] exist when it is before that
  lastId: number; // the thread's newest message: newer ones than messages[last] exist when windowed and it is after that
  unreadId: number; // the first message not read yet, as the server last said; 0: none
  latestId: number; // the bot's newest message id as last seen on history; 0: none
  older: "" | "loading" | "failed"; // the messages before messages[0]
  newer: "" | "loading" | "failed"; // the messages after messages[last], while windowed
  windowed: boolean; // messages is a window around a jumped-to message, not yet connected to the live tail
  windowHasNew: boolean; // a new message arrived at the tail while viewing this historical window
  pagedBefore: number; // messages before this id came with loadOlder; 0: none did
  open: OpenAt;
}

/** OpenAt is where the chat was opened: id is the message the "New" line is above (0: no line); each new n with jump goes there. */
export interface OpenAt {
  id: number;
  jump: boolean;
  n: number;
  linked?: boolean; // by a link to that message: it is not a new one, so no line
  back?: boolean; // go back to the place the reader left (ScrollPlaces), which the saved copy shown until now lacked
  toEnd?: boolean; // jump straight to the bottom (e.g. Latest / sending from an old window)
}

export function emptyThread(): ThreadState {
  return { ready: false, messages: [], turns: [], starts: [], stops: [], bot: null, live: {}, posted: {},
    firstId: 0, lastId: 0, unreadId: 0, latestId: 0, older: "", newer: "", windowed: false, windowHasNew: false, pagedBefore: 0, open: { id: 0, jump: false, n: 0 } };
}

const RUNNING = new Set(["starting", "running"]);
const ENDED = new Set(["succeeded", "failed", "canceled"]);

/** cutShort: the turn was stopped or failed after it did something, so what it did stays in the chat, also with no reply. */
const cutShort = (x: BotStreamTurn): boolean => (x.status === "canceled" || x.status === "failed") && Boolean(x.work);

/** isOver: the turn has ended, so nothing in it runs any more. */
export const isOver = (x: BotStreamTurn | undefined): boolean => x !== undefined && ENDED.has(x.status);

/** runningTurns are the thread's turns at work now, oldest first. */
export function runningTurns(t: ThreadState): BotStreamTurn[] {
  return t.turns.filter((x) => RUNNING.has(x.status)).reverse();
}

export function queuedTurns(t: ThreadState): BotStreamTurn[] {
  return t.turns.filter((x) => x.status === "queued").reverse();
}

/** lastMessageId is where the thread's stream resumes after. */
export function lastMessageId(t: ThreadState): number {
  return t.messages[t.messages.length - 1]?.id ?? 0;
}

/**
 * haveOf is what a saved copy tells its stream it has (?have=), so that only the rest is sent. It leaves out
 * messages with a card or a post: those are always taken from the server, as are any changed since they were sent.
 */
export function haveOf(t: ThreadState): string {
  return t.messages.flatMap((m) => (m.rev && !m.cards?.length && !m.post ? [`${m.id}.${m.rev}`] : [])).join(",");
}

/** hasOlder: the thread has messages before the ones here. */
export function hasOlder(t: ThreadState): boolean {
  const first = t.messages[0]?.id ?? 0;
  return first > 0 && t.firstId > 0 && t.firstId < first;
}

/** hasNewer: the thread is viewing a historical window with newer messages below the ones here. */
export function hasNewer(t: ThreadState): boolean {
  const last = lastMessageId(t);
  return t.windowed && last > 0 && t.lastId > 0 && t.lastId > last;
}

/** withOlder puts messages, the ones right before id before, on top of what is here. */
export function withOlder(t: ThreadState, before: number, messages: BotStreamMessage[], firstId: number): ThreadState {
  if (t.messages[0]?.id !== before) return t;
  const older = messages.filter((m) => m.id < before);
  return { ...t, messages: [...older, ...t.messages], firstId, pagedBefore: t.pagedBefore || before, older: "" };
}

/** withNewer puts messages, the ones right after id after, below what is here. */
export function withNewer(t: ThreadState, after: number, messages: BotStreamMessage[], lastId: number): ThreadState {
  if (lastMessageId(t) !== after) return t;
  const newer = messages.filter((m) => m.id > after);
  const next = [...t.messages, ...newer];
  const end = next[next.length - 1]?.id ?? 0;
  const top = Math.max(t.lastId, lastId, end);
  const stillWindowed = newer.length > 0 && top > end;
  return { ...t, messages: next, lastId: top, newer: "", windowed: stillWindowed, windowHasNew: stillWindowed ? t.windowHasNew : false };
}

/** withWindow replaces the loaded messages with a window around a target message. */
export function withWindow(t: ThreadState, messages: BotStreamMessage[], firstId: number, lastId: number, unreadId: number): ThreadState {
  const end = messages[messages.length - 1]?.id ?? 0;
  const top = Math.max(t.lastId, lastId, end);
  return { ...t, messages, firstId, lastId: top, unreadId, older: "", newer: "", windowed: end > 0 && top > end, windowHasNew: false, pagedBefore: end };
}

/** openAt marks message id as the first new one, and goes to it if jump. */
export function openAt(t: ThreadState, id: number, jump: boolean, linked = false): ThreadState {
  return { ...t, open: { id, jump, n: t.open.n + 1, linked } };
}

/** openEnd jumps the chat to the bottom (used when leaving a historical window via Latest or Send). */
export function openEnd(t: ThreadState): ThreadState {
  return { ...t, open: { id: 0, jump: true, n: t.open.n + 1, toEnd: true } };
}

function withMessage(t: ThreadState, m: BotStreamMessage): ThreadState {
  const at = t.messages.findIndex((x) => x.id >= m.id);
  const have = at >= 0 ? t.messages[at] : undefined;
  if (have?.id === m.id) {
    // sent again to a chat that opens: as it is now; to an open one only an answer that was put right since, whole
    if (have.body === m.body && (t.ready || have.rev === m.rev)) return t;
    return { ...t, messages: t.messages.with(at, m) };
  }
  const messages = t.messages.slice();
  if (at < 0) messages.push(m);
  else messages.splice(at, 0, m);
  const next = { ...t, messages };
  if (m.role === "bot" && m.turnId && !m.ack) {
    // what its live bubble was showing becomes this reply; its steps stay above it
    const was = t.live[m.turnId];
    next.posted = { ...t.posted, [m.turnId]: { text: was?.text ?? t.posted[m.turnId]?.text ?? "", steps: was?.steps ?? t.posted[m.turnId]?.steps ?? [] } };
    next.live = without(t.live, m.turnId);
  }
  return next;
}

/**
 * withTurns has each message go with the turn that has it now (a retry takes a failed turn's), and
 * notes when one that waited for its turn stopped waiting.
 */
function withTurns(messages: BotStreamMessage[], turns: BotStreamTurn[]): BotStreamMessage[] {
  const by = new Map(turns.flatMap((x) => (x.messageIds ?? []).map((id) => [id, x] as const)));
  let changed = false;
  const next = messages.map((m) => {
    const turn = by.get(m.id);
    if (!turn) return m;
    const waitedUntil = m.waitedUntil ?? turn.startedAt ?? (ENDED.has(turn.status) ? turn.finishedAt : null) ?? null;
    if (m.turnId === turn.id && waitedUntil === (m.waitedUntil ?? null)) return m;
    changed = true;
    return { ...m, turnId: turn.id, waitedUntil, rev: undefined }; // no longer as it was sent
  });
  return changed ? next : messages;
}

/** At most this many turns are kept for the line their work folded to. */
const PAST_TURNS = 100;

/** pastTurns are those of turns that are done and say what they did, but for those in newer: a reply keeps that line when its turn is no longer among the newest. */
export function pastTurns(turns: BotStreamTurn[], newer: ReadonlySet<string> = new Set()): BotStreamTurn[] {
  return turns.filter((x) => ((x.status === "succeeded" && x.work) || cutShort(x)) && !newer.has(x.id)).slice(0, PAST_TURNS);
}

/** withCut has what each turn that was cut short was showing stay, as a posted reply's does. */
function withCut(t: ThreadState): ThreadState {
  let next = t;
  for (const x of t.turns) {
    const was = next.live[x.id];
    if (!was || !cutShort(x)) continue;
    next = { ...next, live: without(next.live, x.id), posted: { ...next.posted, [x.id]: { text: was.text, html: was.html, steps: was.steps } } };
  }
  return next;
}

/** withEarlier is a with the steps that an activity before it, was, had and it no longer sends. With none of those in both, some between them are not known. */
function withEarlier(a: BotStreamActivity, was: BotStreamActivity | undefined): BotStreamActivity {
  const from = a.steps[0]?.seq;
  if (!a.earlier || !was || from === undefined || !was.steps.some((s) => s.seq === from)) return a;
  return { ...a, steps: [...was.steps.filter((s) => s.seq < from), ...a.steps], earlier: was.earlier };
}

/** withoutEnded drops what turns that ended while the stream was away had been writing. */
function withoutEnded(t: ThreadState): ThreadState {
  let live = t.live;
  for (const x of t.turns) if (ENDED.has(x.status)) live = without(live, x.id);
  return live === t.live ? t : { ...t, live };
}

function without<T>(o: Record<string, T>, key: string): Record<string, T> {
  if (!(key in o)) return o;
  const { [key]: _, ...rest } = o;
  return rest;
}

/** applyEvent is t after one event of its stream; t itself when the event changes nothing. copy is the saved copy that the stream was told of (haveOf). */
export function applyEvent<K extends keyof BotSSEEventMap>(t: ThreadState, threadId: string, event: K, data: BotSSEEventMap[K], copy: readonly BotStreamMessage[] = []): ThreadState {
  switch (event) {
    case "kept": {
      const ids = new Set((data as BotSSEEventMap["kept"]).ids);
      const kept = copy.filter((m) => ids.has(m.id));
      const lastId = Math.max(t.lastId, kept[kept.length - 1]?.id ?? 0);
      if (t.windowed) return { ...t, lastId };
      // of a stream that began before and was cut off, there may be some already
      return { ...t, messages: [...t.messages.filter((m) => !ids.has(m.id)), ...kept].sort((a, b) => a.id - b.id), lastId };
    }
    case "bot":
      return { ...t, bot: data as BotSSEEventMap["bot"] };
    case "ready":
      return { ...withoutEnded(t), bot: data as BotSSEEventMap["ready"], ready: true, older: t.older === "failed" ? "" : t.older, newer: t.newer === "failed" ? "" : t.newer };
    case "turns": {
      const newest = (data as BotSSEEventMap["turns"]).turns;
      // a turn's end arrives just before its reply: its live bubble waits for that, or for the
      // empty activity that follows, so the reply takes its place without a gap
      return withCut({ ...t, turns: [...newest, ...pastTurns(t.turns, new Set(newest.map((x) => x.id)))], messages: withTurns(t.messages, newest) });
    }
    case "starts":
      return { ...t, starts: (data as BotSSEEventMap["starts"]).starts };
    case "stops":
      return { ...t, stops: (data as BotSSEEventMap["stops"]).stops };
    case "edited": {
      const m = data as BotSSEEventMap["edited"];
      return t.messages.some((x) => x.id === m.id) ? { ...t, messages: t.messages.map((x) => (x.id === m.id ? m : x)) } : t;
    }
    case "removed": {
      const { id } = data as BotSSEEventMap["removed"];
      return t.messages.some((x) => x.id === id) ? { ...t, messages: t.messages.filter((x) => x.id !== id) } : t;
    }
    case "history": {
      const { firstId, lastId, unreadId, latestId } = data as BotSSEEventMap["history"];
      return { ...t, firstId, lastId: Math.max(t.lastId, lastId ?? 0), unreadId, latestId: latestId || t.latestId };
    }
    case "message": {
      const m = data as BotSSEEventMap["message"];
      if (m.threadId !== threadId) return t;
      if (t.windowed && m.id > lastMessageId(t)) return { ...t, lastId: Math.max(t.lastId, m.id), windowHasNew: true };
      const next = withMessage(t, m);
      return m.id > next.lastId ? { ...next, lastId: m.id } : next;
    }
    case "cards": {
      const { messageId, cards } = data as BotSSEEventMap["cards"];
      if (!t.messages.some((m) => m.id === messageId)) return t;
      return { ...t, messages: t.messages.map((m) => (m.id === messageId ? { ...m, cards: cards ?? [], rev: undefined } : m)) };
    }
    case "activity": {
      const a = data as BotSSEEventMap["activity"];
      if (!a.turnId) return Object.keys(t.live).length ? { ...t, live: {} } : t;
      const posted = t.posted[a.turnId];
      if (posted && (!a.text || posted.text === a.text)) return t; // the reply it posted, still in its transcript, or what it does after
      return { ...t, live: { ...t.live, [a.turnId]: withEarlier(a, t.live[a.turnId]) } };
    }
  }
  return t;
}

/**
 * threadGoals are the bot's live goals that work in this thread, those that wait for an answer first.
 * The main chat has them all, each a way to its thread: that is where their owner looks. With ownerMain
 * those that run are in the background's instead. One whose question is a post in the main chat is not said twice.
 */
export function threadGoals(t: ThreadState, threadId: string, main = false): BotStreamGoal[] {
  const work = t.bot?.ownerMain ? t.bot.background?.threadId === threadId : main; // where what the bot works on shows
  const goals = (t.bot?.goals ?? []).filter((g) => g.threadId === threadId || (g.status === "needs_input" ? main && !g.posted : work));
  return [...goals.filter((g) => g.status === "needs_input"), ...goals.filter((g) => g.status !== "needs_input")];
}

/** waitingHere are the goals that wait for an answer in this thread, the last to ask first. */
export function waitingHere(t: ThreadState | undefined, threadId: string): BotStreamGoal[] {
  return (t?.bot?.goals ?? []).filter((g) => g.threadId === threadId && g.status === "needs_input");
}

/** openPosts are the posts of the main chat that can be answered. */
export function openPosts(t: ThreadState | undefined): BotStreamPost[] {
  return (t?.bot?.posts ?? []).filter((p) => p.status === "posted");
}

/**
 * threadCancelTarget is the turn Stop ends: the thread's active one (of two at once, the chat's or
 * goal's before a routine's), else its oldest queued one, else none.
 */
export function threadCancelTarget(t: ThreadState): string {
  return (activeTurn(t) ?? queuedTurns(t)[0])?.id ?? "";
}

/** activeTurn is the thread's turn at work: of several, the one its stream follows. */
function activeTurn(t: ThreadState): BotStreamTurn | undefined {
  const running = runningTurns(t);
  return running.find((x) => x.id === t.bot?.activeTurnId) ?? running[0];
}

/** WRITING is what the server says a turn does while its reply comes (bots_stream.go). */
export const WRITING = "Writing its reply";

/** doingNow is what a turn at work is doing, in plain words. */
export function doingNow(turn: BotStreamTurn, doing: string | undefined): string {
  return doing || (turn.status === "starting" ? "Getting started" : "Thinking…");
}

/** LiveStatus is the thread's turn at work: what it is doing now, and the steps before that, oldest first, but for its thoughts, which are in the chat. */
export interface LiveStatus {
  turn: BotStreamTurn;
  text: string;
  steps: BotStreamStep[];
}

export function liveStatus(t: ThreadState): LiveStatus | null {
  const turn = activeTurn(t);
  if (!turn) return null;
  const activity = t.live[turn.id];
  const posted = t.posted[turn.id];
  if (!activity && posted) return { turn, text: "Finishing up", steps: named(posted.steps) };
  return { turn, text: doingNow(turn, activity?.doing), steps: named(activity?.steps ?? []) };
}

function named(steps: BotStreamStep[]): BotStreamStep[] {
  return steps.filter((s) => !s.thinking);
}

/** threadStatus is the chat header's word for a thread with no turn at work (liveStatus); "" when idle. */
export function threadStatus(t: ThreadState): string {
  const queued = queuedTurns(t).length;
  if (queued) return queued > 1 ? `Queued (${queued})` : "Queued";
  if (t.bot?.status === "paused") return "Paused";
  if (t.bot?.status === "archived") return "Archived";
  return "";
}

/** OutMessage is a message this browser is sending, until the stream brings it back (outbox.ts). */
export interface OutMessage {
  clientId: string;
  botId: string;
  threadId: string;
  text: string; // what was written
  body: string; // what is posted: text with its files' references; "" until they are uploaded
  files: string[]; // their names
  references?: string[]; // completed uploads, in file order, even if the next upload failed
  status: "uploading" | "sending" | "waiting" | "sent" | "failed";
  error: string;
  createdAt: string;
  serverId: number;
  lostFiles?: boolean; // reloaded before its files were uploaded and the browser no longer has them
  expired?: boolean; // waited over 12 hours: ask before sending
  notSaved?: boolean; // browser storage is full even after dropping the offline cache
  goalId?: string; // the goal it answers
  postId?: string; // the post in the main chat it answers
  notAnswer?: boolean; // it answers none, though one waits in its thread
}

/** ChatItem is one row of a chat, with the key that keeps its place on the page. */
export type ChatItem =
  | { kind: "message"; key: string; message: BotStreamMessage; steps: BotStreamStep[]; agentUrl: string; did?: BotStreamTurn; start?: BotStreamStart; next?: boolean; change?: boolean; post?: BotStreamPost }
  | { kind: "out"; key: string; out: OutMessage }
  | { kind: "live"; key: string; turn: BotStreamTurn; activity: BotStreamActivity | null; to: string }
  | { kind: "ended"; key: string; turn: BotStreamTurn; steps: BotStreamStep[]; html: string } // cut short, with no reply
  | { kind: "failed"; key: string; turn: BotStreamTurn }
  | { kind: "start"; key: string; start: BotStreamStart }
  | { kind: "stop"; key: string; stop: BotStreamStop }
  | FoldItem;

/** FoldItem is talk between bots or agents, with none of the owner's words between, as one line; its rows show once it is opened. */
export interface FoldItem {
  kind: "fold";
  key: string;
  items: ChatItem[];
  who: string; // who talked
  about: string; // what its last message to the bot is about
  count: number; // its messages
  failed: number; // those not answered
  from: number; // its first message, and its last
  to: number;
}

/** isOpen: a fold the reader opened, at any of its messages (ids), stays open when it grows or joins the next one. */
export function isOpen(f: FoldItem, ids: ReadonlySet<number>): boolean {
  for (const id of ids) if (f.from <= id && id <= f.to) return true;
  return false;
}

/** startText is what a chat says of a turn that could not start; at, when given, is a time to show between before and after. */
export function startText(s: BotStreamStart): { before: string; at: string; after: string } {
  const who = s.kind === "message" ? "" : s.kind === "goal" ? "This goal's next round" : s.routineName || "A scheduled run";
  if (s.retrying) {
    const before = `${who ? `${who} has not run yet` : "Not answered yet"}: ${s.reason}. Trying again `;
    return s.retryAt ? { before: before + "at ", at: s.retryAt, after: "." } : { before: before + "now.", at: "", after: "" };
  }
  let before = `${who ? `${who} did not run` : "Not answered"}: ${s.reason}.`;
  if (s.uncertain) before += " It may have started, so it was not tried again by itself: check before you retry.";
  if (s.kind === "goal") before += " Resume the goal to go on.";
  return { before, at: "", after: "" };
}

const time = (iso: string | null | undefined): number => (iso ? Date.parse(iso) : NaN);

/**
 * inOrder is the messages as they are read: a message that waited for its turn comes after what the
 * bot posted meanwhile, so each is right above its own reply. waiting are those that wait still.
 */
function inOrder(messages: BotStreamMessage[], turns: Map<string, BotStreamTurn>): { read: BotStreamMessage[]; waiting: BotStreamMessage[] } {
  const waiting: BotStreamMessage[] = [];
  const held: { m: BotStreamMessage; until: number }[] = [];
  const read: BotStreamMessage[] = [];
  // those are held only over what was posted while they waited
  const release = (at: number, turn = "none"): void => {
    while (held[0] && (at > held[0].until || at < time(held[0].m.createdAt) || held[0].m.turnId === turn)) read.push((held.shift() as { m: BotStreamMessage }).m);
  };
  for (const m of messages) {
    release(time(m.createdAt), (m.role !== "user" && m.turnId) || undefined);
    if (m.role !== "user") {
      read.push(m);
      continue;
    }
    const turn = turns.get(m.turnId);
    const until = time(m.waitedUntil);
    if (Number.isNaN(until) && turn && !ENDED.has(turn.status) && !turn.startedAt) waiting.push(m);
    else if (until > time(m.createdAt)) held.push({ m, until });
    else {
      // not before one posted earlier
      if (held.length) held.push({ m, until: held[held.length - 1]?.until ?? 0 });
      else read.push(m);
    }
  }
  read.push(...held.map((h) => h.m));
  return { read, waiting };
}

/** names is a few names as a reader says them: "Scout, Helper and Chief". */
function names(all: string[]): string {
  const list = [...new Set(all.filter(Boolean))];
  return list.length < 2 ? (list[0] ?? "") : `${list.slice(0, -1).join(", ")} and ${list[list.length - 1]}`;
}

/**
 * folded puts each run of talk between bots in one FoldItem. What the owner may have to see is
 * never in one: a message with a card, the first unread one, and the one the chat was opened at
 * (the server marks no question or notice to them as betweenBots). Its key stays as it grows: at
 * its end with what arrives, and at its start with older messages (from before pagedBefore).
 */
function folded(t: ThreadState, items: ChatItem[]): ChatItem[] {
  const shown = new Set([t.unreadId, t.open.id]);
  const out: ChatItem[] = [];
  let run: ChatItem[] = [];
  const close = (): void => {
    const messages = run.flatMap((i) => (i.kind === "message" ? [i.message] : []));
    if (messages.length) {
      const ids = messages.map((m) => m.id);
      const recent = ids.filter((id) => id >= t.pagedBefore);
      const asked = messages.filter((m) => m.role === "user");
      out.push({
        kind: "fold", key: `fold-${recent.length ? Math.min(...recent) : Math.max(...ids)}`, items: run,
        who: names((asked.length ? asked : messages).map((m) => m.sender)),
        about: asked.findLast((m) => m.about)?.about ?? "",
        count: messages.length, failed: run.filter((i) => i.kind === "failed" || (i.kind === "message" && i.start && !i.start.retrying)).length,
        from: Math.min(...ids), to: Math.max(...ids),
      });
    }
    run = [];
  };
  for (const i of items) {
    const fold = i.kind === "message" ? i.message.betweenBots && !i.message.cards?.length && !shown.has(i.message.id) : (i.kind === "failed" || i.kind === "ended") && run.length > 0;
    if (!fold) close();
    (fold ? run : out).push(i);
  }
  close();
  return out;
}

/**
 * canChange: the reader's message m waits for turn, so it can still be edited, removed or sent now. The server has
 * the last word: one that is an answer that was passed on, or that the bot has tried already, cannot.
 */
function canChange(m: BotStreamMessage, turn: BotStreamTurn | undefined, posts: BotStreamPost[]): boolean {
  return m.fromOwner && m.role === "user" && !m.copyOf && !m.waitedUntil && turn?.status === "queued" && turn.kind === "message" && !posts.some((p) => p.answerId === m.id);
}

/** QuickReplies are the answers that the thread's last question offers: message asks it. */
export interface QuickReplies {
  message: BotStreamMessage;
  choices: string[];
}

/** isLinkCard is whether a card was made by a link in the message (pdwLinkCard, internal/web/pdw_review.go), not by the bot's turn. */
const isLinkCard = (c: BotStreamCard): boolean => c.id.startsWith("pdw-");

/**
 * quickReplies are the answers to show as buttons: of the bot's newest message to the reader, while nothing came after it (but
 * the server's own lines, which answer nothing) and nothing is on its way there. A message with a card of its own, or that is about a
 * request, never has any: those are settled by their own buttons.
 */
export function quickReplies(t: ThreadState | undefined, outbox: readonly OutMessage[]): QuickReplies | null {
  if (!t?.ready || t.windowed) return null;
  const last = t.messages.findLast((m) => !m.ack && !m.betweenBots && m.role !== "system");
  if (!last?.choices?.length || last.role !== "bot" || last.cards?.some((c) => !isLinkCard(c))) return null;
  if (outbox.some((o) => o.threadId === last.threadId)) return null;
  const post = last.post && ((t.bot?.posts ?? []).find((p) => p.id === last.post?.id) ?? last.post);
  if (post && (post.request || post.status !== "posted")) return null;
  return { message: last, choices: last.choices };
}

/**
 * chatItems lays the thread out: its messages; what a turn did that was cut short without a reply, under
 * the last message it had or, when it had none, at its time; a note after one that failed so;
 * then each live turn's reply; then what waits for its turn, and what is still being sent. A turn
 * that could not start is said with the last message it had, or, for a routine's or goal's that had
 * none, in a row at its time; so is one that the reader stopped. A message keeps the key it was sent under, and a turn's reply the key
 * its live reply had, so each is replaced in place. Older messages loaded on top (withOlder) go by
 * their own ids, so they change no key below them. Talk between bots is folded.
 */
export function chatItems(t: ThreadState, outbox: OutMessage[]): ChatItem[] {
  let items: ChatItem[] = [];
  const turns = new Map(t.turns.map((x) => [x.id, x]));
  const { read, waiting } = inOrder(t.messages, turns);
  const ordered = [...read, ...waiting];
  const replies = new Map<string, number>();
  const replyKey = (turn: string): string => {
    const n = replies.get(turn) ?? 0;
    return n ? `turn-${turn}-n${n}` : `turn-${turn}`;
  };
  const arrived = new Set<string>();
  // the message that says its turn failed or could not start: the owner's last one in it, which no
  // fold hides, or the bot's ack after it, else its last one
  const lastOfTurn = new Map<string, number>();
  const asked = new Map<string, number>(); // the same, of the messages to the bot
  const owners = new Set<string>(); // turns with a message of the owner's
  const askers = new Map<string, BotStreamMessage[]>();
  for (const m of ordered) {
    if (m.clientMessageId) arrived.add(m.clientMessageId);
    if (!m.turnId) continue;
    if (m.fromOwner) owners.add(m.turnId);
    const says = m.fromOwner || !owners.has(m.turnId);
    if (says || m.ack) lastOfTurn.set(m.turnId, m.id);
    if (m.role !== "user") continue;
    if (says) asked.set(m.turnId, m.id);
    askers.set(m.turnId, [...(askers.get(m.turnId) ?? []), m]);
  }
  const replied = new Set(t.messages.filter((m) => m.role !== "user" && m.turnId && !m.ack).map((m) => m.turnId));
  const starts = new Map(t.starts.map((s) => [s.turnId, s]));
  const posts = new Map((t.bot?.posts ?? []).map((p) => [p.id, p])); // as they are now
  const working = t.turns.some((x) => RUNNING.has(x.status));
  const stopped = new Map(t.stops.filter((s) => s.messageId).map((s) => [s.messageId, s]));
  const cut = (turn: BotStreamTurn): ChatItem => {
    const was = t.posted[turn.id];
    return { kind: "ended", key: replyKey(turn.id), turn, steps: was?.steps ?? [], html: was?.html ?? "" };
  };
  const unanswered = (turn: BotStreamTurn): boolean => cutShort(turn) && !replied.has(turn.id) && turn.outcome !== "replied";
  const notices = [
    ...t.starts.filter((s) => s.kind !== "message" && !asked.has(s.turnId)).map((s) => ({ at: Date.parse(s.createdAt), item: (): ChatItem => ({ kind: "start", key: `start-${s.turnId}`, start: s }) })),
    // one whose messages are not here is with them
    ...t.turns.filter((x) => !t.windowed && unanswered(x) && !lastOfTurn.has(x.id) && !x.messageIds?.length).map((x) => ({ at: Date.parse(x.finishedAt || x.createdAt), item: () => cut(x) })),
    ...t.stops.filter((s) => !s.messageId).map((s) => ({ at: Date.parse(s.at), item: (): ChatItem => ({ kind: "stop", key: `stop-${s.turnId}`, stop: s }) })),
  ].filter((x) => !Number.isNaN(x.at)).sort((a, b) => a.at - b.at);
  // one from before what is here comes with the messages around it
  const from = hasOlder(t) ? Date.parse(t.messages[0]?.createdAt ?? "") : 0;
  while (notices[0] && notices[0].at < from) notices.shift();
  const noticesBefore = (at: number): void => {
    while (notices[0] && notices[0].at < at) items.push((notices.shift() as { item: () => ChatItem }).item());
  };
  const lay = (m: BotStreamMessage): void => {
    const reply = m.role === "bot" && m.turnId !== "" && !m.ack && m.id >= t.pagedBefore;
    const first = reply && !replies.has(m.turnId);
    const key = reply ? replyKey(m.turnId) : m.clientMessageId ? `c-${m.clientMessageId}` : `m-${m.id}`;
    if (reply) replies.set(m.turnId, (replies.get(m.turnId) ?? 0) + 1);
    const turn = turns.get(m.turnId);
    const start = asked.get(m.turnId) === m.id ? starts.get(m.turnId) : undefined;
    const post = m.post && (posts.get(m.post.id) ?? m.post);
    items.push({ kind: "message", key, message: m, steps: first ? (t.posted[m.turnId]?.steps ?? []) : [], agentUrl: m.role === "bot" ? (turn?.agentUrl ?? "") : "",
      ...(first && turn && { did: turn }), ...(start && { start }), ...(post && { post }), ...(!t.windowed && m.role === "user" && working && turn?.status === "queued" && !start && { next: true }), ...(!start && canChange(m, turn, t.bot?.posts ?? []) && { change: true }) });
    if (turn && unanswered(turn) && lastOfTurn.get(turn.id) === m.id) items.push(cut(turn));
    if (turn?.status === "failed" && !starts.has(turn.id) && !replied.has(turn.id) && lastOfTurn.get(turn.id) === m.id) items.push({ kind: "failed", key: `failed-${turn.id}`, turn });
    const stop = stopped.get(m.id);
    if (stop) items.push({ kind: "stop", key: `stop-${stop.turnId}`, stop });
  };
  for (const m of read) {
    noticesBefore(Date.parse(m.createdAt));
    lay(m);
  }
  if (t.windowed) return folded(t, items);
  noticesBefore(Infinity);
  const past = items;
  items = [];
  const live: ChatItem[] = [];
  for (const turn of t.turns.filter((x) => RUNNING.has(x.status) || t.live[x.id]).reverse()) {
    const activity = t.live[turn.id] ?? null;
    if (!activity && t.posted[turn.id]) continue; // it has replied, and is only finishing
    const from = askers.get(turn.id) ?? [];
    live.push({ kind: "live", key: replyKey(turn.id), turn, activity, to: from.every((m) => m.betweenBots) ? names(from.map((m) => m.sender)) : "" });
  }
  for (const m of waiting) lay(m);
  const all = live.length ? [...folded(t, past), ...live, ...folded(t, items)] : folded(t, [...past, ...items]);
  for (const o of outbox) if (!arrived.has(o.clientId)) all.push({ kind: "out", key: `c-${o.clientId}`, out: o });
  return all;
}
