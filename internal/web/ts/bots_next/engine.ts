// The app behind the page: what it knows (AppState), the streams that keep it live, and what can be
// done. Components read the state and call the engine; they never fetch for the chat themselves.

import { APIError, fetchJSON, NetworkError, querySQLRows } from "../api/client";
import type {
  ApproveProposalsBatchRequest,
  ApproveProposalsBatchResponse,
  ApproveProposalsBatchResult,
  Bot,
  BotReadResponse,
  BotRosterRow,
  BotRosterSSEEventMap,
  BotSSEEventMap,
  BotStreamMessage,
  BotStreamPost,
  BotsNextBoot,
  BotThread,
  BotThreadRequest,
  BotUnarchived,
  BotUnarchiveRequest,
  BotWaitingEditRequest,
  BotWaitingRefusal,
  DecideProposalRequest,
  NeedsYou,
  RejectProposalsBatchRequest,
  RejectProposalsBatchResponse,
  RejectProposalsBatchResult,
} from "../api/types.gen";
import { sqlLiteral } from "../bots/logic";
import { openSSEStream } from "../api/sse";
import { followBotsBadge } from "../lib/navbadges";
import { clearOfflineData, subscribeOfflineClear } from "../lib/offline_clear";
import { type QuickReplies, applyEvent, emptyThread, hasNewer, hasOlder, haveOf, lastMessageId, openAt, openEnd, openPosts, quickReplies, threadCancelTarget, waitingHere, withNewer, withOlder, withWindow, type OutMessage, type ThreadState } from "./chatstate";
import { dropPick, LIMITS, overLimit, pick, uploadBlob } from "./attachments";
import { Ahead } from "./ahead";
import { completeBoot } from "./boot";
import { Haptics } from "./haptics";
import { leaveLightbox } from "./lightbox";
import { needKey, type Need } from "./needs";
import { browserStore, Drafts, ScrollPlaces, type Draft, type KeyValue, type ScrollPlace } from "./memory";
import { fromServer, OfflineCache, warmOfflineShell, type OfflineSnapshot } from "./offline_cache";
import { Openings, tapTime } from "./openings";
import { Outbox, splitFiles, type OutboxFileStore, type SendFile } from "./outbox";
import { indexedDBFileStore } from "./outbox_files";
import { BASE, parseRoute, Router, type Route } from "./router";
import { Store } from "./store";
import { openLive, type Live } from "./stream";
import { Tab, type Locks } from "./tabs";

export interface ThreadRow {
  id: string;
  title: string;
  main: boolean;
  background: boolean; // where a bot whose main chat is only the owner's does the rest of its work
  status: string; // running, queued or "": what its turns are doing
  goal: string; // its live goal, one that waits for an answer first
  asks: boolean; // that one waits
}

/** GoalRef names a goal that waits for an answer, or a post in the main chat (post) that can have one. */
export interface GoalRef {
  id: string;
  threadId: string;
  title: string;
  post?: boolean;
}

export interface Toast {
  text: string;
  warn: boolean;
  action?: ToastAction;
}

/** ToastAction is a button in the toast, such as Undo. */
export interface ToastAction {
  label: string;
  run: () => void;
}

/** Jump is a message the shown chat goes to that is not here yet; failed: it did not come. */
export interface Jump {
  threadId: string;
  id: number;
  failed: boolean;
}

/** Editing is a message that waits while the reader changes it: text is what they have typed so far, was what it said when they began. */
export interface Editing {
  text: string;
  was: string;
  changed?: boolean; // it says something else by now (was): saving takes the place of that
  heard?: boolean; // the bot's other work has it already, so it stays as it was
}

export interface AppState {
  route: Route;
  roster: BotRosterRow[];
  needs: NeedsYou; // what waits on the reader, as the server last said
  needsAll: boolean; // the reader opened Show N more
  needsOlder: boolean; // and the older requests
  settled: Record<string, true>; // rows of it settled here (needKey), until the server has said so too
  threads: Record<string, ThreadState>; // chats seen this visit, by thread
  threadLists: Record<string, ThreadRow[]>; // by bot
  listedFor: Record<string, string>; // by bot: the thread its list was asked for with, listed if it is there
  panes: { botId: string; threadId: string }[]; // chats kept on the page, the one shown last
  outbox: readonly OutMessage[];
  answering: Record<string, GoalRef>; // the goal picked for each thread's box to answer (answerTo)
  declined: Record<string, string>; // by thread, what was asked there (asks) when the reader chose not to answer
  editing: Record<number, Editing>; // by message
  runAnswerDrafts: Record<string, { text: string; askEventId: number }>; // typed inline answers for waiting runs, surviving temporary row unmounts
  offline: boolean; // the connection has been gone long enough to say so
  offlineUpdated: string; // non-empty ISO time when viewing cached offline data (nothing looks live)
  bootRev: number; // increments when boot config (presets, dictation) is hydrated after offline start
  toast: Toast | null;
  jump: Jump | null;
  slugTaken: Record<string, string>; // by archived bot, why it could not come back under its own short name
}

/** Chats kept on the page: switching back to one is instant, and its MCP Apps are not loaded again. */
const PANES = 5;
const OFFLINE_AFTER_MS = 4000;
/** A page opened from this device says that it is offline once the server has said nothing at all for this long. */
const SILENT_MS = 15_000;
const TOAST_MS = 6000;
/** One with a button leaves time to reach it; it also waits while it is pointed at or used (holdToast). */
const TOAST_ACTION_MS = 20_000;
/** A row settled here stays away this long: what the server sends meanwhile may be from before. */
const SETTLED_MS = 10_000;
/** A sent message should come back on the stream; past this, the stream is asked again from before it. */
const ECHO_MS = 3000;

/** This long after the page is shown again, what a new connection brings still came while it was away. */
const WOKEN_MS = 30_000;
/** An older page that has not come by then failed. */
const OLDER_MS = 20_000;
/** A message gone to whose answer was cut off is asked for once more after this: a phone that changes networks drops what it was asking. */
const AGAIN_MS = 500;

const CHAT_EVENTS = ["bot", "turns", "starts", "history", "kept", "message", "edited", "removed", "stops", "cards", "activity", "ready"] as const;

export interface EngineDeps {
  boot: BotsNextBoot;
  local?: KeyValue;
  session?: KeyValue;
  locks?: Locks;
  fileStore?: OutboxFileStore;
  offlineSnapshot?: OfflineSnapshot;
  online?: boolean; // the snapshot was opened to be quick, not for want of a connection
  stale?: boolean; // the page is of an older version: boot has defaults for what it lacked (boot.ts)
}

/** asks is what a thread's waiting goals ask: another question makes it another string. */
function asks(t: ThreadState | undefined, threadId: string): string {
  return JSON.stringify(waitingHere(t, threadId).map((g) => [g.id, g.question]));
}

/**
 * answerTo is the goal that a message sent in the thread now answers: the one picked, else the last
 * that asked there, else none, also once the reader has declined to answer what is asked. A post of the
 * main chat is answered only when picked: words just typed may be about anything, and the bot sees what is open.
 */
export function answerTo(s: AppState, threadId: string): GoalRef | null {
  const t = s.threads[threadId];
  const sent = new Set(s.outbox.filter((m) => m.threadId === threadId && m.status !== "failed").map((m) => m.postId ?? m.goalId));
  const waits: GoalRef[] = waitingHere(t, threadId).filter((g) => !sent.has(g.id));
  const picked = s.answering[threadId];
  if (picked && !sent.has(picked.id) && (!t?.ready || waits.some((g) => g.id === picked.id) || (picked.post && openPosts(t).some((p) => p.id === picked.id)))) return picked;
  const d = s.declined[threadId];
  return d === "" || d === asks(t, threadId) ? null : (waits[0] ?? null);
}

/**
 * openReplies are the thread's quick replies, and what a tap on one answers: the post that asks, the goal whose round
 * asked, or neither (to is empty). None when the box now answers something else (answerTo): a tap and typed words never
 * go to different questions.
 */
export function openReplies(s: AppState, threadId: string): (QuickReplies & { to: { postId?: string; goalId?: string } }) | null {
  const t = s.threads[threadId];
  const open = quickReplies(t, s.outbox);
  if (!open) return null;
  const { post, goalId } = open.message;
  const box = answerTo(s, threadId);
  if (post) return !box || box.id === post.id ? { ...open, to: { postId: post.id } } : null;
  const waits = goalId && waitingHere(t, threadId).some((g) => g.id === goalId) ? goalId : "";
  if ((box?.id ?? "") !== waits) return null;
  return { ...open, to: waits ? { goalId: waits } : {} };
}

/** Chat is the shown thread's stream. */
interface Chat {
  botId: string;
  threadId: string;
  live: Live;
  opening: ThreadState | null; // not shown yet: its first messages are still coming
  held: boolean; // opening is all here but for the older messages it opens at
  catching: boolean; // the connection has not said ready yet
  replacingTail?: boolean; // jumpToLatest online: keep current messages shown until fresh tail arrives
  entry: "link" | "back" | ""; // how the reader came, until it is ready
  linked: number; // the message a link names, until the chat is there
  awayId: number; // the first message that came while the page was away
  shownLink: number; // the message a link names, once the saved copy was opened at it
  moved: boolean; // the reader has scrolled in the saved copy, or sent something
  lacksPlace: boolean; // the saved copy does not go back to where the reader was
  copy: BotStreamMessage[]; // the saved copy that the stream was told the page has
  goes: number; // counts where the reader asked to go: an answer to an earlier one is dropped
}

