// Pure helpers for the Bots app (bots_next.tsx): request bodies from form values, the read-only SQL
// its workspace sends to /api/sql, and the chat's words. No DOM here: logic.test.ts tests them.

import type { BotPatch, BotQuietHours, BotRoutineSpec, BotSpec, BotStreamState, BotStreamTurn } from "../api/types.gen";

/** slugify makes a bot slug from its name: lower-case letters, digits and single dashes, at most 48. */
export function slugify(name: string): string {
  const s = name
    .normalize("NFKD")
    .replace(/[̀-ͯ]/g, "")
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, "-")
    .replace(/^-+|-+$/g, "")
    .slice(0, 48)
    .replace(/-+$/g, "");
  return s || "bot";
}

/** splitModel reads "provider/model" (a model may itself hold slashes); a bare model has no provider. */
export function splitModel(v: string): { provider: string; model: string } {
  const t = v.trim();
  const i = t.indexOf("/");
  if (i <= 0) return { provider: "", model: t };
  return { provider: t.slice(0, i), model: t.slice(i + 1) };
}

/** BotFormValues are a bot form's fields, as plain values. */
export interface BotFormValues {
  name: string;
  emoji: string;
  avatarShape?: string; // its character, as chosen
  avatarColor?: string;
  slug?: string;
  role: string;
  template?: string;
  primary?: boolean;
  ownerMain?: boolean; // its main chat is only the owner and the bot
  allowEmergencyNotices?: boolean; // owner-only: allows --urgency emergency
  modelGroup: string; // a model group's id; "" for the fixed model alone
  bgModelGroup: string;
  preferModel: boolean; // with a group, the fixed model goes first and the group is its backup
  bgPreferModel: boolean;
  legacyPrompt?: boolean;
  reflectEnabled?: boolean; // it tidies its own memory and skills in the background
  reflectEveryHours?: string;
  model: string; // provider/model; may be empty with a group, whose fallback it is unless preferred
  thinking: string;
  bgModel: string;
  bgThinking: string;
  runtime: string;
  host: string;
  notifyPolicy: string;
  maxTurns?: string;
  maxGoals?: string;
  quietStart: string;
  quietEnd: string;
  quietTz: string;
  repo?: string;
  repoUrl?: string;
  commsWakes?: boolean; // topics may wake it; only the settings have it
}

function quietHours(v: BotFormValues, browserTz: string): BotQuietHours {
  if (!v.quietStart || !v.quietEnd) return {};
  return { start: v.quietStart, end: v.quietEnd, tz: v.quietTz.trim() || browserTz };
}

/** sharesCheckout: a bot's turns work in one checkout on its host, so its main chat cannot be apart from its other work (bot.sharesCheckout). */
export function sharesCheckout(v: Pick<BotFormValues, "runtime" | "repo" | "repoUrl">): boolean {
  return (v.runtime || "paseo") === "paseo" && !!((v.repo ?? "").trim() || (v.repoUrl ?? "").trim());
}

/** botSpec is the New bot form as POST /api/bots's body. */
export function botSpec(v: BotFormValues, browserTz = "UTC"): BotSpec {
  const fg = splitModel(v.model);
  const bg = splitModel(v.bgModel);
  const spec: BotSpec = {
    slug: (v.slug ?? "").trim() || slugify(v.name),
    name: v.name.trim(),
    emoji: v.emoji.trim(),
    role: v.role.trim(),
    primary: !!v.primary,
    template: v.template || "blank",
    modelGroup: v.modelGroup,
    bgModelGroup: v.bgModelGroup,
    preferModel: v.preferModel && !!v.modelGroup,
    bgPreferModel: v.bgPreferModel && !!v.bgModelGroup,
    legacyPrompt: !!v.legacyPrompt,
    provider: fg.provider,
    model: fg.model,
    thinking: v.thinking.trim(),
    bgProvider: bg.provider,
    bgModel: bg.model,
    bgThinking: v.bgThinking.trim(),
    runtime: v.runtime || "paseo",
    host: v.host,
    repo: (v.repo ?? "").trim(),
    repoUrl: (v.repoUrl ?? "").trim(),
    notifyPolicy: v.notifyPolicy || "important",
    allowEmergencyNotices: !!v.allowEmergencyNotices,
    quietHours: quietHours(v, browserTz),
    files: {},
  };
  if (v.avatarShape) spec.avatarShape = v.avatarShape;
  if (v.avatarColor) spec.avatarColor = v.avatarColor;
  if (v.ownerMain !== undefined) spec.ownerMain = v.ownerMain && !sharesCheckout(v); // left out, the server decides
  const turns = (v.maxTurns ?? "").trim();
  if (turns !== "") spec.maxTurns = Number(turns);
  const goals = (v.maxGoals ?? "").trim();
  if (goals !== "") spec.maxGoals = Number(goals);
  return spec;
}

