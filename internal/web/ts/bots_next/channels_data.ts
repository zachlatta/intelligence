// What the Channels view knows, kept live by its own stream, and what can be done there. No DOM but
// for the document's visibility.

import { fetchJSON } from "../api/client";
import type { Bot, BotPatch, CommsChannel, CommsOverview, CommsPosted, CommsPostRequest, CommsSSEEventMap, CommsThread, CommsTopic } from "../api/types.gen";
import type { Engine } from "./engine";
import { Store } from "./store";
import { openLive, type Live } from "./stream";

export type Filter = "open" | "waiting_owner" | "resolved";
export const FILTERS: readonly (readonly [Filter, string])[] = [["open", "Open"], ["waiting_owner", "Needs you"], ["resolved", "Resolved"]];

export interface ChannelsState {
  overview: CommsOverview | null; // null until it has come
  threads: Record<string, CommsThread>; // topics seen this visit
  gone: string; // a topic that is not there
  filter: Filter;
}

/** inFilter is whether t belongs under filter; one that waits on the owner is open too. */
export function inFilter(t: Pick<CommsTopic, "status">, filter: Filter): boolean {
  return filter === "open" ? t.status !== "resolved" : t.status === filter;
}

/** topicsOf is what the list shows, newest first, those that wait on the reader before the rest. */
export function topicsOf(all: readonly CommsTopic[], channel: string, filter: Filter): CommsTopic[] {
  const waits = (t: CommsTopic): number => (t.status === "waiting_owner" ? 0 : 1);
  return all.filter((t) => (!channel || t.channel === channel) && inFilter(t, filter))
    .sort((a, b) => waits(a) - waits(b) || Date.parse(b.lastMessageAt) - Date.parse(a.lastMessageAt));
}

const MENTION = /(^|[^\w@/.-])(@_?)([a-z0-9][a-z0-9-]*)/gi;

export interface Piece {
  text: string;
  kind: "" | "wakes" | "tells";
}

/** mentionPieces splits text around the names in it that the server took for mentions (names). */
export function mentionPieces(text: string, names: readonly string[]): Piece[] {
  const out: Piece[] = [];
  let from = 0;
  for (const m of text.matchAll(MENTION)) {
    const [, before = "", at = "", name = ""] = m;
    const slug = name.toLowerCase().replace(/-+$/, "");
    if (!names.includes(slug)) continue;
    const start = m.index + before.length;
    if (start > from) out.push({ text: text.slice(from, start), kind: "" });
    from = start + at.length + slug.length;
    out.push({ text: text.slice(start, from), kind: at === "@_" ? "tells" : "wakes" });
  }
  if (from < text.length) out.push({ text: text.slice(from), kind: "" });
  return out;
}

/** mentionAt is the mention being typed just before the caret: where it starts, and what of a name is there. */
export function mentionAt(text: string, caret: number): { start: number; silent: boolean; typed: string } | null {
  const m = /(?:^|[^\w@/.-])(@_?)([a-z0-9-]*)$/i.exec(text.slice(0, caret));
  if (!m) return null;
  const [, at = "", typed = ""] = m;
  return { start: caret - at.length - typed.length, silent: at === "@_", typed: typed.toLowerCase() };
}

/** wakesSaid is what to tell the reader of bots that a post did not wake, "" when all went well. */
export function wakesSaid(p: Pick<CommsPosted, "wakes" | "unknown">): string {
  const parts = p.wakes.filter((w) => w.status === "refused").map((w) => `@${w.bot} was not woken${w.reason ? `: ${w.reason}` : ""}.`);
  if (p.unknown.length) parts.push(`There is no bot ${p.unknown.map((u) => `@${u}`).join(", ")}.`);
  return parts.join(" ");
}

const post = <TRes>(path: string, body: object): Promise<TRes> => fetchJSON<TRes>("POST", path, body, { redirectOnUnauthorized: true });

/** ChannelsLive is the view's state and its stream, open while the view shows (open, close). */
export class ChannelsLive {
  readonly store = new Store<ChannelsState>({ overview: null, threads: {}, gone: "", filter: "open" });
  private live: Live | null = null;
  private topic = "";
  private read: Record<string, number> = {}; // the last message told as read, by topic