export class Engine {
  readonly store: Store<AppState>;
  readonly router: Router;
  readonly outbox: Outbox;
  readonly drafts: Drafts;
  readonly places: ScrollPlaces;
  readonly haptics: Haptics;
  readonly openings: Openings;
  boot: BotsNextBoot;

  private readonly tab: Tab;
  private bots: Set<string>; // the signed-in account's, when the page loaded
  private readonly cache: OfflineCache;
  private readonly ahead: Ahead;
  private accountId: string;
  private streamDown: boolean;
  private needsBootHydration: boolean;
  private stale: boolean; // its bots are not known to be all, so no words are dropped for want of theirs
  private confirmed: boolean; // the server has said whose page this is; until then nothing is saved for later
  private fromDevice: OfflineSnapshot | null; // what the page was opened with from this device, until the server is heard
  private hydrating: Promise<void> | null = null; // it is asking the server
  private heard = false; // the roster's stream has sent the bots
  private roster: Live | null = null;
  private chat: Chat | null = null;
  private linkedTo = 0; // the message the address names, once gone to
  private awayUntil = 0;
  private readonly paging = new Map<string, Promise<void>>(); // older messages being loaded, by thread
  private readonly pagingNewer = new Map<string, Promise<void>>(); // newer messages being loaded, by thread
  private resumeFrom = 0; // where the chat's stream resumes, when before its last message
  private lastBeat = Date.now();
  private threadAsks = 0;
  private readonly threadsShown: Record<string, number> = {}; // which ask each bot's list is the answer to
  private readonly unread = new Set<string>(); // bots to mark read once in view
  private readonly reachedUnread = new Set<string>(); // threads where the reader reached the end after jumping to an older message
  private offlineTimer: ReturnType<typeof setTimeout> | undefined;
  private toastTimer: ReturnType<typeof setTimeout> | undefined;
  private readonly cleanups: (() => void)[] = [];
  private silentNav = false;
  private readonly returning = new Map<string, Promise<boolean>>(); // bots being brought back
  private shownBot = ""; // the id of the bot the address names

  constructor(deps: EngineDeps) {
    this.boot = deps.boot;
    const local = deps.local ?? browserStore(() => localStorage);
    const session = deps.session ?? browserStore(() => sessionStorage);
    this.tab = new Tab(local, session, deps.locks);
    this.cache = new OfflineCache(local);
    this.accountId = deps.boot.account || deps.offlineSnapshot?.accountId || "";
    this.openings = new Openings(local, this.accountId);
    this.ahead = new Ahead({
      cache: this.cache,
      account: () => (this.confirmed ? this.accountId : ""),
      bots: () => this.store.get().roster,
      open: () => this.chat?.threadId ?? "",
      free: () => this.heard && !this.streamDown && !this.chat?.catching,
    });
    this.streamDown = Boolean(deps.offlineSnapshot);
    this.stale = Boolean(deps.stale) || Boolean(deps.offlineSnapshot);
    this.confirmed = !deps.offlineSnapshot;
    this.fromDevice = (deps.online && deps.offlineSnapshot) || null;
    this.needsBootHydration = this.stale;
    const fileStore = deps.fileStore ?? (deps.local ? undefined : indexedDBFileStore());
    this.drafts = new Drafts(
      this.tab.entries<Draft>("draft"),
      () => this.say("Storage is full — your draft is not saved on this device if you close the app.", true),
      fileStore,
    );
    this.places = new ScrollPlaces(session);
    this.haptics = new Haptics({ session });
    this.outbox = new Outbox({
      stored: this.tab.entries<OutMessage>("out"),
      changed: (outbox) => this.store?.set({ outbox }),
      started: (m) => this.haptics.once(`send:${m.clientId}`, "tick"),
      failed: (m) => this.haptics.once(`send:${m.clientId}`, "reject"),
      posted: (m) => this.expectEcho(m),
      mine: () => this.mine(),
      fileStore,
      uploadFile: uploadBlob,
      storageFull: () => this.say("Storage is full — this message is not saved on this device if you close the app.", true),
    });
    this.bots = new Set(deps.boot.roster.bots.map((b) => b.id));
    if (!this.stale) this.keepBots();
    if (!deps.offlineSnapshot && this.accountId) {
      // Wipe any other account's cached chats immediately, then schedule the new roster write on idle.
      this.cache.ensureAccount(this.accountId);
      this.cache.scheduleRoster(this.accountId, deps.boot.roster.bots);
    }
    this.router = new Router((_, popped, prev, how) => this.routed(popped, prev, how));
    this.store = new Store<AppState>({
      route: this.router.route,
      roster: deps.boot.roster.bots,
      needs: deps.boot.needs,
      needsAll: false,
      needsOlder: false,
      settled: {},
      threads: deps.offlineSnapshot?.threads ?? {},
      threadLists: {},
      listedFor: {},
      panes: [],
      outbox: this.outbox.all(),
      answering: {},
      declined: {},
      editing: {},
      runAnswerDrafts: {},
      offline: Boolean(deps.offlineSnapshot) && !deps.online,
      offlineUpdated: deps.online ? "" : (deps.offlineSnapshot?.savedAt ?? ""),
      bootRev: 0,
      toast: null,
      jump: null,
      slugTaken: {},
    });
  }

  start(): void {
    this.roster = openLive<BotRosterSSEEventMap>({
      url: () => "/api/bots/stream",
      events: ["roster", "needs", "ready", "ping"],
      on: {
        roster: ({ bots }) => {
          this.heard = true;
          this.listed(bots);
        },
        needs: (needs) => {
          this.store.set({ needs });
          this.badge();
        },
        ping: () => {},
      },
      connected: (up) => this.connected(up),
      failing: () => void this.checkSignedIn(),
      maxWaitMs: () => (document.visibilityState === "visible" && this.outbox.hasWaiting() ? 5000 : 15_000),
    });
    this.cleanups.push(subscribeOfflineClear(() => {
      this.cache.disable();
      if (!this.confirmed) this.vanish(); // nobody has said yet that these are the reader's
    }));
    this.listen(document, "visibilitychange", () => this.awake());
    this.listen(window, "focus", () => {
      this.outbox.flush(true, { abortInFlight: true, minAgeMs: 1500 });
      this.markRead();
    });
    this.listen(window, "online", () => {
      this.reconnect();
      this.outbox.flush(true, { abortInFlight: true });
    });
    this.listen(window, "pageshow", (e) => {
      if (!(e as PageTransitionEvent).persisted) return;
      this.tab.shown();
      this.reconnect();
      this.outbox.flush(true, { abortInFlight: true });
    });
    this.listen(window, "pagehide", () => {
      this.openings.closing();
      this.places.save();
      this.cache.flush();
      this.tab.hidden();
    });
    if (this.confirmed) this.cleanups.push(warmOfflineShell()); // else sw.js has seen to it, or cannot
    if (navigator.serviceWorker) this.listen(navigator.serviceWorker, "message", (e) => this.asked(e as MessageEvent));
    const watch = setInterval(() => this.checkAlive(), this.boot.pingMs);
    this.cleanups.push(() => clearInterval(watch));
    this.routed();
    setTimeout(() => this.openings.send());
    if (this.fromDevice) {
      const silent = setTimeout(() => this.unreachable(), SILENT_MS);
      this.cleanups.push(() => clearTimeout(silent));
      void this.hydrateBoot();
    }
    if (!this.stale || !this.confirmed) void this.adopt().catch(() => {}); // it stays where it is, for the next tab
  }

  /** asked goes where sw.js says a tapped notification leads, and answers once there; it cannot to a bot it does not know. */
  private asked(e: MessageEvent): void {
    const d = e.data as { type?: string; path?: string } | null;
    if (d?.type !== "open" || !d.path) return;
    const url = new URL(d.path, location.origin);
    if (url.origin !== location.origin || (url.pathname !== BASE && !url.pathname.startsWith(`${BASE}/`))) return;
    const to = parseRoute(url);
    const bot = this.botOf(to.bot);
    if (to.bot && !bot) return;
    const here = this.chat;
    if (to.message) this.linkedTo = 0; // tapping a notification always jumps to its message
    leaveLightbox(); // it would cover what the notification is about
    this.silentNav = true;
    try {
      this.router.go(to);
    } finally {
      this.silentNav = false;
    }
    // the chat was open already: it still goes to what is new
    if (here && here === this.chat && bot && !to.message && here.threadId === (to.thread || bot.defaultThreadId)) {
      const t = this.threadOf(here.threadId);
      this.goTo(here, 0);
      if (here.held) this.show(here); // it was not shown yet: it opens at what is new
      else if (here.awayId) this.publish(here.threadId, openAt(t, here.awayId, true));
      else if (!here.entry || !here.catching) {
        here.entry = "link";
        if (!here.catching) here.live.reopen();
      }
    }
    e.ports[0]?.postMessage(true);
  }

  /** keepBots drops what was written to bots the signed-in account does not have. */
  private keepBots(): void {
    this.outbox.keepBots(this.bots);
    this.drafts.keepBots(this.bots);
  }