/** botPatch is the settings form as PUT /api/bots/{id}'s body: every field it shows. */
export function botPatch(v: BotFormValues, browserTz = "UTC"): BotPatch {
  const fg = splitModel(v.model);
  const bg = splitModel(v.bgModel);
  const patch: BotPatch = {
    name: v.name.trim(),
    emoji: v.emoji.trim(),
    role: v.role.trim(),
    modelGroup: v.modelGroup,
    bgModelGroup: v.bgModelGroup,
    preferModel: v.preferModel && !!v.modelGroup,
    bgPreferModel: v.bgPreferModel && !!v.bgModelGroup,
    provider: fg.provider,
    model: fg.model,
    thinking: v.thinking.trim(),
    bgProvider: bg.provider,
    bgModel: bg.model,
    bgThinking: v.bgThinking.trim(),
    runtime: v.runtime,
    host: v.host,
    repo: (v.repo ?? "").trim(),
    repoUrl: (v.repoUrl ?? "").trim(),
    notifyPolicy: v.notifyPolicy,
    quietHours: quietHours(v, browserTz),
  };
  if (v.primary !== undefined) patch.primary = !!v.primary;
  if (v.ownerMain !== undefined) patch.ownerMain = v.ownerMain;
  if (v.legacyPrompt !== undefined) patch.legacyPrompt = v.legacyPrompt;
  if (v.commsWakes !== undefined) patch.commsWakesEnabled = v.commsWakes;
  if (v.allowEmergencyNotices !== undefined) patch.allowEmergencyNotices = v.allowEmergencyNotices;
  if (v.maxTurns !== undefined) patch.maxTurns = Number(v.maxTurns.trim()); // emptied: 0, the default
  if (v.maxGoals !== undefined) patch.maxGoals = Number(v.maxGoals.trim()); // emptied: 0, the default
  if (v.reflectEnabled !== undefined) patch.reflectEnabled = v.reflectEnabled;
  if (v.reflectEveryHours) patch.reflectEveryHours = Number(v.reflectEveryHours);
  return patch;
}

/** matchesRosterFilter reports whether a bot's searchable text matches all whitespace-separated query terms. */
export function matchesRosterFilter(haystack: string, query: string): boolean {
  const terms = query.trim().toLowerCase().split(/\s+/).filter(Boolean);
  if (!terms.length) return true;
  const hay = haystack.toLowerCase();
  return terms.every((t) => hay.includes(t));
}

/** RoutineFormValues are the routine form's fields. at and tooLateAfter are datetime-local values (the browser's zone). */
export interface RoutineFormValues {
  name: string;
  instructions: string;
  cadence: string; // cron, every or at
  cron: string;
  tz: string;
  every: string;
  at: string;
  tooLateAfter: string; // of a routine that runs once; "" for none
  gateCommand: string;
  overlapPolicy: string;
  modelClass: string;
  maxConsecutiveFailures: string;
  isolatedSession: boolean;
  postsToMain: boolean; // for the owner to read, where the main chat is only theirs
  host: string; // the computer it runs on; "" for the bot's own
}

/** routineSpec is the routine form as POST (or PUT) /api/bots/{id}/routines's body: exactly one cadence. */
export function routineSpec(v: RoutineFormValues, browserTz = "UTC"): BotRoutineSpec {
  const spec: BotRoutineSpec = {
    name: v.name.trim(),
    instructions: v.instructions,
    gateCommand: v.gateCommand.trim(),
    overlapPolicy: v.overlapPolicy || "skip",
    modelClass: v.modelClass || "background",
    isolatedSession: v.isolatedSession,
    postsToMain: v.postsToMain,
    host: v.host,
  };
  const max = v.maxConsecutiveFailures.trim();
  if (max !== "") spec.maxConsecutiveFailures = Number(max);
  if (v.cadence === "every") spec.every = v.every.trim();
  else if (v.cadence === "at") {
    spec.at = v.at ? new Date(v.at).toISOString() : "";
    spec.tooLateAfter = v.tooLateAfter ? new Date(v.tooLateAfter).toISOString() : "";
  } else {
    spec.cron = v.cron.trim();
    spec.tz = v.tz.trim() || browserTz;
  }
  return spec;
}

