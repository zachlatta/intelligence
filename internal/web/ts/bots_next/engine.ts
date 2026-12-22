// The app behind the page: what it knows (AppState), the streams that keep it live, and what can be
// done. Components read the state and call the engine; they never fetch for the chat themselves.

import { fetchJSON, querySQLRows } from "../api/client";
import type {
  Bot,
  BotReadResponse,
  BotRosterRow,
  BotRosterSSEEventMap,
  BotSSEEventMap,
  BotsNextBoot,
  BotThread,
  BotThreadRequest,
} from "../api/types.gen";
import { sqlLiteral } from "../bots/logic";
import { applyEvent, emptyThread, lastMessageId, threadCancelTarget, type OutMessage, type ThreadState } from "./chatstate";
import { browserStore, Drafts, ScrollPlaces, type Draft, type KeyValue } from "./memory";
import { Outbox, type SendFile } from "./outbox";
import { BASE, parseRoute, Router, type Route } from "./router";
import { Store } from "./store";
import { openLive, type Live } from "./stream";
import { Tab, type Locks } from "./tabs";

export interface ThreadRow {
  id: string;
  title: string;
  main: boolean;
  status: string; // running, queued or "": what its turns are doing
  goal: string; // its live goal's title
}

export interface Toast {
  text: string;
  warn: boolean;
}

export interface AppState {
  route: Route;
  roster: BotRosterRow[];
  threads: Record<string, ThreadState>; // chats seen this visit, by thread
  threadLists: Record<string, ThreadRow[]>; // by bot
  panes: { botId: string; threadId: string }[]; // chats kept on the page, the one shown last
  outbox: readonly OutMessage[];
  offline: boolean; // the connection has been gone long enough to say so
  toast: Toast | null;
}

/** Chats kept on the page: switching back to one is instant, and its MCP Apps are not loaded again. */
const PANES = 5;
const OFFLINE_AFTER_MS = 4000;
const TOAST_MS = 6000;
/** A sent message should come back on the stream; past this, the stream is asked again from before it. */
const ECHO_MS = 3000;

const CHAT_EVENTS = ["bot", "turns", "starts", "message", "cards", "blocks", "activity", "ready"] as const;

export interface EngineDeps {
  boot: BotsNextBoot;
  local?: KeyValue;
  session?: KeyValue;
  locks?: Locks;
}

export class Engine {
  readonly store: Store<AppState>;
  readonly router: Router;
  readonly outbox: Outbox;
  readonly drafts: Drafts;
  readonly places: ScrollPlaces;
  readonly boot: BotsNextBoot;

  private readonly tab: Tab;
  private readonly bots: Set<string>; // the signed-in account's, when the page loaded
  private roster: Live | null = null;
  private chat: { threadId: string; live: Live; opening: ThreadState | null } | null = null;
  private resumeFrom = 0; // where the chat's stream resumes, when before its last message
  private lastBeat = Date.now();
  private threadAsks = 0;
  private readonly threadsShown: Record<string, number> = {}; // which ask each bot's list is the answer to
  private readonly unread = new Set<string>(); // bots to mark read once in view
  private offlineTimer: ReturnType<typeof setTimeout> | undefined;
  private toastTimer: ReturnType<typeof setTimeout> | undefined;
  private readonly cleanups: (() => void)[] = [];

  constructor(deps: EngineDeps) {
    this.boot = deps.boot;
    const local = deps.local ?? browserStore(() => localStorage);
    const session = deps.session ?? browserStore(() => sessionStorage);
    this.tab = new Tab(local, session, deps.locks);
    this.drafts = new Drafts(this.tab.entries<Draft>("draft"));
    this.places = new ScrollPlaces(session);
    this.outbox = new Outbox({
      stored: this.tab.entries<OutMessage>("out"),
      changed: (outbox) => this.store?.set({ outbox }),
      posted: (m) => this.expectEcho(m),
    });
    this.bots = new Set(deps.boot.roster.bots.map((b) => b.id));
    this.outbox.keepBots(this.bots);
    this.drafts.keepBots(this.bots);
    this.router = new Router(() => this.routed());
    this.store = new Store<AppState>({
      route: this.router.route,
      roster: deps.boot.roster.bots,
      threads: {},
      threadLists: {},
      panes: [],
      outbox: this.outbox.all(),
      offline: false,
      toast: null,
    });
  }