  /** listed: these are the account's bots now. */
  private listed(roster: BotRosterRow[], needs = this.store.get().needs): void {
    this.store.set({ roster, needs });
    if (this.accountId && this.confirmed) this.cache.scheduleRoster(this.accountId, roster);
    this.badge();
    this.readdress();
    this.routed(); // the bot shown may be new here
    this.ahead.soon();
  }

  /** save keeps a live chat on this device, to open from next time. */
  private save(botId: string, threadId: string, t: ThreadState): void {
    if (this.accountId && this.confirmed) this.cache.scheduleThread(this.accountId, botId, threadId, t, this.store.get().roster.find((b) => b.id === botId)?.lastMessageAt ?? "");
  }

  /** mine is once the server has said that this page is its reader's: with another account signed in, nothing the first one wrote is sent. */
  private async mine(): Promise<void> {
    if (!this.confirmed) await this.hydrating;
    if (!this.confirmed) throw new NetworkError(); // it waits, and goes out once that is known
  }

  /** vanish takes all that is shown off the page, which is about to go: it is not this reader's to see. */
  private vanish(): void {
    this.openings.stop();
    document.getElementById("bots-next")?.style.setProperty("visibility", "hidden");
  }

  /** unreachable: the server the page was opened without waiting for cannot be reached, so it says what it is: a copy. */
  private unreachable(): void {
    if (!this.fromDevice) return;
    this.store.set({ offline: true, offlineUpdated: this.fromDevice.savedAt });
    this.fromDevice = null;
  }

  /** adopt takes over what tabs that are closed had not sent, and the drafts in them. What is for a bot that is not known stays there while the bots may not be all. */
  private async adopt(): Promise<void> {
    await this.tab.adopt<OutMessage>("out", (_, m) => {
      if (!this.bots.has(m.botId)) return !this.stale;
      this.outbox.adopt(m);
      return true;
    });
    await this.tab.adopt<Draft>("draft", (threadId, d) => {
      if (!this.bots.has(d.botId)) return !this.stale;
      const taken = this.drafts.adopt(threadId, d);
      if (taken) window.dispatchEvent(new CustomEvent("bots-next:draft", { detail: { threadId } }));
      return taken;
    });
  }

