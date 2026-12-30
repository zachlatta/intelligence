// Pure native MCP Apps Host (io.modelcontextprotocol/ui, protocol 2026-01-26) for Intelligence
// Bot Chat (/bots/{slug}).
//
// Security invariants:
// - Every MCP App runs inside a sandboxed iframe loaded from same-origin
//   /api/bots/mcp/resource?server=...&uri=... (backed by standard MCP resources/read).
// - First-party Intelligence MCP App (ui://intelligence/review) runs with
//   sandbox="allow-scripts allow-forms". Its `query` tools/call goes to POST
//   /api/bots/mcp/tools/call too, which runs only the card's own fixed reads (ts/mcp_reads).
// - No MCP App posts to the chat: ui/message is refused.
// - Any other MCP App (PDW's review app: bots_next/pdw_card.tsx) runs in an opaque-origin sandbox
//   (sandbox="allow-scripts allow-forms", no allow-same-origin) and calls only what the page that
//   mounts it answers itself (callServerTool): this site's server relays nothing for it.
// - `ui/open-link` only opens `/` paths that resolve to this same origin and `https:` (or same-origin
//   `http:`) URLs; other schemes and any ASCII control character are refused.
// - The Outliner's proposal card is not an MCP App and shares none of the above but the link check:
//   mountOutlinerCard, at the end, has its rules.

import { fetchJSON } from "../api/client";
import { watchPlace, type Place } from "../lib/aim";
import type { BotStreamCard } from "../api/types.gen";

export const MCP_APPS_PROTOCOL = "2026-01-26";
const MIN_FRAME_HEIGHT = 40;
const MAX_FRAME_HEIGHT = 1400;
const UUID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;

type Obj = Record<string, unknown>;

function isObj(v: unknown): v is Obj {
  return typeof v === "object" && v !== null && !Array.isArray(v);
}

/** isSafeAppFrameURL allows only same-origin /api/bots/mcp/resource?... URLs. */
export function isSafeAppFrameURL(raw: string): boolean {
  if (!raw || !raw.startsWith("/api/bots/mcp/resource?")) return false;
  if (raw.startsWith("//") || raw.includes("\\") || /[\r\n]/.test(raw)) return false;
  return true;
}

/**
 * isSafeOpenLinkURL validates a URL requested by an MCP App via `ui/open-link`.
 * Allows a path starting with `/` that resolves to this same origin, `https:` URLs, and same-origin
 * `http:` URLs. Anything with an ASCII control character is refused. A path comes back as given.
 */
export function isSafeOpenLinkURL(raw: string, baseOrigin = ""): string {
  if (/[\u0000-\u001f\u007f]/.test(raw)) return "";
  const s = raw.trim();
  if (!s) return "";
  try {
    if (s.startsWith("/")) {
      const base = new URL(baseOrigin || "https://example.invalid").origin;
      return new URL(s, base).origin === base ? s : "";
    }
    const u = new URL(s);
    if (u.protocol === "https:") return u.href;
    if (u.protocol === "http:" && baseOrigin && u.origin === baseOrigin) return u.href;
    return "";
  } catch {
    return "";
  }
}

export interface HostTheme {
  theme: "light" | "dark";
  variables: Record<string, string>;
}