  start(): void {
    this.roster = openLive<BotRosterSSEEventMap>({
      url: () => "/api/bots/stream",
      events: ["roster", "ready", "ping"],
      on: {
        roster: ({ bots }) => {
          this.store.set({ roster: bots });
          this.routed(); // the bot shown may be new here, renamed or archived
        },
        ping: () => {},
      },
      connected: (up) => this.connected(up),
      failing: () => void this.checkSignedIn(),
    });
    this.listen(document, "visibilitychange", () => this.awake());
    this.listen(window, "focus", () => this.markRead());
    this.listen(window, "online", () => this.reconnect());
    this.listen(window, "pageshow", (e) => {
      if (!(e as PageTransitionEvent).persisted) return;
      this.tab.shown();
      this.reconnect();
    });
    this.listen(window, "pagehide", () => {
      this.places.save();
      this.tab.hidden();
    });
    if (navigator.serviceWorker) this.listen(navigator.serviceWorker, "message", (e) => this.asked(e as MessageEvent));
    const watch = setInterval(() => this.awake(), this.boot.pingMs);
    this.cleanups.push(() => clearInterval(watch));
    this.routed();
    void this.adopt().catch(() => {}); // it stays where it is, for the next tab
  }

  /** asked goes where sw.js says a tapped notification leads, and answers once there; it cannot to a bot it does not know. */
  private asked(e: MessageEvent): void {
    const d = e.data as { type?: string; path?: string } | null;
    if (d?.type !== "open" || !d.path) return;
    const url = new URL(d.path, location.origin);
    if (url.origin !== location.origin || (url.pathname !== BASE && !url.pathname.startsWith(`${BASE}/`))) return;
    const to = parseRoute(url);
    if (to.bot && !this.botOf(to.bot)) return;
    this.router.go(to);
    e.ports[0]?.postMessage(true);
  }

  /** adopt takes over what tabs that are closed had not sent, and the drafts in them. */
  private async adopt(): Promise<void> {
    await this.tab.adopt<OutMessage>("out", (_, m) => {
      if (this.bots.has(m.botId)) this.outbox.adopt(m);
      return true;
    });
    await this.tab.adopt<Draft>("draft", (threadId, d) => {
      if (!this.bots.has(d.botId)) return true;
      const taken = this.drafts.adopt(threadId, d);
      if (taken) window.dispatchEvent(new CustomEvent("bots-next:draft", { detail: { threadId } }));
      return taken;
    });
  }

  stop(): void {
    for (const fn of this.cleanups.splice(0)) fn();
    clearTimeout(this.offlineTimer);
    clearTimeout(this.toastTimer);
    this.roster?.close();
    this.chat?.live.close();
    this.chat = null;
    this.router.close();
    this.tab.close();
  }

  private listen(on: EventTarget, name: string, fn: (e: Event) => void): void {
    on.addEventListener(name, fn);
    this.cleanups.push(() => on.removeEventListener(name, fn));
  }

  // --- where the reader is

  /** botOf is the bot an address names: a live one's slug, or any one's id. */
  botOf(ref: string, roster = this.store.get().roster): BotRosterRow | undefined {
    return roster.find((b) => !b.archived && b.slug === ref) ?? roster.find((b) => b.id === ref);
  }

  /** refOf is how addresses name b. */
  static refOf(b: Pick<BotRosterRow, "id" | "slug" | "archived">): string {
    return b.archived ? b.id : b.slug;
  }

  private routed(): void {
    const route = this.router.route;
    const bot = this.botOf(route.bot);
    if (this.store.get().route !== route) this.store.set({ route });
    if (!bot) {
      this.follow("", "");
      return;
    }
    const threadId = route.thread || bot.defaultThreadId;
    const s = this.store.get();
    const last = s.panes[s.panes.length - 1];
    if (last?.threadId !== threadId) {
      this.store.set({
        panes: [...s.panes.filter((p) => p.threadId !== threadId), { botId: bot.id, threadId }].slice(-PANES),
        threads: s.threads[threadId] ? s.threads : { ...s.threads, [threadId]: emptyThread() },
      });
    }
    this.follow(bot.id, threadId);
    this.markRead(); // a living page that covered the chat may have closed
  }

  /** follow keeps the shown thread's stream open, and only that one: the rest catch up when shown. */
  private follow(botId: string, threadId: string): void {
    if ((this.chat?.threadId ?? "") === threadId) return;
    this.chat?.live.close();
    this.chat = null;
    this.resumeFrom = 0;
    this.places.save();
    if (!threadId) return;
    this.unread.add(botId);
    const live = openLive<BotSSEEventMap>({
      url: () => this.streamURL(botId, threadId),
      events: CHAT_EVENTS,
      on: Object.fromEntries(
        CHAT_EVENTS.map((name) => [name, (data: never) => this.received(botId, threadId, name, data)]),
      ),
      connected: (up) => this.connected(up),
      failing: () => void this.checkSignedIn(),
    });
    this.chat = { threadId, live, opening: null };
    void this.loadThreads(botId, threadId);
  }