  stop(): void {
    this.openings.stop();
    this.ahead.close();
    for (const fn of this.cleanups.splice(0)) fn();
    clearTimeout(this.offlineTimer);
    clearTimeout(this.toastTimer);
    this.roster?.close();
    this.chat?.live.close();
    this.chat = null;
    this.router.close();
    this.cache.flush();
    this.outbox.close();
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

  /** readdress keeps the shown bot shown when its address changes: it was archived, brought back or renamed, here or elsewhere. */
  private readdress(): void {
    const { route } = this.router;
    const bot = this.store.get().roster.find((b) => b.id === this.shownBot);
    if (route.bot && bot && Engine.refOf(bot) !== route.bot) this.router.go({ ...route, bot: Engine.refOf(bot) }, "replace");
  }

  private routed(popped = false, prev?: Route, how?: "push" | "replace"): void {
    const route = this.router.route;
    const bot = this.botOf(route.bot);
    this.shownBot = bot?.id ?? "";
    if (prev) this.openings.navigated();
    if (this.store.get().route !== route) this.store.set({ route });
    if (!bot) {
      this.follow("", "");
      this.openings.show("");
      return;
    }
    const threadId = route.thread || bot.defaultThreadId;
    if (how === "push" && !this.silentNav && prev && (route.bot !== prev.bot || route.thread !== prev.thread)) {
      this.haptics.play("tick");
    }
    const s = this.store.get();
    const last = s.panes[s.panes.length - 1];
    if (last?.threadId !== threadId) {
      this.store.set({
        panes: [...s.panes.filter((p) => p.threadId !== threadId), { botId: bot.id, threadId }].slice(-PANES),
        threads: s.threads[threadId] ? s.threads : { ...s.threads, [threadId]: emptyThread() },
      });
    }
    this.follow(bot.id, threadId, popped ? "back" : "link", popped ? 0 : route.message);
    const t = this.store.get().threads[threadId];
    this.openings.show(route.page ? "" : threadId, t?.ready ? "memory" : t?.updating && t.messages.length ? "saved" : "stream");
    this.markRead(); // a living page that covered the chat may have closed
  }

  /** follow keeps the shown thread's stream open, and only that one: the rest catch up when shown. */
  private follow(botId: string, threadId: string, entry: Chat["entry"] = "", linked = 0): void {
    if ((this.chat?.threadId ?? "") === threadId) {
      if (this.chat && linked && linked !== this.linkedTo) {
        this.goTo(this.chat, linked);
        if (!this.chat.catching) {
          const t = this.threadOf(threadId);
          if (!t.windowed && linked > lastMessageId(t)) this.chat.live.reopen();
          else if (t.windowed && linked > t.lastId) this.leaveWindow(botId, threadId);
          else this.reach(this.chat, t, linked);
        }
      }
      return;
    }
    this.linkedTo = linked;
    this.reachedUnread.delete(threadId);
    this.chat?.live.close();
    this.chat = null;
    this.jump(null);
    this.resumeFrom = 0;
    this.places.save();
    this.ahead.hold();
    if (!threadId) {
      this.ahead.soon();
      return;
    }
    // Opening a chat normally (not via ?message=) or for a message past a stale historical window
    // must leave that window so notifications for new messages open the live chat.
    const prev = this.store.get().threads[threadId];
    if (prev?.windowed && (!linked || linked > lastMessageId(prev))) {
      this.store.set({ threads: { ...this.store.get().threads, [threadId]: emptyThread() } });
    }
    this.unread.add(botId);
    const chat: Chat = { botId, threadId, live: { reopen: () => {}, close: () => {} }, opening: null, held: false, catching: true, entry, linked, awayId: 0, shownLink: 0, moved: false, lacksPlace: false, copy: [], goes: 0 };
    this.chat = chat;
    this.showCached(chat);
    if (linked && chat.shownLink !== linked) this.jump({ threadId, id: linked, failed: false });
    chat.live = openLive<BotSSEEventMap>({
      url: () => this.streamURL(botId, threadId),
      events: CHAT_EVENTS,
      on: Object.fromEntries(
        CHAT_EVENTS.map((name) => [name, (data: never) => this.received(botId, threadId, name, data)]),
      ),
      connected: (up) => this.connected(up),
      failing: () => {
        this.openings.end("failed");
        void this.checkSignedIn();
      },
    });
    void this.loadThreads(botId, threadId);
  }

  /** drawn: the chat's messages, or that it has none, are in the page now (ChatPane). */
  drawn(threadId: string): void {
    const chat = this.chat?.threadId === threadId ? this.chat : null;
    this.openings.drawn(threadId, chat !== null && !chat.catching && !chat.opening);
  }

  /**
   * showCached shows a chat's saved copy at once, until its stream has sent what there is. The stream is
   * told what is in the copy (haveOf) and sends the rest, and says which of the copy is still so: what
   * replaces it is as whole, and as new, as if there were no copy;
   * until then nothing counts as read (markRead).
   */
  private showCached(chat: Chat): void {
    const cur = this.store.get().threads[chat.threadId];
    if (cur?.ready) return;
    let t = cur?.updating ? cur : this.cache.loadThread(this.accountId, chat.botId, chat.threadId);
    if (!t) return;
    if (chat.linked && t.messages.some((m) => m.id === chat.linked)) {
      t = openAt(t, chat.linked, true, true);
      chat.shownLink = chat.linked;
    }
    const place = this.places.get(chat.threadId);
    const id = place.end ? 0 : (place.id ?? 0);
    chat.lacksPlace = id > 0 && !t.messages.some((m) => m.id === id);
    this.showCopy(chat, t);
  }

  /** showCopy shows the saved copy t until the stream, opened after this, is ready. */
  private showCopy(chat: Chat, t: ThreadState): void {
    chat.catching = true;
    chat.opening = { ...emptyThread(), open: t.open, pagedBefore: t.pagedBefore };
    this.store.set({ threads: { ...this.store.get().threads, [chat.threadId]: t } });
  }

  private streamURL(botId: string, threadId: string): string {
    if (this.chat?.replacingTail) {
      this.resumeFrom = 0;
      this.chat.catching = true;
      return `/api/bots/${encodeURIComponent(botId)}/stream?${new URLSearchParams({ thread: threadId }).toString()}`;
    }
    const cur = this.store.get().threads[threadId];
    const t = cur && !cur.updating ? cur : emptyThread();
    const last = t.windowed ? Math.max(t.lastId, lastMessageId(t)) : lastMessageId(t);
    const after = this.resumeFrom > 0 ? Math.min(this.resumeFrom, last) : last;
    this.resumeFrom = 0;
    const q = new URLSearchParams({ thread: threadId });
    if (this.chat) {
      this.chat.catching = true;
      this.chat.copy = cur?.updating && after <= 0 ? cur.messages : [];
      const have = cur && this.chat.copy.length ? haveOf(cur) : "";
      if (have) q.set("have", have);
    }
    if (after > 0) {
      q.set("after_event_id", String(after));
      q.set("cards", "all"); // cards captured while away
    }
    return `/api/bots/${encodeURIComponent(botId)}/stream?${q.toString()}`;
  }

  private received<K extends keyof BotSSEEventMap>(botId: string, threadId: string, name: K, data: BotSSEEventMap[K]): void {
    const chat = this.chat;
    if (!chat) return;
    const replacing = chat.replacingTail;
    const was = replacing ? (chat.opening ?? emptyThread()) : this.threadOf(threadId);
    let next = applyEvent(was, threadId, name, data, chat.copy);
    if (name === "ready") {
      chat.catching = false;
      this.ahead.soon();
      chat.held = false; // what it was held back for may have been left meanwhile
      if (this.store.get().declined[threadId] === "") {
        this.store.set({ declined: { ...this.store.get().declined, [threadId]: asks(next, threadId) } });
      }
      if (replacing) {
        chat.replacingTail = false;
      }
      if (replacing && !chat.linked) {
        chat.entry = "";
        chat.moved = false;
        const cur = this.store.get().threads[threadId] ?? emptyThread();
        next = { ...next, open: openEnd(cur).open };
        this.publish(threadId, next);
        if (next.ready && !next.windowed) this.save(botId, threadId, next);
        return;
      }
      const reach = this.openingAt(chat, next);
      const first = next.messages[0]?.id ?? 0;
      const last = lastMessageId(next);
      const outside = reach > 0 && ((reach < first && hasOlder(next)) || (next.windowed && reach > last));
      if (outside) {
        // it opens at a message outside the loaded range: load a window around it before showing
        chat.held = !was.ready;
        this.publish(threadId, next);
        this.reach(chat, next, reach);
        return;
      }
      next = this.opened(chat, next);
    } else if (name === "message" && was.ready && next !== was && !chat.linked && (chat.entry || this.away(chat)) && next.messages.some((m) => m.id === next.unreadId)) {
      next = this.opened(chat, next, true);
    }
    this.publish(threadId, next);
    if (next.ready && !next.windowed && (name === "ready" || name === "message" || name === "edited" || name === "removed" || name === "stops")) this.save(botId, threadId, next);
    if (name === "ready") this.markRead();
    if (name === "removed") this.wasRemoved(threadId, data as BotSSEEventMap["removed"]);
    if (name === "message") {
      const m = data as BotSSEEventMap["message"];
      if (m.clientMessageId && !chat.opening) this.outbox.arrived(m.clientMessageId); // else once it shows (publish)
      if (m.role === "bot") {
        this.unread.add(botId);
        this.markRead();
      }
    }
  }

  /** reach opens the chat at message id once it (and for a link, a window around it) is here. */
  private reach(chat: Chat, t: ThreadState, id: number): void {
    const { entry, linked } = chat;
    const first = t.messages[0]?.id ?? 0;
    const last = lastMessageId(t);
    const inRange = first > 0 && first <= id && id <= last;
    const go = ++chat.goes;
    const load = inRange ? null : linked ? this.loadAround(chat, id) : id < first ? this.loadOlder(chat.botId, chat.threadId, id) : null;
    const there = (came: boolean | void): void => {
      if (this.chat !== chat || chat.goes !== go) return; // they went elsewhere meanwhile
      chat.entry = entry;
      if (came === false) chat.linked = 0; // the chat opens, or stays, as it would without the link
      this.show(chat);
      if (came === false) this.jump({ threadId: chat.threadId, id, failed: true });
    };
    if (load) void load.then(there);
    else there();
  }

  /** show shows what was held back of the chat, opened where it goes. */
  private show(chat: Chat): void {
    chat.held = false;
    let t = this.threadOf(chat.threadId);
    // messages loaded under a saved copy keep the row keys they had in it
    const copy = this.store.get().threads[chat.threadId];
    if (copy?.updating && !t.windowed) t = { ...t, pagedBefore: copy.pagedBefore };
    this.publish(chat.threadId, this.opened(chat, t));
    this.markRead();
  }

  /** jump says which message the chat goes to, or that it did not come; null: none. */
  jump(jump: Jump | null): void {
    if (this.store.get().jump !== jump) this.store.set({ jump });
  }

  /** goTo notes that the reader now goes to message id, or 0: not to one. What they were on the way to no longer counts. */
  private goTo(chat: Chat, id: number): void {
    chat.goes++;
    chat.linked = id;
    chat.shownLink = 0;
    this.jump(id ? { threadId: chat.threadId, id, failed: false } : null);
    if (!id) return;
    this.linkedTo = id;
    this.reachedUnread.delete(chat.threadId);
  }

  /** jumpToMessage jumps to message id in the currently shown thread (even if already on that route). */
  jumpToMessage(botId: string, threadId: string, id: number): void {
    if (!id || this.chat?.threadId !== threadId || this.chat.botId !== botId) return;
    this.goTo(this.chat, id);
    if (!this.chat.catching) this.reach(this.chat, this.threadOf(threadId), id);
  }

  /** loadAround loads a window of messages centered on around (older + target + newer), and answers whether they came. */
  private async loadAround(chat: Chat, around: number, again = true): Promise<boolean> {
    const { botId, threadId, goes } = chat;
    const current = (): boolean => this.chat === chat && chat.goes === goes;
    const asked = Date.now();
    try {
      const { messages, firstId, lastId, unreadId } = await aroundPage(botId, threadId, around);
      if (messages.length && current()) this.publish(threadId, withWindow(this.threadOf(threadId), messages, firstId, lastId, unreadId));
      return messages.length > 0;
    } catch {
      void this.checkSignedIn();
      if (!again || Date.now() - asked >= OLDER_MS) return false;
      await new Promise((r) => setTimeout(r, AGAIN_MS));
      return current() && this.loadAround(chat, around, false);
    }
  }

  /** loadNewer loads the next page of newer messages below a historical window. */
  loadNewer(botId: string, threadId: string): Promise<void> {
    const going = this.pagingNewer.get(threadId);
    if (going) return going;
    const t = this.threadOf(threadId);
    const after = lastMessageId(t);
    if (!hasNewer(t) || after <= 0) return Promise.resolve();
    this.publish(threadId, { ...t, newer: "loading" });
    const run = newerPage(botId, threadId, after).then(
      ({ messages, lastId }) => {
        this.pagingNewer.delete(threadId);
        const updated = withNewer(this.threadOf(threadId), after, messages, lastId);
        this.publish(threadId, updated);
        if (!updated.windowed && updated.ready) this.save(botId, threadId, updated);
      },
      () => {
        this.pagingNewer.delete(threadId);
        this.publish(threadId, { ...this.threadOf(threadId), newer: "failed" });
        void this.checkSignedIn();
      },
    );
    this.pagingNewer.set(threadId, run);
    return run;
  }

  private isOffline(): boolean {
    const s = this.store.get();
    return s.offline || s.offlineUpdated !== "" || (typeof navigator !== "undefined" && !navigator.onLine);
  }

  /** jumpToLatest goes to the end of the chat: what the reader was still on the way to no longer counts. */
  jumpToLatest(botId: string, threadId: string, forSend = false): void {
    const chat = this.chat;
    if (chat?.threadId !== threadId || chat.botId !== botId) return;
    this.goTo(chat, 0);
    if (chat.catching || chat.held) chat.moved = true; // what is new does not move them either
    else chat.entry = "";
    if (chat.held) this.show(chat);
    this.leaveWindow(botId, threadId, forSend);
  }

  /**
   * leaveWindow leaves a historical window and restores the cached or live tail without ever emptying the chat,
   * scrolling to the end. What was in the window keeps its row (pagedBefore), and stays as the live chat had it,
   * so a card in it that someone is typing in is not drawn again.
   */
  private leaveWindow(botId: string, threadId: string, forSend = false): void {
    const t = this.threadOf(threadId);
    if (!t.windowed || this.chat?.threadId !== threadId || this.chat.botId !== botId) return;
    const cached = this.cache.loadThread(this.accountId, botId, threadId);
    if (cached) {
      const live = new Map(t.messages.map((m) => [m.id, m]));
      this.showCopy(this.chat, { ...cached, messages: cached.messages.map((m) => live.get(m.id) ?? m), open: openEnd(t).open, pagedBefore: t.pagedBefore });
      this.resumeFrom = 0;
      this.chat.live.reopen();
      return;
    }
    if (this.isOffline()) {
      if (forSend) {
        this.publish(threadId, openEnd({ ...t, windowed: false, windowHasNew: false, newer: "" }));
      } else {
        this.say("Offline: latest messages need a connection.");
      }
      return;
    }
    this.chat.replacingTail = true;
    this.chat.opening = { ...emptyThread(), pagedBefore: t.pagedBefore };
    this.resumeFrom = 0;
    this.chat.live.reopen();
  }

  /** reachedTail notes that the reader scrolled to the live end of a thread, so any unread messages there now count as read. */
  reachedTail(botId: string, threadId: string): void {
    if (this.chat?.threadId !== threadId || this.chat.botId !== botId) return;
    if (this.store.get().threads[threadId]?.updating) return; // the end of a saved copy is not the chat's
    const t = this.threadOf(threadId);
    if (t.windowed) return;
    if (this.reachedUnread.has(threadId)) return;
    this.reachedUnread.add(threadId);
    this.markRead();
  }

  /**
   * placed notes where a chat is scrolled to. A reader who scrolled in a saved copy is not moved by
   * what replaces it; one who did not goes back to where they were, when the copy lacked that.
   */
  placed(threadId: string, place: ScrollPlace, byReader: boolean): void {
    const chat = this.chat?.threadId === threadId && this.store.get().threads[threadId]?.updating ? this.chat : null;
    if (chat && byReader) chat.moved = true;
    if (!chat?.lacksPlace || chat.moved) this.places.set(threadId, place);
  }

  /** threadOf is the thread as it is now, also while its first messages are still coming. */
  private threadOf(threadId: string): ThreadState {
    return (this.chat?.threadId === threadId ? this.chat.opening : null) ?? this.store.get().threads[threadId] ?? emptyThread();
  }

  /** publish shows the thread as t. A chat's first messages come one by one: they show together, once all are here. */
  private publish(threadId: string, t: ThreadState): void {
    const waited = this.chat?.threadId === threadId && this.chat.opening !== null;
    if (this.chat?.threadId === threadId) {
      const wait = this.chat.held || this.chat.replacingTail || !t.ready;
      this.chat.opening = wait ? t : null;
      if (wait) return;
    }
    const { threads } = this.store.get();
    if (threads[threadId] !== t) this.store.set({ threads: { ...threads, [threadId]: t } });
    if (waited) for (const m of t.messages) if (m.clientMessageId) this.outbox.arrived(m.clientMessageId);
  }

  /** away: what comes now came while the reader was not looking. */
  private away(chat: Chat): boolean {
    return document.visibilityState !== "visible" || this.store.get().route.page !== "" || (chat.catching && Date.now() < this.awayUntil);
  }

  /** openingAt is the message the chat opens at: the first unread one, else where the reader was; 0 for its end. */
  private openingAt(chat: Chat, t: ThreadState): number {
    if (chat.linked) return chat.linked;
    const place = this.places.get(chat.threadId);
    const was = place.end ? 0 : (place.id ?? 0);
    if (!chat.entry) return this.woken() ? t.unreadId : 0;
    if (chat.moved) return was;
    return t.unreadId && (chat.entry === "link" || place.end) ? t.unreadId : was;
  }

  private woken(): boolean {
    return Date.now() < this.awayUntil;
  }

  /**
   * opened puts the "New" line above the first unread message, and goes there: when the reader
   * opened the chat, or was at its end when the page went away. Going back, or away from the middle
   * of the chat, keeps their place; a chat being read is left alone.
   */
  private opened(chat: Chat, t: ThreadState, away = this.woken()): ThreadState {
    const { entry, linked, shownLink } = chat;
    const place = this.places.get(chat.threadId);
    const stay = chat.moved;
    const back = chat.lacksPlace && !chat.moved;
    if (!chat.catching) {
      chat.entry = "";
      chat.linked = 0;
      chat.shownLink = 0;
      chat.moved = false;
      chat.lacksPlace = false;
    }
    if (linked) {
      // all is here now: a linked message that is not was deleted, or never was in this chat
      const lost = !chat.catching && !t.messages.some((m) => m.id === linked);
      this.jump(lost ? { threadId: chat.threadId, id: linked, failed: true } : null);
      return linked === shownLink && !t.windowed ? t : openAt(t, linked, true, true);
    }
    if (!entry && !away) return t;
    if (back && !(t.unreadId && entry === "link")) return { ...t, open: { ...openAt(t, t.unreadId, false).open, back } };
    if (!t.unreadId) return entry && t.open.id ? openAt(t, 0, false) : t;
    if (!entry) {
      if (t.open.id === t.unreadId) return t;
      chat.awayId = t.unreadId;
    }
    return openAt(t, t.unreadId, !stay && (entry === "link" || place.end));
  }

  /** loadOlder loads the messages before the oldest here, back to message through if given. */
  loadOlder(botId: string, threadId: string, through = 0): Promise<void> {
    const going = this.paging.get(threadId);
    if (going) return through ? going.then(() => this.loadOlder(botId, threadId, through)) : going;
    const t = this.threadOf(threadId);
    const before = t.messages[0]?.id ?? 0;
    if (!hasOlder(t) || before <= through || (through && t.older === "failed")) return Promise.resolve();
    this.publish(threadId, { ...t, older: "loading" });
    let more = false;
    const run = olderPage(botId, threadId, before, through).then(
      ({ messages, firstId }) => {
        this.paging.delete(threadId); // showing these may ask for the next
        more = through > 0 && messages.length > 0;
        this.publish(threadId, { ...withOlder(this.threadOf(threadId), before, messages, messages.length || through ? firstId : before), older: "" });
      },
      () => {
        this.paging.delete(threadId);
        this.publish(threadId, { ...this.threadOf(threadId), older: "failed" });
        void this.checkSignedIn();
      },
    );
    this.paging.set(threadId, run);
    return run.then(() => (more ? this.loadOlder(botId, threadId, through) : undefined));
  }

  // --- staying connected

  private connected(up: boolean): void {
    if (up) {
      this.lastBeat = Date.now();
      clearTimeout(this.offlineTimer);
      this.offlineTimer = undefined;
      const reconnected = this.streamDown;
      this.streamDown = false;
      this.fromDevice = null;
      const s = this.store.get();
      if (s.offline || s.offlineUpdated) this.store.set({ offline: false, offlineUpdated: "" });
      if (reconnected) {
        this.outbox.flush(true, { abortInFlight: true });
        this.openings.send();
      }
      if (this.needsBootHydration) void this.hydrateBoot();
      return;
    }
    this.streamDown = true;
    this.offlineTimer ??= setTimeout(() => {
      this.offlineTimer = undefined;
      // a page opened from the device has asked the server for more, which fails at once when it is away: until
      // then it is only slow, whatever becomes of one stream
      if (!this.fromDevice) this.store.set({ offline: true });
    }, OFFLINE_AFTER_MS);
  }

  /**
   * hydrateBoot fetches what the server's page says (whose it is, the bots, presets, dictation): for an app
   * opened from this device behind what it shows, or once connected, and for one of an older page once connected.
   */
  private hydrateBoot(): Promise<void> {
    this.needsBootHydration = false;
    return (this.hydrating = this.hydrate());
  }

  private async hydrate(): Promise<void> {
    try {
      const res = await fetch("/bots", { credentials: "same-origin", cache: "no-store" });
      if (res.status === 401 || new URL(res.url, location.origin).pathname === "/login") {
        this.vanish();
        await clearOfflineData();
        location.href = "/login?next=" + encodeURIComponent(location.pathname + location.search);
        return;
      }
      if (!res.ok) {
        if (!res.headers.get("X-Intelligence-App")) this.unreachable(); // a proxy, for a server that is away
        this.needsBootHydration = true;
        return;
      }
      const html = await res.text();
      const doc = new DOMParser().parseFromString(html, "text/html");
      const raw = doc.getElementById("bots-next-data")?.textContent;
      if (!raw) {
        this.needsBootHydration = true;
        return;
      }
      const { boot: next, complete } = completeBoot(JSON.parse(raw));
      if (next.account && this.accountId && next.account !== this.accountId) {
        // another account signed in on this device: what is saved, and shown, is not theirs
        this.vanish();
        await clearOfflineData();
        await fromServer();
        return;
      }
      this.boot = { ...this.boot, version: next.version, account: next.account, presets: next.presets, dictation: next.dictation, pingMs: next.pingMs, outliner: next.outliner };
      if (this.stale && complete) {
        this.stale = false;
        this.bots = new Set(next.roster.bots.map((b) => b.id));
        this.keepBots();
        this.accountId ||= next.account ?? "";
        if (this.accountId) {
          this.cache.ensureAccount(this.accountId);
          this.cache.scheduleRoster(this.accountId, this.store.get().roster);
        }
        void this.adopt().catch(() => {});
      }
      if (!this.confirmed) {
        this.confirmed = true;
        this.fromDevice = null;
        if (!this.heard) this.listed(next.roster.bots, next.needs);
        const t = this.chat && this.store.get().threads[this.chat.threadId];
        if (this.chat && t?.ready && !t.windowed) this.save(this.chat.botId, this.chat.threadId, t); // it came first
        this.ahead.soon();
        this.outbox.flush(true);
      }
      this.store.set({ bootRev: this.store.get().bootRev + 1 });
      if (next.dictation && !window.dictation && !document.querySelector('script[src^="/dictation.js"]')) {
        const script = document.createElement("script");
        script.src = "/dictation.js";
        script.onload = () => this.store.set({ bootRev: this.store.get().bootRev + 1 });
        document.head.append(script);
      }
      this.cleanups.push(warmOfflineShell());
    } catch {
      this.unreachable();
      this.needsBootHydration = true;
    }
  }

  /** checkAlive runs on the periodic ping timer: reconnects dead streams without bypassing outbox backoff. */
  private checkAlive(): void {
    if (document.visibilityState !== "visible") return;
    if (Date.now() - this.lastBeat > this.boot.pingMs * 2) this.reconnect();
    this.markRead();
  }

  /** awake runs on visibilitychange: flushes cache when hidden and immediately retries waiting messages on return. */
  private awake(): void {
    if (document.visibilityState !== "visible") {
      this.openings.end("hidden");
      this.ahead.hold();
      this.places.save();
      this.cache.flush();
      if (this.chat && this.awayUntil !== Infinity) this.chat.awayId = 0;
      this.awayUntil = Infinity;
      return;
    }
    const returning = this.awayUntil === Infinity;
    if (returning) this.awayUntil = Date.now() + WOKEN_MS;
    if (Date.now() - this.lastBeat > this.boot.pingMs * 2) this.reconnect();
    if (returning) this.outbox.flush(true, { abortInFlight: true, minAgeMs: 1500 });
    this.markRead();
    this.ahead.soon();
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
      if (this.chat.catching) return this.expectEcho(m); // it may still come: asking again would start over
      this.resumeFrom = m.serverId - 1;
      this.chat.live.reopen();
    }, ECHO_MS);
  }

  // --- reading

  /**
   * markRead tells the server the shown bot is read, once its chat is in view: not under a living
   * page, not before the stream has said what was unread, and not while viewing an older message
   * before newer unread ones have been reached.
   */
  private markRead(): void {
    const chat = this.chat;
    if (!chat || chat.catching || chat.held) return;
    const { panes, route } = this.store.get();
    const active = !route.page ? panes[panes.length - 1] : undefined;
    const botId = active?.botId ?? "";
    const threadId = active?.threadId ?? "";
    if (!this.unread.has(botId) || document.visibilityState !== "visible" || !document.hasFocus()) return;
    const t = this.threadOf(threadId);
    if (t.windowed) return;
    if (t.open.linked && t.unreadId > 0 && t.open.id > 0 && t.open.id < t.unreadId && !this.reachedUnread.has(threadId)) return;
    const upTo = Math.max(t.latestId, lastMessageId(t));
    this.unread.delete(botId);
    if (!upTo) return;
    fetchJSON<BotReadResponse>("POST", `/api/bots/${encodeURIComponent(botId)}/read`, { lastReadMessageId: upTo }).catch(() => {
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
      const { threadLists, listedFor } = this.store.get();
      this.store.set({ threadLists: { ...threadLists, [botId]: rows.map(threadRow) }, listedFor: { ...listedFor, [botId]: shown } });
    } catch {
      // the menu keeps what it had
    }
  }

  // --- doing

  say(text: string, warn = false, action?: ToastAction): void {
    clearTimeout(this.toastTimer);
    this.store.set({ toast: text ? { text, warn, ...(action && { action }) } : null });
    if (text) this.holdToast(false);
  }

  /** holdToast keeps the toast while on, and lets it go in its time after. */
  holdToast(on: boolean): void {
    clearTimeout(this.toastTimer);
    const { toast } = this.store.get();
    if (toast && !on) this.toastTimer = setTimeout(() => this.store.set({ toast: null }), toast.action ? TOAST_ACTION_MS : TOAST_MS);
  }

  /** archive archives a bot, goes to the roster and offers to undo it. */
  async archive(b: BotRosterRow): Promise<void> {
    const ok = await this.attempt(() => fetchJSON("DELETE", `/api/bots/${encodeURIComponent(b.id)}`, undefined, { redirectOnUnauthorized: true }));
    if (!ok) return;
    this.router.go({}, "replace");
    const row: BotRosterRow = { ...b, archived: true, primary: false, status: "archived", label: "Archived" };
    this.patchBot(row);
    this.say(`${b.name} is archived.`, false, { label: "Undo", run: () => void this.unarchive(row) });
  }

  /**
   * unarchive brings an archived bot back as it was, under slug when it is not "". When a live bot has
   * its short name, nothing changes and its chat offers another one (slugTaken).
   */
  unarchive(b: BotRosterRow, slug = ""): Promise<boolean> {
    let on = this.returning.get(b.id); // a second tap waits for the first
    if (!on) this.returning.set(b.id, (on = this.bringBack(b, slug).finally(() => this.returning.delete(b.id))));
    return on;
  }

  private async bringBack(b: BotRosterRow, slug: string): Promise<boolean> {
    try {
      const out = await fetchJSON<BotUnarchived, BotUnarchiveRequest>("POST", `/api/bots/${encodeURIComponent(b.id)}/unarchive`, slug ? { slug } : {},
        { redirectOnUnauthorized: true });
      const { status, name } = out.bot;
      this.setTaken(b.id, "");
      this.patchBot({ ...b, name, slug: out.bot.slug, archived: false, primary: out.bot.primary, status, label: status === "paused" ? "Paused" : "Idle" });
      this.say([`${name} is back.`, ...out.notes].join(" "));
      this.haptics.play("confirm");
      return true;
    } catch (err) {
      const why = err instanceof Error ? err.message : String(err);
      this.haptics.play("reject");
      if (err instanceof APIError && (err.status === 409 || (slug && err.status === 400))) {
        this.say("");
        this.setTaken(b.id, why);
        if (this.shownBot !== b.id) this.router.go({ bot: b.id });
      } else this.say(why, true);
      return false;
    }
  }

  private setTaken(botId: string, why: string): void {
    const { [botId]: _, ...rest } = this.store.get().slugTaken;
    this.store.set({ slugTaken: why ? { ...rest, [botId]: why } : rest });
  }

  /** patchBot shows b's row as it is now, before the roster stream says so. */
  private patchBot(row: BotRosterRow): void {
    this.store.set({ roster: this.store.get().roster.map((b) => (b.id === row.id ? row : b)) });
    this.readdress();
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

  /** send posts a message: as the answer to the goal answerTo says, which the box shows. */
  send(botId: string, threadId: string, text: string, files: SendFile[], opts: { silent?: boolean } = {}): Promise<void> {
    if (this.threadOf(threadId).windowed) this.jumpToLatest(botId, threadId, true);
    const s = this.store.get();
    const goal = answerTo(s, threadId);
    const { [threadId]: _, ...answering } = s.answering;
    this.store.set({ answering });
    return this.outbox.send(botId, threadId, text, files, goal?.post ? { postId: goal.id } : goal ? { goalId: goal.id } : threadId in s.declined ? { notAnswer: true } : {}, opts);
  }

  /**
   * choose sends one of the answers that message id offers, as the reader's own ordinary message, to what asked
   * (openReplies). Only while that is the thread's open question, so never twice.
   */
  choose(botId: string, threadId: string, id: number, text: string): boolean {
    const s = this.store.get();
    const open = openReplies(s, threadId);
    if (open?.message.id !== id || !open.choices.includes(text)) return false;
    // a goal may wait here all the same, when the reader has chosen not to answer it
    const to = !open.to.postId && !open.to.goalId && waitingHere(s.threads[threadId], threadId).length ? { notAnswer: true } : open.to;
    this.outbox.send(botId, threadId, text, [], to).catch(() => {}); // the message itself says so
    return true;
  }

  // --- a message that waits

  /** wasRemoved lets go of a removed message; what the reader was changing it to goes to the box, so no words are lost. */
  private wasRemoved(threadId: string, { id, clientMessageId }: BotSSEEventMap["removed"]): void {
    if (clientMessageId) this.outbox.arrived(clientMessageId);
    const e = this.store.get().editing[id];
    if (!e) return;
    this.edit(id, null);
    this.toBox(threadId, e.text);
    this.say("That message was removed somewhere else. Your words are in the box.");
  }

  private toBox(threadId: string, text: string): void {
    window.dispatchEvent(new CustomEvent("bots-next:edit", { detail: { threadId, text } }));
  }

  /** edit keeps what the reader makes of message id, which waits; null: they are done. */
  edit(id: number, e: Editing | null): void {
    const { [id]: _, ...rest } = this.store.get().editing;
    this.store.set({ editing: e ? { ...rest, [id]: e } : rest });
  }

  private messagePath(botId: string, id: number): string {
    return `/api/bots/${encodeURIComponent(botId)}/messages/${id}`;
  }

  /** changed shows a message as the server says it is now, before the stream does. */
  private changed(m: BotStreamMessage | null | undefined): void {
    if (m?.id) this.publish(m.threadId, applyEvent(this.threadOf(m.threadId), m.threadId, "edited", m));
  }

  /** refused takes in why a message that waits was not changed; undefined for any other failure, which it says. */
  private refused(err: unknown): BotWaitingRefusal["reason"] | undefined {
    const r = err instanceof APIError && err.status === 409 ? (err.body as Partial<BotWaitingRefusal>) : null;
    this.changed(r?.current);
    if (!r?.reason) this.say(err instanceof Error ? err.message : String(err), true);
    return r?.reason;
  }

  /** saveEdit gives a message that waits its new words; its files stay. Whatever stops that, what was typed stays too. */
  async saveEdit(botId: string, m: BotStreamMessage): Promise<void> {
    const e = this.store.get().editing[m.id];
    if (!e) return;
    const { files } = splitFiles(e.was);
    const text = [e.text.trim(), files].filter(Boolean).join("\n\n");
    if (!text) return;
    try {
      if (text !== e.was) {
        this.changed(await fetchJSON<BotStreamMessage, BotWaitingEditRequest>("PUT", this.messagePath(botId, m.id), { text, expectText: e.was }, { redirectOnUnauthorized: true }));
      }
      this.edit(m.id, null);
    } catch (err) {
      if (err instanceof APIError && err.status === 404) {
        this.publish(m.threadId, applyEvent(this.threadOf(m.threadId), m.threadId, "removed", { id: m.id }));
        this.wasRemoved(m.threadId, { id: m.id });
        return;
      }
      const typed = this.store.get().editing[m.id];
      const now = err instanceof APIError ? (err.body as Partial<BotWaitingRefusal> | null)?.current?.body : undefined;
      const why = this.refused(err);
      if (why === "changed" && typed && now) this.edit(m.id, { ...typed, was: now, changed: true });
      else if (why === "heard" && typed) this.edit(m.id, { ...typed, heard: true });
    }
  }

  /** sendEdit sends what was typed as a new message, for one that the bot has already. */
  sendEdit(botId: string, m: BotStreamMessage): void {
    const text = this.store.get().editing[m.id]?.text.trim();
    this.edit(m.id, null);
    if (text) this.send(botId, m.threadId, text, []).catch(() => {}); // the message itself says so
  }

  /** removeWaiting takes back a message that waits, and offers its words for the box. */
  async removeWaiting(botId: string, m: BotStreamMessage): Promise<void> {
    try {
      await fetchJSON("DELETE", this.messagePath(botId, m.id), undefined, { redirectOnUnauthorized: true });
    } catch (err) {
      if (!(err instanceof APIError && err.status === 404)) { // else it is gone already
        if (this.refused(err)) this.say(err instanceof Error ? err.message : String(err));
        return;
      }
    }
    this.publish(m.threadId, applyEvent(this.threadOf(m.threadId), m.threadId, "removed", { id: m.id }));
    this.haptics.play("tick");
    this.say("Message removed.", false, { label: "Put it in the box", run: () => { this.toBox(m.threadId, m.body); this.say(""); } });
  }

  /** sendNow puts a message that waits into the reply under way, or says why that cannot take it. */
  async sendNow(botId: string, m: BotStreamMessage): Promise<void> {
    try {
      this.changed(await fetchJSON<BotStreamMessage>("POST", `${this.messagePath(botId, m.id)}/send-now`, {}, { redirectOnUnauthorized: true }));
      this.haptics.play("confirm");
      this.say("Sent into the reply under way.");
    } catch (err) {
      if (this.refused(err)) this.say(err instanceof Error ? err.message : String(err));
    }
  }

  /** editUnsent hands a message back to its own thread, even if a different pane is now open. */
  editUnsent(out: OutMessage): void {
    const { botId, threadId, clientId } = out;
    void this.outbox.edit(clientId, (incoming, missing) => {
      if (this.drafts.unavailable(threadId).length) {
        this.say("Finish restoring the draft files, then try Edit again.", true);
        return false;
      }
      const have = this.drafts.files(threadId);
      const refused = overLimit(have, incoming);
      if (refused.length) {
        this.say(`No room for ${refused.join(", ")}. Attach ${LIMITS}. Clear space and try Edit again.`, true);
        return false;
      }
      const text = [this.drafts.get(threadId), out.text].filter(Boolean).join("\n\n");
      const files = incoming.map((f) => ({ ...pick(f), source: { id: clientId, index: f.index } }));
      if (!this.drafts.setFiles(botId, threadId, [...have, ...files], { text, missing })) {
        files.forEach(dropPick);
        this.say("Storage is full. The message is still in the chat. Free up space and try Edit again.", true);
        return false;
      }
      const goal = out.postId ? this.post(threadId, out.postId) : out.goalId && this.goal(botId, out.goalId);
      if (goal) this.answering(threadId, goal);
      window.dispatchEvent(new CustomEvent("bots-next:draft", { detail: { threadId, edit: true } }));
      return true;
    });
  }

  /** answer opens the thread of a waiting goal, or of a post, whose box then answers it. */
  answer(b: BotRosterRow, g: GoalRef): void {
    this.answering(g.threadId, { id: g.id, threadId: g.threadId, title: g.title, ...(g.post && { post: true }) });
    this.router.go({ bot: Engine.refOf(b), thread: g.threadId === b.defaultThreadId ? "" : g.threadId });
  }

  /** goal is one of the bot's goals that waits, as its chats know it. */
  goal(botId: string, goalId: string): GoalRef | undefined {
    const { roster, threads } = this.store.get();
    const row = roster.find((b) => b.id === botId)?.waiting;
    return row?.id === goalId ? row : Object.values(threads).flatMap((t) => t.bot?.goals ?? []).find((g) => g.id === goalId && g.status === "needs_input");
  }

  /** post is one of a main chat's posts that can be answered. */
  post(threadId: string, postId: string): GoalRef | undefined {
    const p = openPosts(this.store.get().threads[threadId]).find((x) => x.id === postId);
    return p && { id: p.id, threadId, title: p.title, post: true };
  }

  /** dismissPost closes a decision the reader will not answer: the bot's next one need not wait for it. */
  async dismissPost(botId: string, postId: string): Promise<boolean> {
    const ok = await this.attempt(() => fetchJSON("POST", `/api/bots/${encodeURIComponent(botId)}/posts/${encodeURIComponent(postId)}/dismiss`, {},
      { redirectOnUnauthorized: true }));
    if (ok) this.settle(needKey({ kind: "decision", id: postId, revision: 0 }));
    this.haptics.once(`decision:dismiss:${postId}`, ok ? "confirm" : "reject");
    return ok;
  }

  /** answering picks the goal the thread's box answers. */
  answering(threadId: string, g: GoalRef): void {
    const { answering, declined } = this.store.get();
    const { [threadId]: _, ...rest } = declined;
    this.store.set({ answering: { ...answering, [threadId]: g }, declined: rest });
  }

  /** decline makes what is sent in the thread ordinary messages, until another question is asked there or Answer is tapped. */
  decline(threadId: string): void {
    const { answering, declined, threads } = this.store.get();
    const { [threadId]: _, ...rest } = answering;
    const t = threads[threadId];
    const pending = !t?.ready || (this.chat?.threadId === threadId && this.chat.catching);
    this.store.set({ answering: rest, declined: { ...declined, [threadId]: pending ? "" : asks(t, threadId) } });
  }

  async newThread(b: BotRosterRow): Promise<void> {
    const tapped = tapTime();
    await this.attempt(async () => {
      const th = await fetchJSON<BotThread, BotThreadRequest>("POST", `/api/bots/${encodeURIComponent(b.id)}/threads`, { title: "" },
        { redirectOnUnauthorized: true });
      this.openings.tapped = tapped;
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
  retryTurn(botId: string, turnId: string, resume = false): Promise<boolean> {
    return this.attempt(() => fetchJSON("POST", `/api/bots/${encodeURIComponent(botId)}/turns/${encodeURIComponent(turnId)}/retry`, resume ? { resume: true } : {},
      { redirectOnUnauthorized: true }));
  }

  /** decide approves a proposal or permission, or turns it down for now, as its own page does. */
  async decide(n: Need, yes: boolean): Promise<boolean> {
    const opts = { redirectOnUnauthorized: true };
    const at = `/api/${n.kind === "proposal" ? "workflow-proposals" : "agent-tokens"}/${encodeURIComponent(n.id)}`;
    const ok = await this.attempt(() => n.kind === "proposal"
      ? fetchJSON<unknown, Partial<DecideProposalRequest>>("POST", `${at}/${yes ? "approve" : "reject"}`, yes ? { revision: n.revision } : { reason: "Not now" }, opts)
      : fetchJSON("POST", `${at}/${yes ? "approve" : "deny"}`, yes ? {} : { note: "Not now" }, opts), yes ? "Approved." : "Turned down for now.");
    if (ok) this.settle(n.key);
    const key = n.kind === "proposal" && n.revision > 0 ? `decision:proposal:${n.id}:${n.revision}` : `decision:${n.kind}:${n.id}`;
    this.haptics.once(key, ok ? "confirm" : "reject");
    return ok;
  }

  /** decideBotUpdateGroup approves or declines only the ticked bot_update proposals at their shown revisions. */
  async decideBotUpdateGroup(
    ids: string[],
    revisions: Record<string, number>,
    yes: boolean,
  ): Promise<Array<ApproveProposalsBatchResult | RejectProposalsBatchResult> | null> {
    if (ids.length === 0) return null;
    const opts = { redirectOnUnauthorized: true };
    const key = `decision:proposal-group:${yes ? "approve" : "reject"}:${ids.join(",")}`;
    try {
      const results = yes
        ? (await fetchJSON<ApproveProposalsBatchResponse, ApproveProposalsBatchRequest>(
          "POST", "/api/workflow-proposals/approve-batch", { ids, revisions }, opts,
        )).results
        : (await fetchJSON<RejectProposalsBatchResponse, RejectProposalsBatchRequest>(
          "POST", "/api/workflow-proposals/reject-batch", { ids, revisions, reason: "Not now" }, opts,
        )).results;
      const okCount = results.filter((r) => r.status === (yes ? "approved" : "rejected")).length;
      const failCount = results.length - okCount;
      this.haptics.once(key, failCount === 0 ? "confirm" : "reject");
      if (yes) {
        this.say(failCount === 0
          ? `Applied to ${okCount} ${okCount === 1 ? "bot" : "bots"}.`
          : `Applied to ${okCount}, ${failCount} failed.`, failCount > 0);
      } else {
        this.say(failCount === 0
          ? `Turned down ${okCount} ${okCount === 1 ? "request" : "requests"} for now.`
          : `Turned down ${okCount}, ${failCount} failed.`, failCount > 0);
      }
      return results;
    } catch (err) {
      this.haptics.once(key, "reject");
      this.say(err instanceof Error ? err.message : String(err), true);
      return null;
    }
  }

  /** undoProposal reverts one applied bot or workflow proposal. */
  undoProposal(id: string): Promise<boolean> {
    return this.attempt(() => fetchJSON("POST", `/api/workflow-proposals/${encodeURIComponent(id)}/undo`, {},
      { redirectOnUnauthorized: true }), "Undone.");
  }

  /** setRunAnswerDraft persists a typed inline answer for runId (and the askEventId it was written for) across row unmounts. */
  setRunAnswerDraft(runId: string, text: string, askEventId: number): void {
    const cur = this.store.get().runAnswerDrafts;
    if (!text) {
      if (!(runId in cur)) return;
      const { [runId]: _, ...rest } = cur;
      this.store.set({ runAnswerDrafts: rest });
      return;
    }
    const prev = cur[runId];
    if (prev && prev.text === text && prev.askEventId === askEventId) return;
    this.store.set({ runAnswerDrafts: { ...cur, [runId]: { text, askEventId } } });
  }

  /** replyRun answers a waiting workflow run's plain question from Needs you, bound to askEventId when known. */
  async replyRun(n: Need, text: string, askEventId = 0): Promise<"ok" | "stale" | "error"> {
    const body = text.trim();
    if (!body) return "error";
    try {
      await fetchJSON("POST", `/api/workflow-runs/${encodeURIComponent(n.id)}/reply`,
        askEventId > 0 ? { text: body, askEventId } : { text: body },
        { redirectOnUnauthorized: true });
      this.setRunAnswerDraft(n.id, "", 0);
      this.say("Answer sent.");
      this.settle(n.key);
      this.haptics.once(`decision:run:${n.id}:${askEventId}`, "confirm");
      return "ok";
    } catch (err) {
      const msg = err instanceof Error ? err.message : String(err);
      this.haptics.once(`decision:run:${n.id}:${askEventId}`, "reject");
      if (err instanceof APIError && err.status === 409 && msg.includes("This question was answered")) {
        this.say(msg, true);
        return "stale";
      }
      this.say(msg, true);
      return "error";
    }
  }

  /** retryNeed sends a message again that was not sent, or has the bot try again to answer one. */
  async retryNeed(n: Need, resume = false): Promise<boolean> {
    if (n.kind === "unsent") {
      this.outbox.retry(n.id);
      return true;
    }
    const ok = await this.retryTurn(n.botId, n.id, resume);
    if (ok) this.settle(n.key);
    return ok;
  }

  /** dismiss takes a failed message, or a decision, off the list on every device: it needs no answer any more. */
  async dismiss(n: Need): Promise<boolean> {
    if (n.kind === "decision") return this.dismissPost(n.botId, n.id);
    const ok = await this.attempt(() => fetchJSON("POST", `/api/bots/${encodeURIComponent(n.botId)}/turns/${encodeURIComponent(n.id)}/dismiss`, {},
      { redirectOnUnauthorized: true }));
    if (ok) this.settle(n.key);
    this.haptics.once(`decision:dismiss:${n.id}`, ok ? "confirm" : "reject");
    return ok;
  }

  /** badge keeps the menu's count, which other pages read as they load, with what the stream says. */
  private badge(): void {
    const { needs, roster } = this.store.get();
    followBotsBadge(needs.recent, roster.filter((b) => !b.archived && b.unread > 0).length);
  }

  private settle(key: string): void {
    this.store.set({ settled: { ...this.store.get().settled, [key]: true } });
    setTimeout(() => {
      const { [key]: _, ...settled } = this.store.get().settled;
      this.store.set({ settled });
    }, SETTLED_MS);
  }

  goalAction(botId: string, goalId: string, op: "pause" | "resume" | "cancel"): Promise<boolean> {
    return this.attempt(() => fetchJSON("POST", `/api/bots/${encodeURIComponent(botId)}/goals/${encodeURIComponent(goalId)}/${op}`, {},
      { redirectOnUnauthorized: true }), op === "cancel" ? "Goal canceled." : `Goal ${op}d.`);
  }

  /** created opens a bot just made, as asked at tapped, which the roster stream may not have sent yet. */
  async created(b: Bot, tapped: number): Promise<void> {
    this.store.set({ roster: this.botOf(b.slug) ? this.store.get().roster : [...this.store.get().roster, newRow(b)] });
    this.openings.tapped = tapped;
    this.router.go({ bot: b.slug }, "replace");
  }
}

/** aroundPage is a window of a thread's messages around one message id, on a stream that ends. */
function aroundPage(botId: string, threadId: string, around: number): Promise<{ messages: BotStreamMessage[]; firstId: number; lastId: number; unreadId: number }> {
  return messagePage(botId, new URLSearchParams({ thread: threadId, around_event_id: String(around) }), "Messages around target did not load.");
}

/** newerPage is the next page of a thread's messages after one, on a stream that ends. */
function newerPage(botId: string, threadId: string, after: number): Promise<{ messages: BotStreamMessage[]; firstId: number; lastId: number; unreadId: number }> {
  return messagePage(botId, new URLSearchParams({ thread: threadId, newer_than: String(after) }), "Newer messages did not load.");
}

/** olderPage is the page of a thread's messages before one (or all from message through on), on a stream that ends. */
function olderPage(botId: string, threadId: string, before: number, through: number): Promise<{ messages: BotStreamMessage[]; firstId: number; lastId: number; unreadId: number }> {
  const q = new URLSearchParams({ thread: threadId, before_event_id: String(before) });
  if (through > 1) q.set("after_event_id", String(through - 1));
  return messagePage(botId, q, "Older messages did not load.");
}

function messagePage(botId: string, q: URLSearchParams, errMsg: string): Promise<{ messages: BotStreamMessage[]; firstId: number; lastId: number; unreadId: number }> {
  return new Promise((resolve, reject) => {
    const messages: BotStreamMessage[] = [];
    let firstId = 0;
    let lastId = 0;
    let unreadId = 0;
    const done = (fn: () => void): void => {
      clearTimeout(timer);
      stream.close();
      fn();
    };
    const failed = (): void => done(() => reject(new Error(errMsg)));
    const timer = setTimeout(failed, OLDER_MS);
    const stream = openSSEStream<BotSSEEventMap>(`/api/bots/${encodeURIComponent(botId)}/stream?${q.toString()}`, {
      events: ["history", "message", "ready"],
      on: {
        history: (h) => {
          firstId = h.firstId;
          lastId = h.lastId ?? 0;
          unreadId = h.unreadId;
        },
        message: (m) => messages.push(m),
        ready: () => done(() => resolve({ messages, firstId, lastId, unreadId })),
      },
      onError: failed,
    });
  });
}

function newRow(b: Bot): BotRosterRow {
  return {
    id: b.id, slug: b.slug, name: b.name, avatar: b.emoji || b.name.slice(0, 1).toUpperCase(), tone: 0, avatarShape: b.avatarShape, avatarColor: b.avatarColor, role: b.role, status: "active",
    archived: false, primary: b.primary, label: "Idle", unread: 0, preview: "", lastMessageRole: "", lastMessageAt: null,
    fromOwner: false, sender: "", waiting: null, waitingGoals: 0,
    goalTitle: "", goalStatus: "", runningGoals: [], openGoals: 0, model: "", modelIsGroup: false, host: "", defaultThreadId: b.defaultThreadId,
  };
}

/**
 * threadsQuery lists a bot's threads, with what each one's turns and goals are doing: the main one,
 * the background one, the 98 last active, and the one shown however old, as a goal's link may name it.
 */
export function threadsQuery(botId: string, shown: string): string {
  return `SELECT th.id::text, th.title, th.is_default,
(SELECT CASE WHEN bool_or(t.status IN ('starting', 'running')) THEN 'running' WHEN bool_or(t.status = 'queued') THEN 'queued' ELSE '' END
  FROM bot_turns t WHERE t.thread_id = th.id AND t.kind <> 'reflect' AND t.status IN ('queued', 'starting', 'running')),
coalesce((SELECT g.title FROM bot_goals g WHERE g.thread_id = th.id AND g.status IN ('active', 'auditing', 'needs_input') ORDER BY g.status = 'needs_input' DESC, g.updated_at DESC LIMIT 1), ''),
EXISTS (SELECT 1 FROM bot_goals g WHERE g.thread_id = th.id AND g.status = 'needs_input'), th.is_background
FROM bot_threads th WHERE th.bot_id = ${sqlLiteral(botId)}::uuid AND th.archived_at IS NULL AND (th.id::text = ${sqlLiteral(shown)} OR th.id IN (
  SELECT id FROM bot_threads WHERE bot_id = ${sqlLiteral(botId)}::uuid AND archived_at IS NULL ORDER BY is_default DESC, is_background DESC, coalesce(last_message_at, created_at) DESC LIMIT 100))
ORDER BY th.is_default DESC, th.is_background DESC, coalesce(th.last_message_at, th.created_at) DESC`;
}

function threadRow(r: unknown[]): ThreadRow {
  const yes = (v: unknown): boolean => v === true || v === "true" || v === "t";
  return { id: String(r[0]), title: String(r[1] ?? ""), main: yes(r[2]), status: String(r[3] ?? ""), goal: String(r[4] ?? ""), asks: yes(r[5]), background: yes(r[6]) };
}

/** threadName is a thread's title, "Main" for the untitled main one, else "Thread" and its id's start. */
export function threadName(t: ThreadRow): string {
  return t.title || (t.main ? "Main" : `Thread ${t.id.slice(0, 8)}`);
}