/** currentHostTheme reads Intelligence's active light/dark theme and CSS variables. */
export function currentHostTheme(doc: Document = document, win: Window = window): HostTheme {
  const dark = typeof win.matchMedia === "function" && win.matchMedia("(prefers-color-scheme: dark)").matches;
  const theme: "light" | "dark" = dark ? "dark" : "light";
  const variables: Record<string, string> = {};
  if (typeof win.getComputedStyle === "function" && doc.documentElement) {
    const cs = win.getComputedStyle(doc.documentElement);
    const read = (name: string): string => cs.getPropertyValue(name).trim();
    const map: Array<[string, string]> = [
      ["--background", "--bg"],
      ["--color-background-primary", "--bg"],
      ["--foreground", "--fg"],
      ["--color-text-primary", "--fg"],
      ["--card", "--panel"],
      ["--card-foreground", "--fg"],
      ["--border", "--line"],
      ["--color-border-primary", "--line"],
      ["--muted-foreground", "--muted"],
      ["--color-text-secondary", "--muted"],
      ["--muted", "--bg-subtle"],
      ["--color-background-secondary", "--bg-subtle"],
      ["--color-border-secondary", "--line-strong"],
      ["--input", "--bg"],
      ["--ring", "--accent"],
      ["--color-ring-primary", "--accent"],
      ["--primary", "--accent"],
      ["--primary-foreground", "--panel"],
      ["--destructive", "--red"],
      ["--color-text-danger", "--red"],
      ["--success", "--green"],
      ["--color-text-success", "--green"],
      ["--warning", "--orange"],
      ["--color-text-warning", "--orange"],
      ["--info", "--link"],
      ["--color-text-info", "--link"],
      ["--font-sans", "--font"],
      ["--font-mono", "--mono"],
      ["--radius", "--radius"],
    ];
    for (const [target, source] of map) {
      const val = read(source);
      if (val) variables[target] = val;
    }
  }
  return { theme, variables };
}

export interface MCPAppHostOptions {
  callServerTool?: (server: string, name: string, args: Obj) => Promise<Obj>;
  /** For an app this page reads itself: its HTML, given to the empty frame at appUrl when that asks. */
  appHTML?: () => Promise<string>;
  openLink?: (url: string) => void;
  confirmOpenLink?: (url: string) => boolean;
  renew?: () => void;
  onUse?: (active: boolean) => void;
  /** Whether the app holds something the reader changed, which is lost with its frame. */
  onDirty?: (dirty: boolean) => void;
  onDecision?: (outcome: "confirm" | "reject", key: string) => void;
  window?: Window;
  document?: Document;
}

const FIRST_PARTY_SERVER = "intelligence";
const FIRST_PARTY_REVIEW_URI = "ui://intelligence/review";
const FIRST_PARTY_REVIEW_APP_URL =
  "/api/bots/mcp/resource?server=" + encodeURIComponent(FIRST_PARTY_SERVER) + "&uri=" + encodeURIComponent(FIRST_PARTY_REVIEW_URI);

function isFirstPartyReviewApp(card: BotStreamCard): boolean {
  return card.server === FIRST_PARTY_SERVER && card.resourceUri === FIRST_PARTY_REVIEW_URI && card.appUrl === FIRST_PARTY_REVIEW_APP_URL;
}

/**
 * shownState is what a card's result says, as one string: its embedURL without its token, which is
 * new each time the server sends the card and alone is no reason to draw the app again.
 */
function shownState(card: BotStreamCard): string {
  const sc = isObj(card.structuredContent) ? card.structuredContent : {};
  return JSON.stringify([sc, card._meta], (key, v: unknown) => (key === "embedURL" && typeof v === "string" ? v.replace(/([?&]token=)[^&]*/, "$1") : v));
}

function expires(card: BotStreamCard): number {
  const raw = card._meta?.["intelligence/review"]?.embedURL ?? (isObj(card.structuredContent) ? card.structuredContent.embedURL : "");
  const exp = typeof raw === "string" ? /[?&]token=(?:v1|m1|b1)\.\d+\.\d+\.(\d+)\./.exec(raw)?.[1] : undefined;
  return exp ? Number(exp) * 1000 : Infinity;
}

function embedExpired(card: BotStreamCard, now: number): boolean {
  return expires(card) <= now;
}