  private streamURL(botId: string, threadId: string): string {
    const t = this.store.get().threads[threadId] ?? emptyThread();
    const last = lastMessageId(t);
    const after = this.resumeFrom > 0 ? Math.min(this.resumeFrom, last) : last;
    this.resumeFrom = 0;
    const q = new URLSearchParams({ thread: threadId });
    if (after > 0) {
      q.set("after_event_id", String(after));
      q.set("cards", "all"); // cards captured while away
    }
    return `/api/bots/${encodeURIComponent(botId)}/stream?${q.toString()}`;
  }

  private received<K extends keyof BotSSEEventMap>(botId: string, threadId: string, name: K, data: BotSSEEventMap[K]): void {
    const { threads } = this.store.get();
    const kept = threads[threadId] ?? emptyThread();
    const was = this.chat?.opening ?? kept;
    const next = applyEvent(was, threadId, name, data);
    // a chat's first messages come one by one: they show together, once all are here
    if (this.chat) this.chat.opening = next.ready ? null : next;
    if (next.ready && next !== kept) this.store.set({ threads: { ...threads, [threadId]: next } });
    if (name === "message") {
      const m = data as BotSSEEventMap["message"];
      if (m.clientMessageId) this.outbox.arrived(m.clientMessageId);
      if (m.role === "bot") {
        this.unread.add(botId);
        this.markRead();
      }
    }
  }

  // --- staying connected

  private connected(up: boolean): void {
    if (up) {
      this.lastBeat = Date.now();
      clearTimeout(this.offlineTimer);
      this.offlineTimer = undefined;
      if (this.store.get().offline) this.store.set({ offline: false });
      return;
    }
    this.offlineTimer ??= setTimeout(() => this.store.set({ offline: true }), OFFLINE_AFTER_MS);
  }

  /** awake looks, whenever the page is shown and now and then, for a connection that died quietly. */
  private awake(): void {
    if (document.visibilityState !== "visible") {
      this.places.save();
      return;
    }
    if (Date.now() - this.lastBeat > this.boot.pingMs * 2) this.reconnect();
    this.markRead();
  }

  reconnect(): void {
    this.lastBeat = Date.now(); // give it a chance before asking again
    this.roster?.reopen();
    this.chat?.live.reopen();
  }

  private async checkSignedIn(): Promise<void> {
    await querySQLRows("SELECT 1", { redirectOnUnauthorized: true }).catch(() => {});
  }

  /** expectEcho looks for a sent message that the stream passed by, and asks for it again. */
  private expectEcho(m: OutMessage): void {
    setTimeout(() => {
      const waiting = this.outbox.all().some((x) => x.clientId === m.clientId);
      if (!waiting || this.chat?.threadId !== m.threadId) return;
      this.resumeFrom = m.serverId - 1;
      this.chat.live.reopen();
    }, ECHO_MS);
  }

  // --- reading

  /** markRead tells the server the shown bot is read, once its chat is in view: not under a living page. */
  private markRead(): void {
    const { panes, route } = this.store.get();
    const botId = this.chat && !route.page ? (panes[panes.length - 1]?.botId ?? "") : "";
    if (!this.unread.has(botId) || document.visibilityState !== "visible" || !document.hasFocus()) return;
    this.unread.delete(botId);
    fetchJSON<BotReadResponse>("POST", `/api/bots/${encodeURIComponent(botId)}/read`, {}).catch(() => {
      this.unread.add(botId); // again when next in view
    });
  }

  /** loadThreads asks for the bot's threads again; shown is the one its chat shows, listed however old. */
  async loadThreads(botId: string, shown: string): Promise<void> {
    const ask = ++this.threadAsks;
    try {
      const rows = await querySQLRows(threadsQuery(botId, shown), { redirectOnUnauthorized: true });
      if (ask < (this.threadsShown[botId] ?? 0)) return; // a later answer is already in
      this.threadsShown[botId] = ask;
      this.store.set({ threadLists: { ...this.store.get().threadLists, [botId]: rows.map(threadRow) } });
    } catch {
      // the menu keeps what it had
    }
  }

  // --- doing

  say(text: string, warn = false): void {
    clearTimeout(this.toastTimer);
    this.store.set({ toast: text ? { text, warn } : null });
    if (text) this.toastTimer = setTimeout(() => this.store.set({ toast: null }), TOAST_MS);
  }

  /** attempt runs an action and says what went wrong, if anything; it answers whether it worked. */
  async attempt(fn: () => Promise<unknown>, done = ""): Promise<boolean> {
    try {
      await fn();
      if (done) this.say(done);
      return true;
    } catch (err) {
      this.say(err instanceof Error ? err.message : String(err), true);
      return false;
    }
  }

