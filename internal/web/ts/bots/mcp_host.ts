// Pure native MCP Apps Host (io.modelcontextprotocol/ui, protocol 2026-01-26) for Intelligence
// Bot Chat (/bots/{slug}).
//
// Security invariants:
// - Every MCP App runs inside a sandboxed iframe loaded from same-origin
//   /api/bots/mcp/resource?server=...&uri=... (backed by standard MCP resources/read).
// - First-party Intelligence MCP App (ui://intelligence/review) runs with
//   sandbox="allow-scripts allow-forms allow-same-origin" and proxies read-only `query` tools/call
//   via the owner's read-only /api/sql endpoint.
// - External / PDW MCP Apps run in an opaque-origin sandbox (sandbox="allow-scripts allow-forms",
//   no allow-same-origin) and proxy tools/call through POST /api/bots/mcp/tools/call, which
//   enforces server-side app-visible read-only tool allowlisting.
// - `ui/open-link` only opens safe relative `/` or `https:` (or same-origin `http:`) URLs;
//   `javascript:`, `data:`, `vbscript:` and protocol-relative `//` URLs are refused.
// - The Outliner's proposal card is not an MCP App and shares none of the above but the link check:
//   mountOutlinerCard, at the end, has its rules.

import { fetchJSON, querySQL } from "../api/client";
import type { BotStreamCard, SQLResponse } from "../api/types.gen";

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
 * Allows relative `/` paths (not `//`), `https:` URLs, and same-origin `http:` URLs.
 */