// Review links name an ordinary page. Never open a panel, credentials or query parameters.
function reviewLink(raw: string, origin: string): boolean {
  if (!origin) return false;
  const u = new URL(raw, origin);
  if (u.href === origin + "/hosts#devboxes" || u.href === origin + "/workflows#standing-inputs") return true;
  return u.origin === origin && !u.username && !u.password && !u.search && (!u.hash || (u.pathname === "/agent-tokens" && UUID_RE.test(u.hash.slice(7)) && u.hash.startsWith("#token-"))) &&
    /^\/(?:workflow-proposals|schedules|workflow-runs|agent-tokens|agent-approval-tokens)(?:\/[\da-f-]{36})?$/.test(u.pathname);
}

export interface MountedMCPApp {
  element: HTMLElement;
  iframe: HTMLIFrameElement;
  /**
   * update takes the card as the server sent it again (a chat opened from its cached copy, or back
   * after a break), or the one that took its place. A running app hears of it only when what it says
   * or its version changed, or the app's link has expired; what then happens to a panel the reader is
   * using is the app's to decide. gone says that the request is no longer listed.
   */
  update(card: BotStreamCard, now?: { version?: string; gone?: boolean }): void;
  destroy(): void;
}

/**
 * mountMCPAppCard mounts one standard MCP App inside a sandboxed iframe and wires the
 * MCP Apps (`io.modelcontextprotocol/ui`, protocol `2026-01-26`) JSON-RPC 2.0 postMessage host.
 */
