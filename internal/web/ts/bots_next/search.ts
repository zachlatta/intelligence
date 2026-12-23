// Message search for /bots: read-only SQL via search_bot_messages() and snippet highlighting.
// No DOM here: bots_next.test.ts tests every helper directly.

import { sqlLiteral } from "../bots/logic";

export interface MessageHit {
  id: number;
  botId: string;
  botSlug: string;
  botName: string;
  archived: boolean;
  threadId: string;
  isDefaultThread: boolean;
  role: string;
  fromOwner: boolean;
  sender: string;
  snippet: string;
  createdAt: string;
  betweenBots: boolean;
}

export interface SnippetPart {
  text: string;
  hit: boolean;
}

const MAX_TERMS = 8;
/** Minimum trimmed query length that triggers message search. */
export const MIN_MESSAGE_QUERY = 2;

/** searchTerms splits a user query into unique, non-empty whitespace-separated terms (capped at 8). */
export function searchTerms(query: string): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  for (const raw of query.trim().split(/\s+/)) {
    if (!raw) continue;
    const key = raw.toLowerCase();
    if (seen.has(key)) continue;
    seen.add(key);
    out.push(raw);
    if (out.length >= MAX_TERMS) break;
  }
  return out;
}

/** messageSearchQuery builds the read-only SQL query sent to /api/sql for /bots message search (2+ chars). */
export function messageSearchQuery(query: string, limit = 50, offset = 0): string {
  const q = query.trim();
  if (q.length < MIN_MESSAGE_QUERY) return "";
  const lim = Math.max(1, Math.min(200, Math.trunc(limit)));
  const off = Math.max(0, Math.min(5000, Math.trunc(offset)));
  return off > 0
    ? `SELECT id, bot_id, bot_slug, bot_name, archived, thread_id, is_default_thread, role, from_owner, sender, snippet, created_at, between_bots FROM search_bot_messages(${sqlLiteral(q)}, ${lim}, ${off})`
    : `SELECT id, bot_id, bot_slug, bot_name, archived, thread_id, is_default_thread, role, from_owner, sender, snippet, created_at, between_bots FROM search_bot_messages(${sqlLiteral(q)}, ${lim})`;
}

function asBool(v: unknown): boolean {
  return v === true || v === "true" || v === "t";
}

export function parseSearchRow(r: unknown[]): MessageHit {
  return {
    id: Number(r[0]),
    botId: String(r[1] ?? ""),
    botSlug: String(r[2] ?? ""),
    botName: String(r[3] ?? ""),
    archived: asBool(r[4]),
    threadId: String(r[5] ?? ""),
    isDefaultThread: asBool(r[6]),
    role: String(r[7] ?? ""),
    fromOwner: asBool(r[8]),
    sender: String(r[9] ?? ""),
    snippet: String(r[10] ?? ""),
    createdAt: String(r[11] ?? ""),
    betweenBots: asBool(r[12]),
  };
}

/** hitSpeaker is the plain label for who said a matched message. */
export function hitSpeaker(h: Pick<MessageHit, "fromOwner" | "sender" | "role" | "botName">): string {
  if (h.fromOwner) return "You";
  if (h.sender) return h.sender;
  return h.role === "bot" ? h.botName : "System";
}

const ATTACHMENT_REF = /\[attachment:[0-9a-f-]{36}\]/gi;

function cleanLine(s: string): string {
  return s
    .replace(ATTACHMENT_REF, "[file]")
    .replace(/^\s*(?:#{1,6}\s+|>\s+|[-*+]\s+)/, "")
    .replace(/\s+/g, " ")
    .trim();
}

/**
 * snippetSegments picks the best matching line from body, trims it around the earliest match,
 * and splits it into plain and highlighted segments for all query terms (case-insensitive).
 */
export function snippetSegments(body: string, query: string, maxLen = 140): SnippetPart[] {
  const terms = searchTerms(query).map((t) => t.toLowerCase());
  const lines = body.split(/\r?\n/).map(cleanLine).filter(Boolean);
  if (!lines.length) return [];
  if (!terms.length) return [{ text: trimLine(lines[0] ?? "", 0, maxLen), hit: false }];

  let bestLine = lines[0] ?? "";
  let bestScore = -1;
  for (const line of lines) {
    const low = line.toLowerCase();
    let score = 0;
    for (const t of terms) if (low.includes(t)) score++;
    if (score > bestScore) {
      bestScore = score;
      bestLine = line;
      if (score === terms.length) break;
    }
  }

  const lowBest = bestLine.toLowerCase();
  let firstAt = -1;
  for (const t of terms) {
    const idx = lowBest.indexOf(t);
    if (idx >= 0 && (firstAt < 0 || idx < firstAt)) firstAt = idx;
  }
  const excerpt = trimLine(bestLine, firstAt < 0 ? 0 : firstAt, maxLen);
  return highlightTerms(excerpt, terms);
}

function trimLine(line: string, focus: number, maxLen: number): string {
  if (line.length <= maxLen) return line;
  const lead = Math.min(36, Math.floor(maxLen / 3));
  let start = Math.max(0, focus - lead);
  let end = Math.min(line.length, start + maxLen);
  if (end - start < maxLen) start = Math.max(0, end - maxLen);
  return `${start > 0 ? "…" : ""}${line.slice(start, end).trim()}${end < line.length ? "…" : ""}`;
}

function highlightTerms(text: string, lowerTerms: string[]): SnippetPart[] {
  const low = text.toLowerCase();
  const spans: [number, number][] = [];
  for (const t of lowerTerms) {
    if (!t) continue;
    let pos = 0;
    while (pos < low.length) {
      const i = low.indexOf(t, pos);
      if (i < 0) break;
      spans.push([i, i + t.length]);
      pos = i + t.length;
    }
  }
  if (!spans.length) return [{ text, hit: false }];
  spans.sort((a, b) => a[0] - b[0] || b[1] - a[1]);
  const merged: [number, number][] = [];
  for (const [s, e] of spans) {
    const prev = merged[merged.length - 1];
    if (prev && s <= prev[1]) prev[1] = Math.max(prev[1], e);
    else merged.push([s, e]);
  }
  const out: SnippetPart[] = [];
  let cur = 0;
  for (const [s, e] of merged) {
    if (s > cur) out.push({ text: text.slice(cur, s), hit: false });
    out.push({ text: text.slice(s, e), hit: true });
    cur = e;
  }
  if (cur < text.length) out.push({ text: text.slice(cur), hit: false });
  return out;
}