/** localInputValue is an instant as a datetime-local input's value, in the browser's zone. */
export function localInputValue(iso: string): string {
  const d = new Date(iso);
  if (isNaN(d.getTime())) return "";
  const pad = (n: number): string => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}T${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

/** sqlLiteral quotes s as a SQL string literal (standard strings: only ' is special; NUL dropped). */
export function sqlLiteral(s: string): string {
  return "'" + s.replace(/\0/g, "").replace(/'/g, "''") + "'";
}

const ATTACHMENT_ID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;

/** attachmentDataQuery reads the bytes (base64) of the attachments ids, skipping any id that is not one; "" for none. */
export function attachmentDataQuery(ids: string[]): string {
  const ok = [...new Set(ids.filter((id) => ATTACHMENT_ID.test(id)))];
  if (!ok.length) return "";
  return `SELECT id::text, media_type, encode(data, 'base64') FROM attachments WHERE id IN (${ok.map(sqlLiteral).join(", ")})`;
}

/** fileQuery reads one of the bot's files with what a safe write needs (sha256). */
export function fileQuery(botId: string, path: string): string {
  return `SELECT path, content, sha256, revision, origin_class, updated_by, updated_at FROM bot_files WHERE bot_id = ${sqlLiteral(botId)}::uuid AND path = ${sqlLiteral(path)}`;
}

/** revisionsQuery lists a file's revisions, newest first. */
export function revisionsQuery(botId: string, path: string): string {
  return `SELECT revision, op, origin_class, actor, at, size_bytes, content FROM bot_file_revisions WHERE bot_id = ${sqlLiteral(botId)}::uuid AND path = ${sqlLiteral(path)} ORDER BY revision DESC LIMIT 50`;
}

/** goalsQuery lists a bot's goals through read-only /api/sql, open goals first. */
export function goalsQuery(botId: string): string {
  return `SELECT id::text, bot_id::text, thread_id::text, title, objective, criteria, status, created_by,
round_count, max_rounds, stall_count, stall_limit, audit_done, tokens_used, elapsed_ms,
last_progress, blocked_reason, pause_reason, audit_summary, created_at, updated_at, completed_at,
(SELECT bot_goal_limit(b) FROM bots b WHERE b.id = bot_goals.bot_id)
FROM bot_goals WHERE bot_id = ${sqlLiteral(botId)}::uuid
ORDER BY CASE status WHEN 'needs_input' THEN 0 WHEN 'active' THEN 1 WHEN 'auditing' THEN 2 WHEN 'queued' THEN 3 WHEN 'paused' THEN 4 ELSE 5 END,
CASE WHEN status = 'queued' THEN extract(epoch FROM created_at) ELSE -extract(epoch FROM updated_at) END
LIMIT 50`;
}

/** goalEventsQuery lists a goal's lifecycle and checkpoint events through read-only /api/sql, newest first. */
export function goalEventsQuery(goalId: string): string {
  return `SELECT id, round, kind, decision, made_progress, reason, summary, created_at
FROM bot_goal_events WHERE goal_id = ${sqlLiteral(goalId)}::uuid
ORDER BY id DESC LIMIT 30`;
}

// Marks around a search hit's matched words; ts_headline puts them in, highlightSegments takes them out.
export const HIT_START = "\u0002";
export const HIT_STOP = "\u0003";

/** searchQuery is a full-text search of the bot's files (the GIN-indexed expression), best first. */
export function searchQuery(botId: string, q: string): string {
  const query = sqlLiteral(q);
  const opts = sqlLiteral(`StartSel=${HIT_START}, StopSel=${HIT_STOP}, MaxWords=24, MinWords=8, MaxFragments=2`);
  return `SELECT path, ts_headline('english', content, websearch_to_tsquery('english', ${query}), ${opts}) FROM bot_files
WHERE bot_id = ${sqlLiteral(botId)}::uuid AND to_tsvector('english'::regconfig, path || ' ' || content) @@ websearch_to_tsquery('english', ${query})
ORDER BY ts_rank(to_tsvector('english'::regconfig, path || ' ' || content), websearch_to_tsquery('english', ${query})) DESC, path LIMIT 30`;
}

/** highlightSegments splits a headline into text and matched words, for the page to build as text nodes. */
export function highlightSegments(headline: string): { text: string; hit: boolean }[] {
  const out: { text: string; hit: boolean }[] = [];
  let rest = headline;
  while (rest) {
    const a = rest.indexOf(HIT_START);
    if (a < 0) {
      out.push({ text: rest, hit: false });
      break;
    }
    if (a > 0) out.push({ text: rest.slice(0, a), hit: false });
    const b = rest.indexOf(HIT_STOP, a + 1);
    const end = b < 0 ? rest.length : b;
    out.push({ text: rest.slice(a + 1, end), hit: true });
    rest = b < 0 ? "" : rest.slice(b + 1);
  }
  return out.filter((s) => s.text !== "");
}

/** SKILLS_DIR is the bot's own skills directory (hostclient.BotSkillsDir): a SKILL.md in a directory per skill. */
export const SKILLS_DIR = "skills";

/** newFilePath is where a new file of a kind lives: pages/<name>.md, memory/<name>.md, or a skill's SKILL.md in SKILLS_DIR. */
export function newFilePath(kind: string, name: string): string {
  const n = name.trim().replace(/\.md$/i, "").replace(/[^A-Za-z0-9._-]+/g, "-").replace(/^[-.]+|-+$/g, "");
  if (!n) return "";
  switch (kind) {
    case "pages":
      return `pages/${n}.md`;
    case "memory":
      return `memory/${n}.md`;
    case "skills":
      return [SKILLS_DIR, n.toLowerCase(), "SKILL.md"].join("/");
  }
  return "";
}

/** newFileContent is what a new file starts with. */
export function newFileContent(kind: string, name: string): string {
  const title = name.trim().replace(/\.md$/i, "");
  if (kind === "skills") return `# ${title}\n\nWhen to use this skill, and how.\n`;
  return `# ${title}\n\n`;
}

/** cancelTarget is the turn Cancel turn cancels: the running one, else the oldest queued one, else none. */
export function cancelTarget(state: Pick<BotStreamState, "activeTurnId">, turns: Pick<BotStreamTurn, "id" | "status">[]): string {
  if (state.activeTurnId) return state.activeTurnId;
  const queued = turns.filter((t) => t.status === "queued");
  return queued.length ? (queued[queued.length - 1]?.id ?? "") : "";
}

const WEEKDAYS = ["Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"];
const MONTHS = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"];

/**
 * inboxTime is how a messaging inbox says when then was, in the browser's days: "Just now", "2m",
 * "3h", "Yesterday", a weekday within the week, else the date (with its year when not this year).
 */
export function inboxTime(then: Date, now: Date = new Date()): string {
  const ms = now.getTime() - then.getTime();
  if (ms < 60_000) return "Just now";
  if (ms < 3600_000) return `${Math.floor(ms / 60_000)}m`;
  const today = new Date(now.getFullYear(), now.getMonth(), now.getDate());
  const daysAgo = (n: number): Date => new Date(today.getFullYear(), today.getMonth(), today.getDate() - n);
  if (then >= today) return `${Math.floor(ms / 3600_000)}h`;
  if (then >= daysAgo(1)) return "Yesterday";
  if (then >= daysAgo(6)) return WEEKDAYS[then.getDay()] ?? "";
  const date = `${MONTHS[then.getMonth()] ?? ""} ${then.getDate()}`;
  return then.getFullYear() === now.getFullYear() ? date : `${date}, ${then.getFullYear()}`;
}

/** elapsed is how long ms is, as a reader says it: "12s", "3m", "1h 5m". */
export function elapsed(ms: number): string {
  const s = Math.floor(ms / 1000);
  if (s < 60) return `${s}s`;
  const m = Math.floor(s / 60);
  return m < 60 ? `${m}m` : m % 60 ? `${Math.floor(m / 60)}h ${m % 60}m` : `${m / 60}h`;
}

/** streamURL is the bot's stream for a thread, after the newest message the page already shows. */
export function streamURL(botId: string, threadId: string, after: number): string {
  const q = new URLSearchParams({ thread: threadId });
  if (after > 0) q.set("after_event_id", String(after));
  return `/api/bots/${encodeURIComponent(botId)}/stream?${q.toString()}`;
}