export function mountMCPAppCard(card: BotStreamCard, opts: MCPAppHostOptions = {}): MountedMCPApp {
  const win = opts.window ?? window;
  const doc = opts.document ?? document;
  const callServerTool =
    opts.callServerTool ??
    (async (server: string, name: string, args: Obj): Promise<Obj> => {
      return fetchJSON<Obj, { server: string; name: string; arguments: Obj }>(
        "POST",
        "/api/bots/mcp/tools/call",
        { server, name, arguments: args },
        { redirectOnUnauthorized: true },
      );
    });
  const openLink = opts.openLink ?? ((url: string) => {
    win.open(url, "_blank", "noopener,noreferrer");
  });
  const confirmOpenLink = opts.confirmOpenLink ?? ((url: string) => {
    return typeof win.confirm === "function" && win.confirm(`Open external link?\n\n${url}`);
  });

  const wrap = doc.createElement("div");
  wrap.className = "bot-mcp-card";
  wrap.dataset.cardId = card.id;
  wrap.dataset.mcpServer = card.server;
  if (card.resourceUri) wrap.dataset.resourceUri = card.resourceUri;

  const firstParty = isFirstPartyReviewApp(card);
  const iframe = doc.createElement("iframe");
  iframe.className = "mcp-app-frame";
  iframe.setAttribute("sandbox", "allow-scripts allow-forms");
  iframe.setAttribute("loading", "lazy");
  iframe.title = card.toolName || card.resourceUri || "MCP App";
  if (card.appUrl && isSafeAppFrameURL(card.appUrl)) {
    iframe.src = card.appUrl;
  }
  wrap.append(iframe);

  let destroyed = false;
  let renewalRequested = false;
  let current = card; // what the app was last given, or will be once it is ready
  let ready = false;
  let version: string | undefined; // of the request, as the page lists it
  let gone = false;
  let place: Place | undefined; // of a question on the screen, while its card asks for it

  const postToApp = (msg: Obj): void => {
    if (destroyed) return;
    const target = iframe.contentWindow;
    if (!target) return;
    target.postMessage(msg, "*"); // Opaque frame, pinned by contentWindow.
  };

  const replyResult = (id: unknown, result: Obj): void => {
    postToApp({ jsonrpc: "2.0", id, result });
  };

  const replyError = (id: unknown, code: number, message: string): void => {
    postToApp({ jsonrpc: "2.0", id, error: { code, message } });
  };

  const deliverToolResult = (): void => {
    const sc = isObj(current.structuredContent) ? current.structuredContent : {};
    postToApp({
      jsonrpc: "2.0",
      method: "ui/notifications/tool-result",
      params: {
        isError: false,
        structuredContent: sc,
        _meta: current._meta,
        content: [{ type: "text", text: JSON.stringify(sc) }],
      },
    });
  };

  const tellGone = (): void => {
    if (firstParty) postToApp({ jsonrpc: "2.0", method: "intelligence/request-gone", params: {} });
  };

  const onMessage = (ev: MessageEvent): void => {
    if (destroyed) return;
    if (!iframe.contentWindow || ev.source !== iframe.contentWindow) return;
    const hostOrigin = win.location?.origin ?? "";
    if (ev.origin && ev.origin !== "null") return;

    const msg: unknown = ev.data;
    if (!isObj(msg) || msg.jsonrpc !== "2.0") return;
    const method = typeof msg.method === "string" ? msg.method : "";
    if (!method) return;
    const id = msg.id;
    const params = isObj(msg.params) ? msg.params : {};

    switch (method) {
      case "intelligence/frame-ready":
        void opts.appHTML?.().then((html) => postToApp({ jsonrpc: "2.0", method: "intelligence/app-html", params: { html } }), () => {});
        return;
      case "ui/initialize": {
        const { theme, variables } = currentHostTheme(doc, win);
        replyResult(id, {
          protocolVersion: MCP_APPS_PROTOCOL,
          hostInfo: { name: "intelligence-bot-chat", version: "1" },
          hostCapabilities: { openLinks: {}, serverTools: {} },
          hostContext: {
            theme,
            styles: { variables },
            ...(firstParty ? { "intelligence/review": { compact: true } } : {}),
            displayMode: "inline",
            viewportHeight: win.innerHeight || 0,
            toolInfo: { tool: { name: card.toolName || "show_proposal" } },
          },
        });
        return;
      }
      case "ui/notifications/initialized": {
        ready = true;
        deliverToolResult();
        if (gone) tellGone();
        return;
      }
      // A question's panel cannot see where it is. It is told of each move, and before it sends an answer that a
      // press gave it asks for one more look: the news of a move, if there is one, goes before the reply.
      case "intelligence/watch-place":
        place?.stop();
        place = firstParty && params.on === true
          ? watchPlace(iframe, (hidden) => postToApp({ jsonrpc: "2.0", method: "intelligence/moved", params: { hidden } })) : undefined;
        return;
      case "intelligence/check-place":
        if (!place) return;
        place.look();
        postToApp({ jsonrpc: "2.0", method: "intelligence/place-checked", params: { press: params.press } });
        return;
      case "ui/notifications/size-changed":
      case "ui/size-changed": {
        const h = Number(params.height);
        if (Number.isFinite(h) && h > 0) {
          iframe.style.height = `${Math.min(MAX_FRAME_HEIGHT, Math.max(MIN_FRAME_HEIGHT, Math.ceil(h)))}px`;
        }
        return;
      }
      case "ui/open-link": {
        const safe = isSafeOpenLinkURL(typeof params.url === "string" ? params.url : "", hostOrigin);
        if (!safe || (firstParty && !reviewLink(safe, hostOrigin))) {
          if (id !== undefined) replyError(id, -32602, "unsafe url");
          return;
        }
        // Other apps cannot silently open external URLs.
        if (!firstParty && !safe.startsWith("/")) {
          let isSameOrigin = false;
          try {
            isSameOrigin = !!hostOrigin && new URL(safe).origin === hostOrigin;
          } catch {
            isSameOrigin = false;
          }
          if (!isSameOrigin && !confirmOpenLink(safe)) {
            if (id !== undefined) replyError(id, -32003, "link open cancelled by user");
            return;
          }
        }
        openLink(safe);
        if (id !== undefined) replyResult(id, {});
        return;
      }
      case "ui/message":
        if (id !== undefined) replyError(id, -32601, "cards cannot send chat messages");
        return;
      case "intelligence/panel-activity":
        if (firstParty) {
          if (params.renew === true) {
            renewalRequested = true;
            opts.renew?.();
            return;
          }
          const active = busy || reading;
          if (typeof params.busy === "boolean") busy = params.busy;
          if (typeof params.reading === "boolean") reading = params.reading;
          if (active !== (busy || reading)) opts.onUse?.(busy || reading);
          if (typeof params.dirty === "boolean" && params.dirty !== dirty) {
            dirty = params.dirty;
            opts.onDirty?.(dirty);
          }
          if (!busy) checkExpiry();
        }
        return;
      case "intelligence/decision-result": {
        // Only first-party ui://intelligence/review cards may report server-confirmed decision results.
        if (!firstParty) return;
        const outcome = params.outcome === "confirm" || params.outcome === "reject" ? params.outcome : null;
        const rawKind = typeof params.targetKind === "string" ? params.targetKind : "";
        const targetId = typeof params.targetId === "string" ? params.targetId : "";
        const rawVersion = params.targetVersion;
        const targetVersion =
          typeof rawVersion === "string"
            ? rawVersion.trim()
            : typeof rawVersion === "number" && Number.isFinite(rawVersion) && rawVersion > 0
              ? String(rawVersion)
              : "";
        // The kinds Needs you names them by, so one decision has one key in both views.
        const kindMap: Record<string, string> = { proposal: "proposal", schedule: "schedule", devbox: "devbox", standing_input: "standing_input", run_access: "run_access", agent_token: "permission", signoff: "run" };
        const kind = kindMap[rawKind];
        if (outcome && kind && targetId) {
          const suffix = targetVersion ? `:${targetVersion}` : "";
          opts.onDecision?.(outcome, `decision:${kind}:${targetId}${suffix}`);
        }
        return;
      }
      case "tools/call": {
        const name = typeof params.name === "string" ? params.name : "";
        const args = isObj(params.arguments) ? params.arguments : {};
        if (firstParty) {
          if (name !== "query" && name !== "intelligence__query") {
            if (id !== undefined) replyError(id, -32601, "only read-only query tool is allowed");
            return;
          }
          const query = typeof args.query === "string" ? args.query : "";
          void callServerTool(FIRST_PARTY_SERVER, "query", { query })
            .then((res) => {
              if (id !== undefined) replyResult(id, res);
            })
            .catch((err: unknown) => {
              const text = err instanceof Error ? err.message : String(err);
              if (id !== undefined) replyResult(id, { isError: true, content: [{ type: "text", text }] });
            });
          return;
        }
        if (!name || !opts.callServerTool) {
          if (id !== undefined) replyError(id, -32602, "tool call refused");
          return;
        }
        void opts.callServerTool(card.server, name, args)
          .then((res) => {
            if (id !== undefined) replyResult(id, res);
          })
          .catch((err: unknown) => {
            const text = err instanceof Error ? err.message : String(err);
            if (id !== undefined) replyError(id, -32601, text || "tool call refused");
          });
        return;
      }
      default:
        if (id !== undefined) replyError(id, -32601, "method not found");
    }
  };

  let latest = current;
  let busy = false;
  let reading = false;
  let dirty = false;
  let timer: number | undefined;
  const watchExpiry = (): void => {
    if (timer !== undefined) win.clearTimeout(timer);
    const left = expires(current) - Date.now();
    if (firstParty && Number.isFinite(left) && opts.renew) timer = win.setTimeout(checkExpiry, Math.max(1, left));
  };
  const checkExpiry = (): void => {
    if (destroyed || !firstParty || gone || !embedExpired(current, Date.now())) return;
    if (embedExpired(latest, Date.now())) {
      opts.renew?.();
      return;
    }
    current = latest;
    watchExpiry();
    if (ready) deliverToolResult();
  };
  watchExpiry();
  win.addEventListener("focus", checkExpiry);
  win.addEventListener("message", onMessage);

  const mq = typeof win.matchMedia === "function" ? win.matchMedia("(prefers-color-scheme: dark)") : null;
  const onThemeChange = (): void => {
    const { theme, variables } = currentHostTheme(doc, win);
    postToApp({
      jsonrpc: "2.0",
      method: "ui/notifications/host-context-changed",
      params: { theme, styles: { variables } },
    });
  };
  mq?.addEventListener?.("change", onThemeChange);

  const onResize = (): void => {
    postToApp({
      jsonrpc: "2.0",
      method: "ui/notifications/host-context-changed",
      params: { viewportHeight: win.innerHeight || 0 },
    });
  };
  win.addEventListener("resize", onResize);

  return {
    element: wrap,
    iframe,
    update(next: BotStreamCard, now = {}): void {
      if (destroyed) return;
      if (now.gone) {
        if (!gone && ready) tellGone();
        gone = true;
        return;
      }
      const newer = gone || (version !== undefined && now.version !== version);
      gone = false;
      version = now.version;
      if (next === current && !newer) return;
      wrap.dataset.cardId = next.id;
      latest = next;
      // An explicit renewal replaces a panel the app has already discarded.
      // An unsolicited token rotation must preserve the panel and its inputs.
      if (ready && !newer && !renewalRequested && shownState(next) === shownState(current)) return checkExpiry();
      renewalRequested = false;
      current = next;
      watchExpiry();
      if (ready) deliverToolResult();
    },
    destroy(): void {
      if (destroyed) return;
      postToApp({ jsonrpc: "2.0", method: "ui/resource-teardown", params: {} });
      destroyed = true;
      place?.stop();
      win.removeEventListener("message", onMessage);
      win.removeEventListener("focus", checkExpiry);
      if (timer !== undefined) win.clearTimeout(timer);
      win.removeEventListener("resize", onResize);
      mq?.removeEventListener?.("change", onThemeChange);
    },
  };
}

