// What a turn did, for its place in the chat (work.tsx): the line it folds to, the list of all its steps, and
// what is behind one, which is read only once the reader opens it.

import type { BotSSEEventMap, BotStreamDid, BotStreamStep, BotStreamWork } from "../api/types.gen";
import { querySQLRows } from "../api/client";
import { openSSEStream } from "../api/sse";
import { elapsed, sqlLiteral } from "../bots/logic";

const many = (n: number, one: string, more = `${one}s`): string => `${n} ${n === 1 ? one : more}`;

/** workText is what a turn that ended did, in one line: the two things that say most, and how long it took. */
export function workText(work: BotStreamWork | null | undefined, ms: number): string {
  const { files = 0, commands = 0, reads = 0, searches = 0, pages = 0, other = 0, thoughts = 0 } = work ?? {};
  const did = [
    files && `changed ${many(files, "file")}`, commands && `ran ${many(commands, "command")}`, reads && `read ${many(reads, "file")}`,
    searches && `searched ${searches === 1 ? "once" : `${searches} times`}`, pages && `read ${many(pages, "web page")}`, other && `used ${many(other, "tool")}`,
  ].filter(Boolean).slice(0, 2).join(" and ");
  const took = ms >= 1000 ? elapsed(ms) : "";
  if (did) return did.charAt(0).toUpperCase() + did.slice(1) + (took && ` · ${took}`);
  if (thoughts) return took ? `Thought for ${took}` : "Thought it through";
  return took ? `Worked for ${took}` : "What it did";
}

const LIST_MS = 15_000;

/** turnSteps is the list of all that a turn did, on a stream that ends (GET /api/bots/{id}/stream?work=). */
export function turnSteps(botId: string, threadId: string, turnId: string): Promise<BotStreamDid> {
  return new Promise((resolve, reject) => {
    const done = (fn: () => void): void => {
      clearTimeout(timer);
      stream.close();
      fn();
    };
    const failed = (): void => done(() => reject(new Error("The steps did not load.")));
    const timer = setTimeout(failed, LIST_MS);
    const q = new URLSearchParams({ thread: threadId, work: turnId });
    const stream = openSSEStream<BotSSEEventMap>(`/api/bots/${encodeURIComponent(botId)}/stream?${q.toString()}`, {
      events: ["work"], on: { work: (did) => done(() => resolve(did)) }, onError: failed,
    });
  });
}

/** allSteps is a turn's steps: the ones known here, after those of did, its list, that come before them; or did alone once it is whole, read when the turn was done. */
export function allSteps(known: BotStreamStep[], did: BotStreamDid | null, whole: boolean): BotStreamStep[] {
  if (!did) return known;
  const start = known[0]?.seq ?? Infinity;
  return whole ? did.steps : [...did.steps.filter((s) => s.seq < start), ...known];
}

/** Source is whose transcript a step is in. */
export interface Source {
  host: string;
  agentId: string;
}

/** Entry is one call or thought behind a step, as much of it as was asked for. */
export interface Entry {
  seq: number;
  type: string; // shell, read, edit, write, search, fetch, ...; "" for a thought
  status: string;
  what: string; // the command, path, question or address
  body: string; // what it answered, or the thought
  diff: string;
  error: string;
  exit: number;
  cut: boolean; // there is more than this
}

/** Detail is what is behind a step; more: it stands for more calls than these. */
export interface Detail {
  entries: Entry[];
  more: boolean;
}

/** A step opens with this much. Show more asks for more, and what is still cut then is on the transcript's own page. */
const FIRST = { calls: 5, chars: 4000, lines: 30 };
const MORE = { calls: 40, chars: 60_000, lines: Infinity };

/** detailQuery reads a step's entries from the transcript, each text cut to chars, and one more entry than calls to know of it. */
export function detailQuery(from: Source, step: BotStreamStep, calls: number, chars: number): string {
  const kind = step.thinking ? "reasoning" : "tool_call";
  const own = step.thinking ? "" : " AND coalesce(item->'detail'->>'type', '') <> 'plain_text' AND tool <> 'ToolSearch'";
  return `SELECT seq_start, type, status, left(what, 4000), left(body, ${chars}), left(diff, ${chars}), left(error, 2000), exit,
length(what) > 4000 OR length(body) > ${chars} OR length(diff) > ${chars}
FROM (SELECT seq_start, status, coalesce(d->>'type', '') AS type,
  coalesce(d->>'command', d->>'filePath', d->>'query', d->>'url', d->>'description', d->>'input', '') AS what,
  CASE WHEN kind = 'reasoning' THEN text ELSE coalesce(d->>'output', d->>'content', d->>'result', d->>'text', d->>'log',
    CASE WHEN jsonb_typeof(d->'filePaths') = 'array' THEN (SELECT string_agg(p, chr(10)) FROM jsonb_array_elements_text(d->'filePaths') p) END, '') END AS body,
  coalesce(nullif(d->>'unifiedDiff', ''), concat_ws(chr(10), '-' || replace(nullif(d->>'oldString', ''), chr(10), chr(10) || '-'), '+' || replace(nullif(d->>'newString', ''), chr(10), chr(10) || '+'))) AS diff,
  coalesce(item->'error'->>'message', item->>'error', '') AS error, coalesce(d->>'exitCode', '0') AS exit
  FROM (SELECT *, item->'detail' AS d FROM transcript_entries
    WHERE host = ${sqlLiteral(from.host)} AND agent_id = ${sqlLiteral(from.agentId)} AND seq_start BETWEEN ${Number(step.seq)} AND ${Number(step.end ?? step.seq)} AND kind = '${kind}'${own}
    ORDER BY seq_start LIMIT ${calls + 1}) e) x ORDER BY seq_start`;
}

/** headOf is the first lines of text, and whether that is not all of it. */
export function headOf(text: string, lines: number): [string, boolean] {
  let at = -1;
  for (let n = 0; n < lines; n++) {
    at = text.indexOf("\n", at + 1);
    if (at < 0) return [text, false];
  }
  return [text.slice(0, at), true];
}

/** pretty lays JSON out in lines; any other text is as it is. */
function pretty(text: string): string {
  if (!/^\s*[{[]/.test(text)) return text;
  try {
    return JSON.stringify(JSON.parse(text), null, 2);
  } catch {
    return text;
  }
}

/** stepDetail reads what is behind a step: how it begins, or with more as much as the chat shows. */
export async function stepDetail(from: Source, step: BotStreamStep, more: boolean): Promise<Detail> {
  const { calls, chars, lines } = more ? MORE : FIRST;
  const rows = await querySQLRows(detailQuery(from, step, calls, step.n && more ? chars / 4 : chars), { redirectOnUnauthorized: true });
  const entries = rows.slice(0, calls).map((r): Entry => {
    const [seq, type, status, what, body, diff, error, exit, over] = r;
    const text = String(body ?? "").replace(/\s+$/, "");
    const [head, cutBody] = headOf(type === "unknown" ? pretty(text) : text, lines);
    const [lead, cutDiff] = headOf(String(diff ?? ""), lines);
    const known = type === "unknown" ? pretty(String(what ?? "")) : String(what ?? "");
    return { seq: Number(seq), type: String(type ?? ""), status: String(status ?? ""), what: known, body: head, diff: lead, error: String(error ?? ""), exit: Number(exit) || 0, cut: over === true || cutBody || cutDiff };
  });
  return { entries, more: rows.length > calls };
}
