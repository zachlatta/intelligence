// The workspace's reads: read-only SQL through /api/sql, shown at once from the last answer and
// asked again when shown, after a change here (refresh) and when a bot's stream says it moved.

import { useEffect, useSyncExternalStore } from "react";
import { querySQLRows } from "../api/client";
import { sqlLiteral, SKILLS_DIR } from "../bots/logic";

interface Answer {
  rows: unknown[][] | undefined;
  error: string;
}

const EMPTY: Answer = { rows: undefined, error: "" };
const answers = new Map<string, Answer>();
const listeners = new Set<() => void>();
const shown = new Map<string, number>();
const came = new Map<string, number>(); // by query, which ask its rows are the answer to
let asks = 0;

async function ask(query: string): Promise<void> {
  const mine = ++asks;
  let answer: Answer;
  try {
    const rows = await querySQLRows(query, { redirectOnUnauthorized: true });
    if (mine < (came.get(query) ?? 0)) return; // the answer to a later ask is in already
    came.set(query, mine);
    answer = { rows, error: "" };
  } catch (err) {
    if (mine < (came.get(query) ?? 0)) return;
    answer = { rows: answers.get(query)?.rows, error: err instanceof Error ? err.message : String(err) };
  }
  if (JSON.stringify(answer) === JSON.stringify(answers.get(query))) return;
  answers.set(query, answer);
  for (const fn of [...listeners]) fn();
}

/** refresh asks every query on the page again. */
export async function refresh(): Promise<void> {
  await Promise.all([...shown.keys()].map(ask));
}

export function resetQueriesForTest(): void {
  answers.clear();
}

const subscribe = (fn: () => void): (() => void) => {
  listeners.add(fn);
  return () => listeners.delete(fn);
};

/** useQuery is query's rows: undefined until the first answer. "" asks nothing. */
export function useQuery(query: string): Answer {
  useEffect(() => {
    if (!query) return;
    shown.set(query, (shown.get(query) ?? 0) + 1);
    void ask(query);
    return () => {
      const n = (shown.get(query) ?? 1) - 1;
      if (n) shown.set(query, n);
      else shown.delete(query);
    };
  }, [query]);
  return useSyncExternalStore(subscribe, () => answers.get(query) ?? EMPTY);
}

/** opening is a file the workspace shows in its editor when it next opens. */
export const opening = { path: "" };

const PAGE_NAME = "^pages/[A-Za-z0-9][A-Za-z0-9._-]{0,199}[.]md$";

export function livingPagesQuery(botId: string): string {
  return `SELECT substr(path, 7, length(path) - 9) FROM bot_files WHERE bot_id = ${sqlLiteral(botId)}::uuid AND path ~ ${sqlLiteral(PAGE_NAME)} ORDER BY path LIMIT 200`;
}

export function filesQuery(botId: string): string {
  return `SELECT path, origin_class, size_bytes, revision, updated_at FROM bot_files WHERE bot_id = ${sqlLiteral(botId)}::uuid ORDER BY path LIMIT 1000`;
}

export interface FileRow {
  path: string;
  origin: string;
  size: number;
  revision: number;
  updatedAt: string;
}

export interface FileGroups {
  pages: FileRow[];
  memory: FileRow[];
  skills: FileRow[];
  soul: FileRow[];
}

/** pageName is a living page's name (pages/<name>.md), else "". */
export function pageName(path: string): string {
  return new RegExp(PAGE_NAME).test(path) ? path.slice(6, -3) : "";
}

/** groupFiles sorts a bot's files into the workspace's tabs; what is nothing else is with its memory, last. */
export function groupFiles(rows: unknown[][]): FileGroups {
  const g: FileGroups = { pages: [], memory: [], skills: [], soul: [] };
  const other: FileRow[] = [];
  for (const r of rows) {
    const f: FileRow = { path: String(r[0]), origin: String(r[1]), size: Number(r[2]), revision: Number(r[3]), updatedAt: String(r[4]) };
    if (pageName(f.path)) g.pages.push(f);
    else if (f.path === "SOUL.md" || f.path === "AGENTS.md") g.soul.push(f);
    else if (f.path === "MEMORY.md" || f.path === "USER.md" || f.path.startsWith("memory/")) g.memory.push(f);
    else if (f.path.startsWith(`${SKILLS_DIR}/`)) g.skills.push(f);
    else other.push(f);
  }
  g.memory.push(...other);
  return g;
}

/** originLabel says where a file's content came from (as bots_pages.go originLabel). */
export function originLabel(origin: string): string {
  return { external_untrusted: "external agent (untrusted)", system: "template", reflect: "reflection" }[origin] ?? origin;
}