// The Outliner's proposal card is no MCP App: it is the Outliner's own page, on its own origin, with
// its own sign-in (README, The Outliner's proposal card). So it has a host of its own here, which
// frames only the origin the server is set to, hears three notifications from it, and sends nothing.

const OUTLINER_CARD_PATH = /^\/proposals\/(?:([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})\/)?card$/;
/** A card that has loaded and said nothing for this long is a browser's error page. */
const OUTLINER_QUIET_MS = 5000;

/** isOutlinerCardURL allows only origin's two card pages, written exactly so; origin is the server's setting, "" for none. */
export function isOutlinerCardURL(raw: string, origin: string): boolean {
  return origin !== "" && raw.startsWith(origin) && !/\s/.test(raw) && OUTLINER_CARD_PATH.test(raw.slice(origin.length));
}

/** What a card's place shows: loading until the card first says its height, failed when it does not. */
export type OutlinerCardState = "loading" | "shown" | "failed";

export interface OutlinerFrameOptions {
  openLink?: (url: string) => void;
  confirmOpenLink?: (url: string) => boolean;
  onState?: (state: OutlinerCardState) => void;
  /** The reader is in the card: what they type there is lost if its frame goes or loads again. */
  onUsed?: () => void;
  window?: Window;
  document?: Document;
}