export function isSafeOpenLinkURL(raw: string, baseOrigin = ""): string {
  const s = raw.trim();
  if (!s || /[\r\n\0]/.test(s)) return "";
  if (s.startsWith("/")) {
    if (s.startsWith("//") || s.startsWith("/\\")) return "";
    return s;
  }
  try {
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
  querySQL?: (query: string, opts?: { limit?: number; redirectOnUnauthorized?: boolean }) => Promise<SQLResponse>;
  callServerTool?: (server: string, name: string, args: Obj) => Promise<Obj>;
  openLink?: (url: string) => void;
  confirmOpenLink?: (url: string) => boolean;
  sendMessage?: (text: string) => Promise<void>;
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

function extractUIMessageText(params: Obj): string {
  const parts: string[] = [];
  const content = params.content;
  if (Array.isArray(content)) {
    for (const item of content) {
      if (isObj(item) && item.type === "text" && typeof item.text === "string" && item.text.trim()) {
        parts.push(item.text.trim());
      }
    }
  } else if (typeof content === "string" && content.trim()) {
    parts.push(content.trim());
  } else if (typeof params.text === "string" && params.text.trim()) {
    parts.push(params.text.trim());
  }
  return parts.join("\n").trim();
}

/**
 * shownState is what a card's result says, as one string: its embedURL without its token, which is
 * new each time the server sends the card and alone is no reason to draw the app again.
 */
function shownState(card: BotStreamCard): string {
  const sc = isObj(card.structuredContent) ? card.structuredContent : {};
  return JSON.stringify(sc, (key, v: unknown) => (key === "embedURL" && typeof v === "string" ? v.replace(/([?&]token=)[^&]*/, "$1") : v));
}

/** embedExpired says whether the card's presigned link (token v1.<account>.<iat ms>.<exp s>.<sig>) has ended. */
function embedExpired(card: BotStreamCard, now: number): boolean {
  const raw = isObj(card.structuredContent) ? card.structuredContent.embedURL : "";
  const exp = typeof raw === "string" ? /[?&]token=v1\.\d+\.\d+\.(\d+)\./.exec(raw)?.[1] : undefined;
  return exp !== undefined && Number(exp) * 1000 <= now;
}

export interface MountedMCPApp {
  element: HTMLElement;
  iframe: HTMLIFrameElement;
  /**
   * update takes the same card as the server sent it again (a chat opened from its cached copy, or
   * back after a break). A running app hears of it only when what it says changed or the app's link
   * has expired, so a panel the owner is typing in is never loaded again for nothing.
   */
  update(card: BotStreamCard): void;
  destroy(): void;
}

/**
 * mountMCPAppCard mounts one standard MCP App inside a sandboxed iframe and wires the
 * MCP Apps (`io.modelcontextprotocol/ui`, protocol `2026-01-26`) JSON-RPC 2.0 postMessage host.
 */
export function mountMCPAppCard(card: BotStreamCard, opts: MCPAppHostOptions = {}): MountedMCPApp {
  const win = opts.window ?? window;
  const doc = opts.document ?? document;
  const runSQL = opts.querySQL ?? querySQL;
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
  // Only Intelligence's built-in ui://intelligence/review app gets allow-same-origin;
  // external / PDW MCP Apps run in an opaque origin (no allow-same-origin) so their script can
  // never reach window.parent.document or parent.fetch under the owner's session.
  iframe.setAttribute("sandbox", firstParty ? "allow-scripts allow-forms allow-same-origin" : "allow-scripts allow-forms");
  iframe.setAttribute("loading", "lazy");
  iframe.title = card.toolName || card.resourceUri || "MCP App";
  if (card.appUrl && isSafeAppFrameURL(card.appUrl)) {
    iframe.src = card.appUrl;
  }
  wrap.append(iframe);

  let destroyed = false;
  let current = card; // what the app was last given, or will be once it is ready
  let ready = false;

  const postToApp = (msg: Obj): void => {
    if (destroyed) return;
    const target = iframe.contentWindow;
    if (!target) return;
    // Opaque-origin iframes have origin "null" and require targetOrigin "*";
    // first-party review apps pin to the host's own origin.
    const targetOrigin = firstParty && win.location?.origin && win.location.origin !== "null" ? win.location.origin : "*";
    target.postMessage(msg, targetOrigin);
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
        content: [{ type: "text", text: JSON.stringify(sc) }],
      },
    });
  };

  const onMessage = (ev: MessageEvent): void => {
    if (destroyed) return;
    if (!iframe.contentWindow || ev.source !== iframe.contentWindow) return;
    const hostOrigin = win.location?.origin ?? "";
    if (!firstParty) {
      // External / PDW apps run in an opaque origin ("null").
      if (ev.origin && ev.origin !== "null") return;
    } else if (ev.origin && ev.origin !== "null" && hostOrigin && ev.origin !== hostOrigin) {
      return;
    }

    const msg: unknown = ev.data;
    if (!isObj(msg) || msg.jsonrpc !== "2.0") return;
    const method = typeof msg.method === "string" ? msg.method : "";
    if (!method) return;
    const id = msg.id;
    const params = isObj(msg.params) ? msg.params : {};

    switch (method) {
      case "ui/initialize": {
        const { theme, variables } = currentHostTheme(doc, win);
        replyResult(id, {
          protocolVersion: MCP_APPS_PROTOCOL,
          hostInfo: { name: "intelligence-bot-chat", version: "1" },
          hostCapabilities: { openLinks: {}, serverTools: {} },
          hostContext: {
            theme,
            styles: { variables },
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
        return;
      }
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
        if (!safe) {
          if (id !== undefined) replyError(id, -32602, "unsafe url");
          return;
        }
        // External / PDW apps cannot silently open external URLs.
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
      case "ui/message": {
        // Only first-party ui://intelligence/review apps may post to the owner's bot thread.
        if (!firstParty) {
          if (id !== undefined) replyError(id, -32601, "ui/message is only available to first-party apps");
          return;
        }
        const text = extractUIMessageText(params);
        if (!text) {
          if (id !== undefined) replyError(id, -32602, "message text is required");
          return;
        }
        if (!opts.sendMessage) {
          if (id !== undefined) replyError(id, -32601, "chat messaging is unavailable");
          return;
        }
        void opts.sendMessage(text)
          .then(() => {
            if (id !== undefined) replyResult(id, {});
          })
          .catch((err: unknown) => {
            const message = err instanceof Error ? err.message : String(err);
            if (id !== undefined) replyError(id, -32000, message || "could not send message");
          });
        return;
      }
      case "intelligence/undo-proposal":
      case "intelligence/revoke-agent-token": {
        if (!firstParty) {
          if (id !== undefined) replyError(id, -32601, "action is only available to first-party apps");
          return;
        }
        const targetId = typeof params.id === "string" ? params.id : "";
        if (!UUID_RE.test(targetId)) {
          if (id !== undefined) replyError(id, -32602, "valid id is required");
          return;
        }
        const url = method === "intelligence/undo-proposal"
          ? `/api/workflow-proposals/${encodeURIComponent(targetId)}/undo`
          : `/api/agent-tokens/${encodeURIComponent(targetId)}/revoke`;
        const key = `${method === "intelligence/undo-proposal" ? "undo" : "revoke"}:${targetId}`;
        void fetchJSON<Obj, Obj>("POST", url, {}, { redirectOnUnauthorized: true })
          .then(() => {
            opts.onDecision?.("confirm", key);
            if (id !== undefined) replyResult(id, {});
          })
          .catch((err: unknown) => {
            opts.onDecision?.("reject", key);
            const message = err instanceof Error ? err.message : String(err);
            if (id !== undefined) replyError(id, -32000, message || "request failed");
          });
        return;
      }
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
        const kindMap: Record<string, string> = { proposal: "proposal", schedule: "schedule", agent_token: "permission", signoff: "run" };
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
          const sql = typeof args.query === "string" ? args.query : typeof args.sql === "string" ? args.sql : "";
          const limit = typeof args.limit === "number" && Number.isFinite(args.limit) ? args.limit : undefined;
          void runSQL(sql, { limit, redirectOnUnauthorized: true })
            .then((res) => {
              if (id !== undefined) {
                replyResult(id, {
                  isError: false,
                  structuredContent: res,
                  content: [{ type: "text", text: JSON.stringify(res) }],
                });
              }
            })
            .catch((err: unknown) => {
              const text = err instanceof Error ? err.message : String(err);
              if (id !== undefined) {
                replyResult(id, {
                  isError: true,
                  content: [{ type: "text", text }],
                });
              }
            });
          return;
        }
        // External / PDW MCP Apps: forward to server-side proxy which enforces app-visible
        // read-only tool allowlisting for card.server.
        if (!name || !card.server) {
          if (id !== undefined) replyError(id, -32602, "tool name is required");
          return;
        }
        void callServerTool(card.server, name, args)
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
    update(next: BotStreamCard): void {
      if (destroyed || next === current) return;
      const tell = shownState(next) !== shownState(current) || embedExpired(current, Date.now());
      if (ready && !tell) return; // keep the link the app is using, so its expiry is known
      current = next;
      if (ready) deliverToolResult();
    },
    destroy(): void {
      if (destroyed) return;
      postToApp({ jsonrpc: "2.0", method: "ui/resource-teardown", params: {} });
      destroyed = true;
      win.removeEventListener("message", onMessage);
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
/** So long after it has loaded a card may still ask to sign in, and take the focus for its password field. */
const OUTLINER_SETTLE_MS = 3000;
/** So long a browser counts a tap or a key as the reader's (navigator.userActivation.isActive). */
const ACTIVATION_MS = 5000;
const ACTS = ["keydown", "mousedown", "pointerup"]; // a touch that scrolls ends in none of them, and is no tap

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
  settle: number;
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
  let settling = true; // the page loaded last may take the focus unasked
  let settled: ReturnType<typeof setTimeout> | undefined;
  let last: HTMLElement | null = null; // what has the focus here, or had it until the card took it
  const show = (next: OutlinerCardState): void => {
    if (next === state) return;
    state = next;
    opts.onState?.(next);
  };
  const load = (): void => {
    heard = false;
    settling = true;
    clearTimeout(timer);
    clearTimeout(settled);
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
  let acted = -Infinity; // when the reader last tapped or typed in this page
  const onAct = (): void => void (acted = performance.now());
  const onFocusIn = (ev: Event): void => {
    if (ev.target !== iframe) last = ev.target as HTMLElement;
  };
  const onFocusOut = (): void => void setTimeout(() => {
    if (doc.activeElement === doc.body) last = null;
  });
  // A tap in the frame counts here too, though no event tells of it: so one that is not of this page.
  const tapped = (): boolean => win.navigator.userActivation?.isActive === true && performance.now() - acted > ACTIVATION_MS;
  // A page hears of a click in a frame of another origin only by losing its focus to it. A card that asks
  // to sign in takes the focus too, once, when it has loaded: that goes back where it was, or what the
  // reader is writing to the bot would go on in the card's password field. Not during the blur event: then
  // the page shows the focus back in its place, while the keys still go to the card.
  const onFocus = (): void => void setTimeout(() => {
    if (doc.activeElement !== iframe) return;
    if (settling && !tapped()) {
      settling = false;
      if (last?.isConnected) last.focus({ preventScroll: true });
      else iframe.blur();
      return;
    }
    if (self.used) return;
    self.used = true;
    opts.onUsed?.();
  });
  const onLoad = (): void => {
    clearTimeout(settled);
    settled = setTimeout(() => void (settling = false), frame.settle);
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
    settle: OUTLINER_SETTLE_MS,
    retry,
    destroy(): void {
      clearTimeout(timer);
      clearTimeout(settled);
      outlinerFrames.delete(self);
      doc.removeEventListener("focusin", onFocusIn);
      doc.removeEventListener("focusout", onFocusOut);
      for (const t of ACTS) doc.removeEventListener(t, onAct, true);
      win.removeEventListener("message", onMessage);
      win.removeEventListener("blur", onFocus);
      win.removeEventListener("online", onOnline);
    },
  };
  outlinerFrames.add(self);
  iframe.addEventListener("load", onLoad);
  if (doc.activeElement !== doc.body) last = doc.activeElement as HTMLElement | null;
  doc.addEventListener("focusin", onFocusIn);
  doc.addEventListener("focusout", onFocusOut);
  for (const t of ACTS) doc.addEventListener(t, onAct, true);
  win.addEventListener("message", onMessage);
  win.addEventListener("blur", onFocus);
  win.addEventListener("online", onOnline);
  return frame;
}
