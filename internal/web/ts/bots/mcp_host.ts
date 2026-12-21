// Native MCP Apps Host (io.modelcontextprotocol/ui, protocol 2026-01-26) and Living Page preview
// card renderer for Intelligence Bot Chat (/bots/{slug}).
//
// Security invariants:
// - Every MCP App runs inside a sandboxed iframe loaded from same-origin /api/bots/mcp-app?...
// - Only the read-only `query` tool is forwarded over `tools/call` (via the signed-in owner's
//   read-only /api/sql endpoint). All write tools and unknown tools are strictly refused.
// - `ui/open-link` only opens safe relative `/` or `https:` (or same-origin `http:`) URLs;
//   `javascript:`, `data:`, `vbscript:` and protocol-relative `//` URLs are refused.
// - All human decisions happen inside Intelligence's signed-in embed panel (or PDW's signed
//   review frame) rendered by the app.

import { querySQL } from "../api/client";
import type { BotStreamCard, SQLResponse } from "../api/types.gen";

export const MCP_APPS_PROTOCOL = "2026-01-26";
const MIN_FRAME_HEIGHT = 84;
const MAX_FRAME_HEIGHT = 1400;

type Obj = Record<string, unknown>;

function isObj(v: unknown): v is Obj {
  return typeof v === "object" && v !== null && !Array.isArray(v);
}

/** isSafeAppFrameURL allows only same-origin /api/bots/mcp-app?... URLs. */
export function isSafeAppFrameURL(raw: string): boolean {
  if (!raw || !raw.startsWith("/api/bots/mcp-app?")) return false;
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
      ["--primary", "--accent"],
      ["--destructive", "--red"],
      ["--success", "--green"],
      ["--warning", "--orange"],
      ["--info", "--accent"],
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
  openLink?: (url: string) => void;
  confirmOpenLink?: (url: string) => boolean;
  sendMessage?: (text: string) => Promise<void>;
  window?: Window;
  document?: Document;
}

const FIRST_PARTY_REVIEW_URI = "ui://intelligence/review";
const FIRST_PARTY_REVIEW_APP_URL = "/api/bots/mcp-app?uri=" + encodeURIComponent(FIRST_PARTY_REVIEW_URI);