export interface OutlinerFrame {
  iframe: HTMLIFrameElement;
  quiet: number;
  retry(): void;
  destroy(): void;
}

/** The cards on the page: a change in one loads the others that show it again, but for those in use. */
const outlinerFrames = new Set<{ of: string; used: boolean; load: () => void }>();

/** mountOutlinerCard frames the Outliner's card at url; null when that is not a card of origin, or origin is this site. */
export function mountOutlinerCard(url: string, origin: string, opts: OutlinerFrameOptions = {}): OutlinerFrame | null {
  const win = opts.window ?? window;
  const doc = opts.document ?? document;
  // allow-same-origin would let a page of this site's own origin out of its sandbox
  if (!isOutlinerCardURL(url, origin) || origin === win.location.origin) return null;
  const openLink = opts.openLink ?? ((to: string) => void win.open(to, "_blank", "noopener,noreferrer"));
  const confirmOpenLink = opts.confirmOpenLink ?? ((to: string) => win.confirm(`Open external link?\n\n${to}`));

  const iframe = doc.createElement("iframe");
  iframe.className = "outliner-card-frame";
  iframe.setAttribute("sandbox", "allow-scripts allow-forms allow-same-origin"); // no popups
  iframe.setAttribute("loading", "lazy");
  iframe.title = "Contract proposal in the Outliner";
  iframe.src = url;

  let state: OutlinerCardState = "loading";
  let heard = false; // from the page loaded last
  let timer: ReturnType<typeof setTimeout> | undefined;
  const show = (next: OutlinerCardState): void => {
    if (next === state) return;
    state = next;
    opts.onState?.(next);
  };
  const load = (): void => {
    heard = false;
    clearTimeout(timer);
    iframe.src = url;
  };
  const self = { of: OUTLINER_CARD_PATH.exec(url.slice(origin.length))?.[1] ?? "", used: false, load };

  const onMessage = (ev: MessageEvent): void => {
    if (ev.origin !== origin || !iframe.contentWindow || ev.source !== iframe.contentWindow) return;
    const msg: unknown = ev.data;
    if (!isObj(msg) || msg.jsonrpc !== "2.0") return;
    const params = isObj(msg.params) ? msg.params : {};
    switch (msg.method) {
      case "ui/notifications/size-changed": {
        const h = params.height;
        if (typeof h !== "number" || !Number.isFinite(h) || h <= 0) return;
        iframe.style.height = `${Math.min(MAX_FRAME_HEIGHT, Math.max(MIN_FRAME_HEIGHT, Math.ceil(h)))}px`;
        heard = true;
        clearTimeout(timer);
        show("shown");
        return;
      }
      case "ui/open-link": {
        const safe = isSafeOpenLinkURL(typeof params.url === "string" ? params.url : "", origin);
        if (!safe || safe.startsWith("/")) return; // a path would be this site's, not the Outliner's
        if (new URL(safe).origin === origin || confirmOpenLink(safe)) openLink(safe);
        return;
      }
      case "outliner/proposal-changed": {
        // Only what other cards show may be old now. It is no proof of a decision, and nobody is told.
        const { id, status } = params;
        if (typeof id !== "string" || !UUID_RE.test(id) || (status !== "saved" && status !== "approved" && status !== "rejected")) return;
        for (const f of outlinerFrames) if (f !== self && !f.used && (f.of === "" || f.of === id)) f.load();
        return;
      }
    }
  };
  // A page hears of a click in a frame of another origin only by losing its focus to it. It cannot tell that
  // from a card that takes the focus itself, as one that asks to sign in does. So it never moves the focus
  // back: on a wrong guess the password the reader types in the card would go in the message to the bot.
  const onFocus = (): void => void setTimeout(() => {
    if (self.used || doc.activeElement !== iframe) return;
    self.used = true;
    opts.onUsed?.();
  });
  const onLoad = (): void => {
    clearTimeout(timer);
    if (!heard) timer = setTimeout(() => show("failed"), frame.quiet);
  };
  const retry = (): void => {
    show("loading");
    load();
  };
  const onOnline = (): void => {
    if (state !== "shown") retry();
  };

  const frame: OutlinerFrame = {
    iframe,
    quiet: OUTLINER_QUIET_MS,
    retry,
    destroy(): void {
      clearTimeout(timer);
      outlinerFrames.delete(self);
      win.removeEventListener("message", onMessage);
      win.removeEventListener("blur", onFocus);
      win.removeEventListener("online", onOnline);
    },
  };
  outlinerFrames.add(self);
  iframe.addEventListener("load", onLoad);
  win.addEventListener("message", onMessage);
  win.addEventListener("blur", onFocus);
  win.addEventListener("online", onOnline);
  return frame;
}