export function routinesQuery(botId: string): string {
  return `SELECT id::text, name, instructions, coalesce(cron, ''), tz, gate_command, overlap_policy, model_class, status, status_reason,
every_seconds, run_at, next_at, isolated_session, max_consecutive_failures, fired, skipped, posts_to_main,
(SELECT r.too_late_after FROM bot_routines r WHERE r.id = bot_routine_status.id), host, host_off,
(SELECT b.host FROM bots b WHERE b.id = bot_routine_status.bot_id)
FROM bot_routine_status WHERE bot_id = ${sqlLiteral(botId)}::uuid
ORDER BY CASE status WHEN 'active' THEN 0 WHEN 'auto_paused' THEN 1 WHEN 'paused' THEN 2 ELSE 3 END, created_at LIMIT 200`;
}

export interface RoutineRow {
  id: string;
  name: string;
  instructions: string;
  cron: string;
  tz: string;
  gate: string;
  overlap: string;
  modelClass: string;
  status: string;
  statusReason: string;
  everySeconds: number | null;
  runAt: string;
  tooLateAfter: string;
  host: string; // its own computer; "" for the bot's
  hostOff: string; // why it does not run there now, while it is active
  botHost: string;
  nextAt: string;
  isolated: boolean;
  maxFailures: number;
  fired: number;
  skipped: number;
  postsToMain: boolean;
}

export function routineRow(r: unknown[]): RoutineRow {
  const text = (i: number): string => (r[i] == null ? "" : String(r[i]));
  return {
    id: text(0), name: text(1), instructions: text(2), cron: text(3), tz: text(4), gate: text(5), overlap: text(6), modelClass: text(7),
    status: text(8), statusReason: text(9), everySeconds: r[10] == null ? null : Number(r[10]), runAt: text(11), nextAt: text(12),
    isolated: r[13] === true, maxFailures: Number(r[14]), fired: Number(r[15]), skipped: Number(r[16]), postsToMain: r[17] === true, tooLateAfter: text(18), host: text(19), hostOff: text(8) === "active" ? text(20) : "", botHost: text(21),
  };
}

/** firingsQuery is a routine's newest firings, with what became of each one's turn. */
export function firingsQuery(routineId: string): string {
  return `SELECT f.id::text, f.kind, f.status, f.reason, f.gate_summary, coalesce(t.status, ''), f.fired_by, coalesce(f.slot, f.at)
FROM bot_routine_firings f LEFT JOIN bot_turns t ON t.id = f.turn_id
WHERE f.routine_id = ${sqlLiteral(routineId)}::uuid ORDER BY f.at DESC, f.id DESC LIMIT 20`;
}

/** firingLabel tells a firing's kinds apart, with a badge colour. */
export function firingLabel(status: string, turnStatus: string): [string, string] {
  switch (status) {
    case "gate_skipped":
      return ["gate skipped · no model run", "green"];
    case "gate_failed":
      return ["gate failed", "red"];
    case "gating":
      return ["gate running", "blue"];
    case "skipped":
      return ["skipped", "orange"];
    case "expired":
      return ["too late · did not run", "orange"];
  }
  switch (turnStatus) {
    case "failed":
      return ["started · turn failed", "red"];
    case "canceled":
      return ["started · canceled", "orange"];
    case "succeeded":
      return ["started · done", "green"];
  }
  return ["started", "blue"];
}

/** everyText is an interval as people and the API write it: "30m", "2h", "1h30m", "45s". */
export function everyText(seconds: number): string {
  const h = Math.floor(seconds / 3600);
  const m = Math.floor((seconds % 3600) / 60);
  const s = seconds % 60;
  return `${h ? `${h}h` : ""}${m ? `${m}m` : ""}${s ? `${s}s` : ""}` || "0s";
}

const CRON_DAYS: Record<string, string> = {
  "*": "daily", "1-5": "weekdays", "0,6": "weekends", "6,0": "weekends", "0": "Sundays", "7": "Sundays", "1": "Mondays",
  "2": "Tuesdays", "3": "Wednesdays", "4": "Thursdays", "5": "Fridays", "6": "Saturdays",
};

/** cadenceText is when a routine runs, in words (internal/schedule CadenceText); a one-off's time is shown apart. */
export function cadenceText(r: Pick<RoutineRow, "cron" | "everySeconds" | "runAt">): string {
  if (r.runAt) return "once";
  if (r.everySeconds !== null) return `every ${everyText(r.everySeconds)}`;
  const f = r.cron.trim().split(/\s+/);
  const n = /^(0|[1-9]\d*)$/;
  const [m = "", h = "", dom, mon, dow = ""] = f;
  if (f.length === 5 && dom === "*" && mon === "*" && n.test(m)) {
    if (h === "*" && dow === "*") return `hourly at :${m.padStart(2, "0")}`;
    const days = CRON_DAYS[dow];
    if (n.test(h) && days) return `${days} at ${h.padStart(2, "0")}:${m.padStart(2, "0")}`;
  }
  return `cron ${r.cron}`;
}