  send(botId: string, threadId: string, text: string, files: SendFile[]): Promise<void> {
    return this.outbox.send(botId, threadId, text, files);
  }

  async newThread(b: BotRosterRow): Promise<void> {
    await this.attempt(async () => {
      const th = await fetchJSON<BotThread, BotThreadRequest>("POST", `/api/bots/${encodeURIComponent(b.id)}/threads`, { title: "" },
        { redirectOnUnauthorized: true });
      this.router.go({ bot: Engine.refOf(b), thread: th.id });
    });
  }

  async stopTurn(botId: string, threadId: string): Promise<void> {
    const turn = threadCancelTarget(this.store.get().threads[threadId] ?? emptyThread());
    if (!turn) return;
    await this.attempt(() => fetchJSON("POST", `/api/bots/${encodeURIComponent(botId)}/turns/${encodeURIComponent(turn)}/cancel`, {},
      { redirectOnUnauthorized: true }), "Turn canceled.");
  }

  /** retryTurn puts a turn that could not start back in the queue; the stream then says so. */
  retryTurn(botId: string, turnId: string): Promise<boolean> {
    return this.attempt(() => fetchJSON("POST", `/api/bots/${encodeURIComponent(botId)}/turns/${encodeURIComponent(turnId)}/retry`, {},
      { redirectOnUnauthorized: true }));
  }

  goalAction(botId: string, goalId: string, op: "pause" | "resume" | "cancel"): Promise<boolean> {
    return this.attempt(() => fetchJSON("POST", `/api/bots/${encodeURIComponent(botId)}/goals/${encodeURIComponent(goalId)}/${op}`, {},
      { redirectOnUnauthorized: true }), op === "cancel" ? "Goal canceled." : `Goal ${op}d.`);
  }

  /** created opens a bot just made, which the roster stream may not have sent yet. */
  async created(b: Bot): Promise<void> {
    this.store.set({ roster: this.botOf(b.slug) ? this.store.get().roster : [...this.store.get().roster, newRow(b)] });
    this.router.go({ bot: b.slug }, "replace");
  }
}

function newRow(b: Bot): BotRosterRow {
  return {
    id: b.id, slug: b.slug, name: b.name, avatar: b.emoji || b.name.slice(0, 1).toUpperCase(), tone: 0, role: b.role, status: "active",
    archived: false, primary: b.primary, label: "Idle", unread: 0, preview: "", lastMessageRole: "", lastMessageAt: null,
    goalTitle: "", goalStatus: "", openGoals: 0, model: "", modelIsGroup: false, host: "", defaultThreadId: b.defaultThreadId,
  };
}

/**
 * threadsQuery lists a bot's threads, with what each one's turns and goals are doing: the main one,
 * the 99 last active, and the one shown however old, as a goal's link may name it.
 */
export function threadsQuery(botId: string, shown: string): string {
  return `SELECT th.id::text, th.title, th.is_default,
(SELECT CASE WHEN bool_or(t.status IN ('starting', 'running')) THEN 'running' WHEN bool_or(t.status = 'queued') THEN 'queued' ELSE '' END
  FROM bot_turns t WHERE t.thread_id = th.id AND t.status IN ('queued', 'starting', 'running')),
coalesce((SELECT g.title FROM bot_goals g WHERE g.thread_id = th.id AND g.status IN ('active', 'auditing', 'needs_input') ORDER BY g.updated_at DESC LIMIT 1), '')
FROM bot_threads th WHERE th.bot_id = ${sqlLiteral(botId)}::uuid AND th.archived_at IS NULL AND (th.id::text = ${sqlLiteral(shown)} OR th.id IN (
  SELECT id FROM bot_threads WHERE bot_id = ${sqlLiteral(botId)}::uuid AND archived_at IS NULL ORDER BY is_default DESC, coalesce(last_message_at, created_at) DESC LIMIT 100))
ORDER BY th.is_default DESC, coalesce(th.last_message_at, th.created_at) DESC`;
}

function threadRow(r: unknown[]): ThreadRow {
  return { id: String(r[0]), title: String(r[1] ?? ""), main: r[2] === true || r[2] === "true" || r[2] === "t", status: String(r[3] ?? ""), goal: String(r[4] ?? "") };
}

/** threadName is a thread's title, "Main" for the untitled main one, else "Thread" and its id's start. */
export function threadName(t: ThreadRow): string {
  return t.title || (t.main ? "Main" : `Thread ${t.id.slice(0, 8)}`);
}