  constructor(private readonly engine: Engine) {}

  open(topic: string): void {
    if (this.live && topic === this.topic) return;
    this.live?.close();
    this.topic = topic;
    this.store.set({ gone: "" });
    this.live = openLive<CommsSSEEventMap>({
      url: () => `/api/comms/stream${topic ? `?topic=${encodeURIComponent(topic)}` : ""}`,
      events: ["overview", "topic", "ready", "ping"],
      on: {
        overview: (overview) => this.store.set({ overview }),
        topic: (t) => {
          this.store.set({ threads: { ...this.store.get().threads, [t.topic.id]: t } });
          this.markRead();
        },
      },
      failing: () => {
        // a topic that is not there answers 404, which a stream cannot tell from no connection
        if (topic && !this.store.get().threads[topic] && navigator.onLine) this.store.set({ gone: topic });
      },
    });
  }

  close(): void {
    this.live?.close();
    this.live = null;
  }

  /** awake is the page shown again: a stream that died meanwhile is opened anew. */
  awake(): void {
    if (document.visibilityState !== "visible") return;
    this.live?.reopen();
    this.markRead();
  }

  /** markRead says the open topic is read as far as it shows, once someone is looking. */
  markRead(): void {
    const t = this.store.get().threads[this.topic];
    const last = t?.messages.at(-1)?.id ?? 0;
    if (!t || !this.live || !t.topic.unread || last <= (this.read[this.topic] ?? 0) || document.visibilityState !== "visible") return;
    this.read[this.topic] = last;
    post(`/api/comms/topics/${this.topic}/read`, { lastReadMessageId: last }).catch(() => { this.read[t.topic.id] = 0; });
  }

  /** reply posts in the topic; it answers whether it was sent. */
  reply(topic: string, text: string): Promise<boolean> {
    return this.engine.attempt(async () => this.told(await post<CommsPosted>(`/api/comms/topics/${topic}/messages`, { text } satisfies CommsPostRequest)));
  }

  /** start opens a topic, or posts in the open one of that title. It answers the topic, or null when it was not sent. */
  async start(channel: string, title: string, text: string): Promise<CommsTopic | null> {
    let topic: CommsTopic | null = null;
    await this.engine.attempt(async () => {
      const p = await post<CommsPosted>("/api/comms/topics", { channel, topic: title, text } satisfies CommsPostRequest);
      topic = p.topic;
      this.told(p);
    });
    return topic;
  }

  private told(p: CommsPosted): void {
    const said = wakesSaid(p);
    if (said) this.engine.say(said, true);
  }

  async addChannel(name: string, description: string): Promise<CommsChannel | null> {
    let made: CommsChannel | null = null;
    await this.engine.attempt(async () => { made = await post<CommsChannel>("/api/comms/channels", { name, description }); });
    return made;
  }

  resolve(topic: string): Promise<boolean> {
    return this.engine.attempt(() => post(`/api/comms/topics/${topic}/resolve`, {}));
  }

  reopen(topic: string): Promise<boolean> {
    return this.engine.attempt(() => post(`/api/comms/topics/${topic}/reopen`, {}));
  }

  react(message: number, emoji: string, remove: boolean): Promise<boolean> {
    return this.engine.attempt(() => post(`/api/comms/messages/${message}/reactions`, { emoji, remove }));
  }

  pause(paused: boolean): Promise<boolean> {
    return this.engine.attempt(() => fetchJSON("PUT", "/api/comms/settings", { paused }, { redirectOnUnauthorized: true }),
      paused ? "Paused: bots' posts wake no bot." : "Bots' posts wake the bots they mention.");
  }

  letIn(botId: string, on: boolean): Promise<boolean> {
    return this.engine.attempt(() => fetchJSON<Bot, BotPatch>("PUT", `/api/bots/${encodeURIComponent(botId)}`, { commsWakesEnabled: on }, { redirectOnUnauthorized: true }));
  }
}
