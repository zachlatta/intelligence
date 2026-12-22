// What one thread's chat holds, and how each event of its stream (GET /api/bots/{id}/stream)
// changes it. Everything is keyed by thread, and every live turn by its own id: a bot may one day
// run turns in several threads at once, so nothing here assumes the bot has one. No DOM.

import type {
  BotSSEEventMap,
  BotStreamActivity,
  BotStreamGoal,
  BotStreamMessage,
  BotStreamStart,
  BotStreamState,
  BotStreamTool,
  BotStreamTurn,
  RunStreamBlock,
} from "../api/types.gen";

/** A reply a turn posted: the text its live bubble showed then (not to be shown again) and its tool steps. */
interface Posted {
  text: string;
  tools: BotStreamTool[];
}

export interface ThreadState {
  /** ready: the stream has sent what there is; before it, an empty thread may only be loading. */
  ready: boolean;
  messages: BotStreamMessage[]; // by id, each once
  turns: BotStreamTurn[]; // this thread's newest, newest first
  starts: BotStreamStart[]; // its turns that could not start, newest first
  bot: BotStreamState | null; // what the bot is doing in this thread, and which of its threads are at work
  live: Record<string, BotStreamActivity>; // by turn
  posted: Record<string, Posted>; // by turn
  transcript: { agentId: string; blocks: RunStreamBlock[] };
  firstId: number; // the thread's very first message: older ones than messages[0] exist when it is before that
  unreadId: number; // the first message not read yet, as the server last said; 0: none
  older: "" | "loading" | "failed"; // the messages before messages[0]
  pagedBefore: number; // messages before this id came with loadOlder; 0: none did
  open: OpenAt;
}

/** OpenAt is where the chat was opened: id is the message the "New" line is above (0: no line); each new n with jump goes there. */
export interface OpenAt {
  id: number;
  jump: boolean;
  n: number;
}

export function emptyThread(): ThreadState {
  return { ready: false, messages: [], turns: [], starts: [], bot: null, live: {}, posted: {}, transcript: { agentId: "", blocks: [] },
    firstId: 0, unreadId: 0, older: "", pagedBefore: 0, open: { id: 0, jump: false, n: 0 } };
}

const RUNNING = new Set(["starting", "running"]);
const ENDED = new Set(["succeeded", "failed", "canceled"]);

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

/** hasOlder: the thread has messages before the ones here. */
export function hasOlder(t: ThreadState): boolean {
  const first = t.messages[0]?.id ?? 0;
  return first > 0 && t.firstId > 0 && t.firstId < first;
}

/** withOlder puts messages, the ones right before id before, on top of what is here. */
export function withOlder(t: ThreadState, before: number, messages: BotStreamMessage[], firstId: number): ThreadState {
  if (t.messages[0]?.id !== before) return t;
  const older = messages.filter((m) => m.id < before);
  return { ...t, messages: [...older, ...t.messages], firstId, pagedBefore: t.pagedBefore || before, older: "" };
}

/** openAt marks message id as the first new one, and goes to it if jump. */
export function openAt(t: ThreadState, id: number, jump: boolean): ThreadState {
  return { ...t, open: { id, jump, n: t.open.n + 1 } };
}

