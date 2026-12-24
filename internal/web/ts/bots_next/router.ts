// The app's addresses, and moving between them without loading a page:
//
//   /bots                         the roster (?new=1: with the New bot form; ?about=1: with About you)
//   /bots/{bot}                   a bot's main thread (?thread= another, ?message= at one message, with
//                                 &find= the words a search found it by), {bot} its slug, or its
//                                 id once archived; #goals, #pages, ... with its workspace open
//   /bots/{bot}/pages/{name}      one of its living pages
//   /bots?needs=1                 only what needs the reader
//   /bots/channels/{channel}/{topic}  Channels, a channel of it, a topic of that

export const BASE = "/bots";
export const TABS = ["goals", "pages", "memory", "skills", "routines", "settings"] as const;
export type Tab = (typeof TABS)[number];

export interface Route {
  bot: string; // "" on the roster
  thread: string; // "" for the bot's main thread
  message: number; // the message of the thread to open at; 0 for where the chat opens by itself
  find: string; // the words a search found that message by
  page: string; // a living page's name
  tab: Tab | "";
  creating: boolean;
  about: boolean;
  needs: boolean; // on the roster: only Needs you
  channels: boolean; // Channels, not the bots' chats
  channel: string; // its slug; "" for all of them
  topic: string; // the id of a topic of channel
}

export const ROSTER: Route = { bot: "", thread: "", message: 0, find: "", page: "", tab: "", creating: false, about: false, needs: false, channels: false, channel: "", topic: "" };

/** CHANNELS is where a bot's slug would be; no bot has it. */
const CHANNELS = "channels";

export function parseRoute(url: Pick<URL, "pathname" | "search" | "hash">): Route {
  const parts = url.pathname.slice(BASE.length).split("/").filter(Boolean).map(decode);
  const q = new URLSearchParams(url.search);
  const tab = url.hash.replace(/^#/, "");
  const bot = parts[0] ?? "";
  if (bot === CHANNELS) return { ...ROSTER, channels: true, channel: parts[1] ?? "", topic: parts[1] ? (parts[2] ?? "") : "" };
  const message = bot && /^[1-9]\d{0,14}$/.test(q.get("message") ?? "") ? Number(q.get("message")) : 0;
  return {
    ...ROSTER,
    bot,
    thread: bot ? (q.get("thread") ?? "").toLowerCase() : "",
    message,
    find: message ? (q.get("find") ?? "").slice(0, 200) : "",
    page: parts[1] === "pages" ? (parts[2] ?? "") : "",
    tab: bot && (TABS as readonly string[]).includes(tab) ? (tab as Tab) : "",
    creating: !bot && q.get("new") === "1",
    about: !bot && (q.get("about") === "1" || q.get("rules") === "1"), // rules: its first address
    needs: !bot && q.get("needs") === "1",
  };
}

function decode(s: string): string {
  try {
    return decodeURIComponent(s);
  } catch {
    return s;
  }
}

export function routeURL(r: Partial<Route>): string {
  if (r.channels) return [BASE, CHANNELS, ...(r.channel ? [r.channel, ...(r.topic ? [r.topic] : [])] : []).map(encodeURIComponent)].join("/");
  let path = BASE;
  if (r.bot) path += `/${encodeURIComponent(r.bot)}`;
  if (r.bot && r.page) path += `/pages/${encodeURIComponent(r.page)}`;
  const query = [r.thread && `thread=${encodeURIComponent(r.thread)}`, r.bot && r.message && `message=${r.message}`, r.bot && r.message && r.find && `find=${encodeURIComponent(r.find)}`, r.creating && !r.bot && "new=1", r.about && !r.bot && "about=1", r.needs && !r.bot && "needs=1"].filter(Boolean);
  const q = query.length ? `?${query.join("&")}` : "";
  return path + q + (r.bot && r.tab ? `#${r.tab}` : "");
}

export function sameRoute(a: Route, b: Route): boolean {
  return (Object.keys(ROSTER) as (keyof Route)[]).every((k) => a[k] === b[k]);
}

/** Router keeps the current route in step with the browser's history; popped: the browser went back (or forward) to it. */
export class Router {
  route: Route;
  private readonly onPop: () => void;

  constructor(private readonly changed: (r: Route, popped: boolean, prev?: Route, how?: "push" | "replace") => void, private readonly win: Window = window) {
    this.route = parseRoute(win.location);
    this.onPop = () => {
      const prev = this.route;
      this.route = parseRoute(this.win.location);
      this.changed(this.route, true, prev);
    };
    win.addEventListener("popstate", this.onPop);
  }

  /** depth is how many steps back stay inside the app. */
  private get depth(): number {
    const s = this.win.history.state as { depth?: number } | null;
    return s?.depth ?? 0;
  }

  go(to: Partial<Route>, how: "push" | "replace" = "push"): void {
    const next = { ...ROSTER, ...to };
    if (sameRoute(next, this.route)) return;
    const prev = this.route;
    const url = routeURL(next);
    if (how === "push") this.win.history.pushState({ depth: this.depth + 1 }, "", url);
    else this.win.history.replaceState({ depth: this.depth }, "", url);
    this.route = next;
    this.changed(next, false, prev, how);
  }

  /** back leaves what was opened on top of to: a step back when that is where it came from, else to itself. */
  back(to: Partial<Route>): void {
    if (this.depth > 0) this.win.history.back();
    else this.go(to, "replace");
  }

  close(): void {
    this.win.removeEventListener("popstate", this.onPop);
  }
}
