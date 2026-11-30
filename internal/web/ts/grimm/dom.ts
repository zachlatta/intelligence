// Shared DOM, formatting, and API helpers for Grimm.

export const PROVIDER: Record<string, string> = {
  claude: "Claude",
  codex: "Codex",
  antigravity: "Antigravity",
};

export const ICONS: Record<string, string> = {
  hire: "＋",
  say: "✉",
  peek: "👁",
  wait: "⏳",
  stop: "■",
  archive: "⌫",
  roster: "☰",
  quota: "◔",
  directive: "§",
  bus: "⇄",
  shell: "$",
  read: "📄",
  edit: "✎",
  search: "⌕",
  tool: "•",
};

export const $ = <T extends Element = HTMLElement>(sel: string, rootEl: ParentNode = document): T | null =>
  rootEl.querySelector<T>(sel);

export const $$ = <T extends Element = HTMLElement>(sel: string, rootEl: ParentNode = document): T[] =>
  Array.from(rootEl.querySelectorAll<T>(sel));

const escMap: Record<string, string> = {
  "&": "&amp;",
  "<": "&lt;",
  ">": "&gt;",
  '"': "&quot;",
  "'": "&#39;",
};

export function esc(s: unknown): string {
  return String(s ?? "").replace(/[&<>"']/g, (c) => escMap[c] ?? c);
}

export function errMsg(e: unknown): string {
  return e instanceof Error ? e.message : String(e ?? "");
}

export function el<K extends keyof HTMLElementTagNameMap>(
  tag: K,
  cls?: string,
  html?: string,
): HTMLElementTagNameMap[K] {
  const e = document.createElement(tag);
  if (cls) e.className = cls;
  if (html !== undefined) e.innerHTML = html;
  return e;
}

export function shortTime(iso: string | undefined): string {
  return iso ? new Date(iso).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" }) : "";
}

export function since(iso: string | undefined): string {
  if (!iso) return "";
  const s = Math.max(0, (Date.now() - new Date(iso).getTime()) / 1000);
  if (s < 60) return `${Math.floor(s)}s`;
  if (s < 3600) return `${Math.floor(s / 60)}m ${Math.floor(s % 60)}s`;
  return `${Math.floor(s / 3600)}h ${Math.floor((s % 3600) / 60)}m`;
}

export function provClass(p: string | undefined): string {
  return p && ["claude", "codex", "antigravity"].includes(p) ? "p-" + p : "p-other";
}

export const sqlText = (v: unknown): string => "'" + String(v).replace(/'/g, "''") + "'";

export async function api(method: string, path: string, body?: unknown): Promise<Record<string, unknown>> {
  const headers: Record<string, string> = {};
  const opts: RequestInit = { method, headers };
  if (body !== undefined) {
    headers["Content-Type"] = "application/json";
    opts.body = JSON.stringify(body);
  }
  const r = await fetch(path, opts);
  if (r.status === 401) {
    location.href = "/login?next=" + encodeURIComponent(location.pathname);
    throw new Error("signed out");
  }
  let data: Record<string, unknown> = {};
  const text = await r.text();
  try {
    data = text ? (JSON.parse(text) as Record<string, unknown>) : {};
  } catch (_) {
    data = { error: text };
  }
  if (!r.ok) {
    const msg =
      (typeof data.error === "string" && data.error)
      || (typeof data.message === "string" && data.message)
      || `${r.status} ${r.statusText}`;
    throw new Error(msg);
  }
  return data;
}

export async function sql(query: string): Promise<unknown[][]> {
  const r = await fetch("/api/sql", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ query }),
  });
  const body = (await r.json()) as { error?: string; rows?: unknown[][] };
  if (!r.ok) throw new Error(body.error || r.statusText);
  return body.rows || [];
}

export function shortModelName(model: string | undefined, thinking: string | undefined): string {
  const m = String(model || "").replace(/^claude-/, "");
  const thMap: Record<string, string> = { medium: "med", high: "high", low: "low", max: "max", minimal: "min" };
  const th = thMap[String(thinking || "").toLowerCase()] || (thinking ? String(thinking) : "");
  return th ? `${m} ${th}` : m;
}

export function shortPlanReason(reason: string | undefined): string {
  const r = String(reason || "");
  if (/login switch/i.test(r)) return "login switch";
  if (/unavailable/i.test(r)) return "unavail.";
  if (/stale|unknown/i.test(r)) return "stale";
  if (/disabled/i.test(r)) return "disabled";
  return r.length > 16 ? r.slice(0, 15) + "…" : r;
}

export function formatUnifiedDiff(text: string | undefined): string {
  return String(text || "").split("\n").map((line) => {
    let cls = "ctx";
    if (line.startsWith("@@")) cls = "hunk";
    else if (line.startsWith("+++") || line.startsWith("---") || line.startsWith("diff --git ") || line.startsWith("index ")) cls = "meta";
    else if (line.startsWith("+")) cls = "add";
    else if (line.startsWith("-")) cls = "del";
    return `<span class="g-dl ${cls}">${esc(line)}</span>`;
  }).join("");
}

export function formatBytes(n: number | null | undefined): string {
  if (n == null || n < 0) return "";
  if (n < 1024) return `${n} B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KiB`;
  return `${(n / (1024 * 1024)).toFixed(2)} MiB`;
}

export function parseLineRange(hash: string | undefined): { start: number; end: number } | null {
  const m = String(hash || "").match(/^#L(\d+)(?:-L?(\d+))?$/i);
  if (!m || !m[1]) return null;
  const start = parseInt(m[1], 10);
  const end = m[2] ? Math.max(start, parseInt(m[2], 10)) : start;
  return { start, end };
}

export function renderCodeLines(text: string | undefined, range: { start: number; end: number } | null): string {
  const lines = String(text ?? "").split("\n");
  const rows = lines.map((line, idx) => {
    const n = idx + 1;
    const hi = range && n >= range.start && n <= range.end ? " hi" : "";
    return `<div class="g-fline${hi}" data-line="${n}"><span class="g-fnum">${n}</span><span class="g-ftxt">${esc(line) || " "}</span></div>`;
  }).join("");
  return `<div class="g-fcode">${rows}</div>`;
}

export function safeRawBlobType(mediaType: string | undefined): string {
  const base = String(mediaType || "").split(";")[0]?.trim().toLowerCase() ?? "";
  if (["image/png", "image/jpeg", "image/gif", "image/webp", "application/pdf"].includes(base)) return base;
  return "text/plain; charset=utf-8";
}