function isFirstPartyReviewCard(card: BotStreamCard): boolean {
  return card.resourceUri === FIRST_PARTY_REVIEW_URI && card.appUrl === FIRST_PARTY_REVIEW_APP_URL;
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

export interface MountedMCPApp {
  element: HTMLElement;
  iframe: HTMLIFrameElement;
  destroy(): void;
}

/**
 * mountMCPAppCard mounts one `kind === "mcp_app"` card inside a sandboxed iframe and wires the
 * MCP Apps (`io.modelcontextprotocol/ui`, protocol `2026-01-26`) JSON-RPC 2.0 postMessage host.
 */
export function mountMCPAppCard(card: BotStreamCard, opts: MCPAppHostOptions = {}): MountedMCPApp {
  const win = opts.window ?? window;
  const doc = opts.document ?? document;
  const runSQL = opts.querySQL ?? querySQL;
  const openLink = opts.openLink ?? ((url: string) => {
    win.open(url, "_blank", "noopener,noreferrer");
  });
  const confirmOpenLink = opts.confirmOpenLink ?? ((url: string) => {
    return typeof win.confirm === "function" && win.confirm(`Open external link?\n\n${url}`);
  });

  const wrap = doc.createElement("div");
  wrap.className = "bot-mcp-card";
  wrap.dataset.cardId = card.id;
  if (card.resourceUri) wrap.dataset.resourceUri = card.resourceUri;

  const firstParty = isFirstPartyReviewCard(card);
  const iframe = doc.createElement("iframe");
  iframe.className = "mcp-app-frame";
  // Only Intelligence's built-in ui://intelligence/review app gets allow-same-origin;
  // generic/third-party MCP App cards run in an opaque origin (no allow-same-origin) so their
  // script can never reach window.parent.document or parent.fetch under the owner's session.
  iframe.setAttribute("sandbox", firstParty ? "allow-scripts allow-forms allow-same-origin" : "allow-scripts allow-forms");
  iframe.setAttribute("loading", "lazy");
  iframe.title = card.title || card.toolName || "MCP App card";
  if (card.appUrl && isSafeAppFrameURL(card.appUrl)) {
    iframe.src = card.appUrl;
  }
  wrap.append(iframe);

  let destroyed = false;

  const postToApp = (msg: Obj): void => {
    if (destroyed) return;
    const target = iframe.contentWindow;
    if (!target) return;
    // Opaque-origin iframes have origin "null" and require targetOrigin "*";
    // first-party review cards pin to the host's own origin.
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
    const sc = isObj(card.structuredContent) ? card.structuredContent : {};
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
      // Generic cards run in an opaque origin ("null").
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
            toolInfo: { tool: { name: card.toolName || "show_proposal" } },
          },
        });
        return;
      }
      case "ui/notifications/initialized": {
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
        // Generic cards cannot silently open external URLs (prevents background exfiltration).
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
        // Only first-party ui://intelligence/review cards may post to the owner's bot thread.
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
      case "tools/call": {
        // Security invariant: only first-party ui://intelligence/review cards may call the
        // read-only `query` tool; generic bot-supplied cards have no access to /api/sql.
        if (!firstParty) {
          if (id !== undefined) replyError(id, -32601, "tools/call is only available to first-party apps");
          return;
        }
        const name = typeof params.name === "string" ? params.name : "";
        if (name !== "query") {
          if (id !== undefined) replyError(id, -32601, "only read-only query tool is allowed");
          return;
        }
        const args = isObj(params.arguments) ? params.arguments : {};
        const sql = typeof args.query === "string" ? args.query : "";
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

  return {
    element: wrap,
    iframe,
    destroy(): void {
      if (destroyed) return;
      postToApp({ jsonrpc: "2.0", method: "ui/resource-teardown", params: {} });
      destroyed = true;
      win.removeEventListener("message", onMessage);
      mq?.removeEventListener?.("change", onThemeChange);
    },
  };
}

/**
 * renderPageCard creates a compact, clickable Living Page preview card below a bot message.
 * Clicking the card opens the formatted page in the slide-over Pages drawer; clicking the direct
 * link opens the permalink in a new tab.
 */
export function renderPageCard(
  card: BotStreamCard,
  onOpenPage: (card: BotStreamCard) => void,
  doc: Document = document,
): HTMLElement {
  const box = doc.createElement("div");
  box.className = "bot-page-card";
  box.dataset.cardId = card.id;
  box.dataset.pageCard = card.pageName || card.pagePath || "";
  box.setAttribute("role", "button");
  box.tabIndex = 0;

  const icon = doc.createElement("span");
  icon.className = "page-icon";
  icon.setAttribute("aria-hidden", "true");
  icon.textContent = "📄";

  const info = doc.createElement("div");
  info.className = "page-info";
  const title = doc.createElement("div");
  title.className = "page-title";
  title.textContent = card.title || card.pageName || "Living page";
  const path = doc.createElement("div");
  path.className = "page-path";
  path.textContent = card.pagePath || "";
  info.append(title, path);
  if (card.excerpt) {
    const excerpt = doc.createElement("div");
    excerpt.className = "page-excerpt";
    excerpt.textContent = card.excerpt;
    info.append(excerpt);
  }

  box.append(icon, info);

  const safeURL = isSafeOpenLinkURL(card.url || "");
  if (safeURL) {
    const link = doc.createElement("a");
    link.className = "page-link";
    link.href = safeURL;
    link.target = "_blank";
    link.rel = "noopener noreferrer";
    link.textContent = "Open ↗";
    link.addEventListener("click", (e) => e.stopPropagation());
    box.append(link);
  }

  box.addEventListener("click", () => onOpenPage(card));
  box.addEventListener("keydown", (e) => {
    if (e.key === "Enter" || e.key === " ") {
      e.preventDefault();
      onOpenPage(card);
    }
  });

  return box;
}