export function settingsQuery(botId: string): string {
  return `SELECT name, emoji, role, is_primary, coalesce(model_group_id::text, ''), coalesce(bg_model_group_id::text, ''), provider, model, thinking,
bg_provider, bg_model, bg_thinking, runtime, host, notify_policy, coalesce(quiet_hours->>'start', ''), coalesce(quiet_hours->>'end', ''),
coalesce(quiet_hours->>'tz', ''), repo, repo_url, prefer_model, bg_prefer_model, owner_main,
(SELECT b.comms_wakes_enabled FROM bots b WHERE b.id = bot_status.id), allow_emergency_notices, coalesce(max_turns::text, ''),
reflect_enabled, reflect_every_hours, last_reflected_at, last_reflect_status, last_reflect_summary,
(SELECT coalesce(b.max_goals::text, '') FROM bots b WHERE b.id = bot_status.id) FROM bot_status WHERE id = ${sqlLiteral(botId)}::uuid`;
}

/** archivedQuery says of an archived bot whether what it was is kept, and how many goals, access and routines ended with it (internal/bot comebackOf). */
export function archivedQuery(botId: string): string {
  return `SELECT EXISTS (SELECT 1 FROM bot_archives a WHERE a.bot_id = b.id AND a.archived_at = b.deleted_at AND a.restored_at IS NULL AND a.status IS NOT NULL),
(SELECT count(*) FROM bot_goals g WHERE g.bot_id = b.id AND g.status = 'canceled' AND g.pause_reason = 'bot archived' AND g.updated_at >= b.deleted_at),
(SELECT count(*) FROM agent_approval_token_status t WHERE t.bot_id = b.id AND (t.revoke_reason = 'bot archived' AND t.revoked_at = b.deleted_at AND t.expires_at > t.revoked_at
  OR t.status = 'denied' AND t.decision_note = 'bot archived' AND t.decided_at = b.deleted_at AND t.request_expires_at > t.decided_at)),
(SELECT count(*) FROM bot_routines r WHERE r.bot_id = b.id AND r.status = 'ended' AND r.status_reason = 'bot deleted')
FROM bots b WHERE b.id = ${sqlLiteral(botId)}::uuid AND b.deleted_at IS NOT NULL`;
}

export function alertKeysQuery(botId: string): string {
  return `SELECT id::text, name, prefix, created_at, expires_at, last_used_at, revoked_at, revoked_at IS NULL AND expires_at > now() AS active
FROM credentials WHERE kind = 'bot_alert' AND owner_id = ${sqlLiteral(botId)}::uuid
ORDER BY active DESC, created_at DESC, id DESC LIMIT 100`;
}

export interface AlertKeyRow {
  id: string;
  deviceName: string;
  prefix: string;
  createdAt: string;
  expiresAt: string;
  lastUsedAt: string;
  revokedAt: string;
  active: boolean;
}

export function alertKeyRow(r: unknown[]): AlertKeyRow {
  const text = (i: number): string => (r[i] == null ? "" : String(r[i]));
  return {
    id: text(0),
    deviceName: text(1),
    prefix: text(2),
    createdAt: text(3),
    expiresAt: text(4),
    lastUsedAt: text(5),
    revokedAt: text(6),
    active: r[7] === true,
  };
}

// What the bot forms offer. The first group is a new bot's foreground: S Tier, once Frontier Models.
export const GROUPS_QUERY = `SELECT id::text, name FROM model_groups WHERE deleted_at IS NULL ORDER BY 'frontier_models_model' = ANY(token || token_aliases) DESC, lower(name), token`;
export const HOSTS_QUERY = `SELECT name FROM host_status WHERE NOT archived ORDER BY name`;
/** ROUTINE_HOSTS_QUERY is the hosts that a routine may be given for its own (internal/bot checkRoutineHost): always on, with a folder for each lane. */
export const ROUTINE_HOSTS_QUERY = `SELECT s.name FROM host_status s JOIN hosts h ON h.name = s.name WHERE NOT s.archived AND NOT h.ephemeral AND NOT h.intermittent AND 'bot_lanes' = ANY (h.features) ORDER BY s.name`;
export const MODELS_QUERY = `SELECT DISTINCT ON (p.provider, p.id) p.provider || '/' || p.id, p.provider || ' · ' || coalesce(nullif(p.label, ''), p.id)
FROM provider_models p WHERE NOT EXISTS (SELECT 1 FROM settings ps WHERE ps.account_id IS NULL AND ps.scope = 'provider' AND ps.key = p.provider AND ps.value->>'enabled' = 'false')
ORDER BY p.provider, p.id, p.position`;