function withMessage(t: ThreadState, m: BotStreamMessage): ThreadState {
  const at = t.messages.findIndex((x) => x.id >= m.id);
  if (at >= 0 && t.messages[at]?.id === m.id) return t;
  const messages = t.messages.slice();
  if (at < 0) messages.push(m);
  else messages.splice(at, 0, m);
  const next = { ...t, messages };
  if (m.role === "bot" && m.turnId) {
    // what its live bubble was showing becomes this reply; its steps stay above it
    const was = t.live[m.turnId];
    next.posted = { ...t.posted, [m.turnId]: { text: was?.text ?? t.posted[m.turnId]?.text ?? "", tools: was?.tools ?? t.posted[m.turnId]?.tools ?? [] } };
    next.live = without(t.live, m.turnId);
  }
  return next;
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

/** applyEvent is t after one event of its stream; t itself when the event changes nothing. */
export function applyEvent<K extends keyof BotSSEEventMap>(t: ThreadState, threadId: string, event: K, data: BotSSEEventMap[K]): ThreadState {
  switch (event) {
    case "bot":
      return { ...t, bot: data as BotSSEEventMap["bot"] };
    case "ready":
      return { ...withoutEnded(t), bot: data as BotSSEEventMap["ready"], ready: true, older: t.older === "failed" ? "" : t.older };
    case "turns": {
      const turns = (data as BotSSEEventMap["turns"]).turns;
      // a turn's end arrives just before its reply: its live bubble waits for that, or for the
      // empty activity that follows, so the reply takes its place without a gap
      const running = turns.some((x) => RUNNING.has(x.status));
      return { ...t, turns, transcript: running ? t.transcript : { agentId: "", blocks: [] } };
    }
    case "starts":
      return { ...t, starts: (data as BotSSEEventMap["starts"]).starts };
    case "history": {
      const { firstId, unreadId } = data as BotSSEEventMap["history"];
      return { ...t, firstId, unreadId };
    }
    case "message": {
      const m = data as BotSSEEventMap["message"];
      return m.threadId === threadId ? withMessage(t, m) : t;
    }
    case "cards": {
      const { messageId, cards } = data as BotSSEEventMap["cards"];
      if (!t.messages.some((m) => m.id === messageId)) return t;
      return { ...t, messages: t.messages.map((m) => (m.id === messageId ? { ...m, cards: cards ?? [] } : m)) };
    }
    case "activity": {
      const a = data as BotSSEEventMap["activity"];
      if (!a.turnId) return Object.keys(t.live).length ? { ...t, live: {} } : t;
      const posted = t.posted[a.turnId];
      if (posted && posted.text === a.text) return t; // the reply it posted, still in its transcript
      return { ...t, live: { ...t.live, [a.turnId]: a } };
    }
    case "blocks": {
      const b = data as BotSSEEventMap["blocks"];
      const fresh = b.reset || b.agentId !== t.transcript.agentId;
      const kept = fresh ? [] : t.transcript.blocks.filter((x) => x.seq < b.from);
      return { ...t, transcript: { agentId: b.agentId, blocks: [...kept, ...b.blocks] } };
    }
  }
  return t;
}

/**
 * threadGoals are the bot's live goals that work in this thread, those that wait for an answer first.
 * The main chat also has the ones that wait in other threads: that is where their owner looks.
 */
export function threadGoals(t: ThreadState, threadId: string, main = false): BotStreamGoal[] {
  const goals = (t.bot?.goals ?? []).filter((g) => g.threadId === threadId || (main && g.status === "needs_input"));
  return [...goals.filter((g) => g.status === "needs_input"), ...goals.filter((g) => g.status !== "needs_input")];
}

/** waitingHere are the goals that wait for an answer in this thread, the last to ask first. */
export function waitingHere(t: ThreadState | undefined, threadId: string): BotStreamGoal[] {
  return (t?.bot?.goals ?? []).filter((g) => g.threadId === threadId && g.status === "needs_input");
}

/**
 * threadCancelTarget is the turn Stop ends: the thread's active one (of two at once, the chat's or
 * goal's before a routine's), else its oldest queued one, else none.
 */
export function threadCancelTarget(t: ThreadState): string {
  const running = runningTurns(t);
  return (running.find((x) => x.id === t.bot?.activeTurnId) ?? running[0] ?? queuedTurns(t)[0])?.id ?? "";
}

/** threadStatus is the chat header's word for what this thread is doing; "" when idle. */
export function threadStatus(t: ThreadState): string {
  if (runningTurns(t).length) return "Working…";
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
  status: "uploading" | "sending" | "sent" | "failed";
  error: string;
  createdAt: string;
  serverId: number;
  lostFiles?: boolean; // reloaded before its files were uploaded
  goalId?: string; // the goal it answers
  notAnswer?: boolean; // it answers none, though one waits in its thread
}

/** ChatItem is one row of a chat, with the key that keeps its place on the page. */
export type ChatItem =
  | { kind: "message"; key: string; message: BotStreamMessage; tools: BotStreamTool[]; agentUrl: string; start?: BotStreamStart }
  | { kind: "out"; key: string; out: OutMessage }
  | { kind: "live"; key: string; turn: BotStreamTurn; activity: BotStreamActivity | null }
  | { kind: "failed"; key: string; turn: BotStreamTurn }
  | { kind: "start"; key: string; start: BotStreamStart };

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

/**
 * chatItems lays the thread out: its messages; a note after a turn that failed without a reply;
 * what is still being sent; then each live turn's reply. A turn that could not start is said with
 * the last message it had, or, for a routine's or goal's that had none, in a row at its time. A
 * message keeps the key it was sent under, and a turn's reply the key its live bubble had, so each
 * is replaced in place. Older messages loaded on top (withOlder) go by their own ids, so they
 * change no key below them.
 */
export function chatItems(t: ThreadState, outbox: OutMessage[]): ChatItem[] {
  const items: ChatItem[] = [];
  const turns = new Map(t.turns.map((x) => [x.id, x]));
  const replies = new Map<string, number>();
  const replyKey = (turn: string): string => {
    const n = replies.get(turn) ?? 0;
    return n ? `turn-${turn}-n${n}` : `turn-${turn}`;
  };
  const arrived = new Set<string>();
  const lastOfTurn = new Map<string, number>();
  const asked = new Map<string, number>(); // each turn's last message to the bot
  t.messages.forEach((m, i) => {
    if (m.clientMessageId) arrived.add(m.clientMessageId);
    if (m.turnId) lastOfTurn.set(m.turnId, i);
    if (m.turnId && m.role === "user") asked.set(m.turnId, i);
  });
  const replied = new Set(t.messages.filter((m) => m.role !== "user" && m.turnId).map((m) => m.turnId));
  const starts = new Map(t.starts.map((s) => [s.turnId, s]));
  const notices = t.starts.filter((s) => s.kind !== "message" && !asked.has(s.turnId))
    .sort((a, b) => Date.parse(a.createdAt) - Date.parse(b.createdAt));
  // one from before what is here comes with the messages around it
  const from = hasOlder(t) ? Date.parse(t.messages[0]?.createdAt ?? "") : 0;
  while (notices[0] && Date.parse(notices[0].createdAt) < from) notices.shift();
  const noticesBefore = (at: number): void => {
    while (notices[0] && Date.parse(notices[0].createdAt) < at) {
      const s = notices.shift() as BotStreamStart;
      items.push({ kind: "start", key: `start-${s.turnId}`, start: s });
    }
  };
  t.messages.forEach((m, i) => {
    noticesBefore(Date.parse(m.createdAt));
    const reply = m.role === "bot" && m.turnId !== "" && m.id >= t.pagedBefore;
    const first = reply && !replies.has(m.turnId);
    const key = reply ? replyKey(m.turnId) : m.clientMessageId ? `c-${m.clientMessageId}` : `m-${m.id}`;
    if (reply) replies.set(m.turnId, (replies.get(m.turnId) ?? 0) + 1);
    items.push({ kind: "message", key, message: m, tools: first ? (t.posted[m.turnId]?.tools ?? []) : [], agentUrl: m.role === "bot" ? (turns.get(m.turnId)?.agentUrl ?? "") : "",
      ...(asked.get(m.turnId) === i && starts.has(m.turnId) && { start: starts.get(m.turnId) }) });
    const turn = turns.get(m.turnId);
    if (turn?.status === "failed" && !starts.has(turn.id) && !replied.has(turn.id) && lastOfTurn.get(turn.id) === i) items.push({ kind: "failed", key: `failed-${turn.id}`, turn });
  });
  noticesBefore(Infinity);
  for (const o of outbox) if (!arrived.has(o.clientId)) items.push({ kind: "out", key: `c-${o.clientId}`, out: o });
  for (const turn of t.turns.filter((x) => RUNNING.has(x.status) || t.live[x.id]).reverse()) {
    const activity = t.live[turn.id] ?? null;
    if (!activity && t.posted[turn.id]) continue; // it has replied, and is only finishing
    items.push({ kind: "live", key: replyKey(turn.id), turn, activity });
  }
  return items;
}
