// mcp_app.ts: the MCP Apps (io.modelcontextprotocol/ui, protocol 2026-01-26) review card the
// MCP server serves as ui://intelligence/review. An MCP Apps host (T3 Code, for one) renders it in
// a sandboxed, opaque-origin iframe beside a propose_mutation, workflow_prefill, show_proposal or
// show_schedule result.
//
// The outer card only reads through its host over postMessage: the tool's input and result, and
// live status through the read-only `query` tool (tools/call). It has no network access of its
// own. When PUBLIC_URL is configured and the tool result includes a presigned, proposal-scoped
// embedURL, it frames Intelligence's /embed/workflow-proposals/{id} panel so the human can approve
// or reject inline without cookies or browser login (for a show_schedule result, a schedule-scoped
// embedURL frames /embed/workflow-schedules/{id}, which only approves); otherwise its main button asks the host to
// open the proposal's review page or the run page (ui/open-link), where the human acts in a
// signed-in browser, and the card follows the outcome by polling.
// For a show_agent_token result (an agent's request for an approval token) it shows who asked,
// why, the exact targets, actions and lifetime, and frames /embed/agent-tokens/{id}, where only
// the owner approves, narrows or denies it inline, as with a schedule, without the account
// password: the panel opens with everything the agent asked checked. The card refuses to frame a request holding anything it does not know
// (AGENT_TOKEN_FIELDS, AGENT_TOKEN_SCOPES, AGENT_TOKEN_ACTIONS): fail closed.
// For a show_signoff result (a run waiting on the owner's sign-off: an ordinary or required V1
// sign-off step's ask, or a V2 run parked for its sign-off) it shows the run, the step, the ask it
// was shown for and why the sign-off needs the owner, and frames /embed/signoffs/{run}?ask=..., a
// link signed for that one ask, where Approve sign-off and a separate Reply each take the account
// password typed into that frame. Once the run no longer waits on that ask it says so and frames
// nothing: a later ask needs show_signoff again.
// Inside Intelligence's own bot chat (compactMode: the host names itself intelligence-bot-chat) it
// draws compactly instead (renderCompact): a sentence, then the whole request (a long text scrolls in
// its own box, which says so) with the panel's buttons under it, and one line once decided. The panel's
// place is kept from the start and its frame is loaded when the card comes near the screen.
// It reads through the host's tools/call bridge with the read-only query tool, named as the host
// knows it: a proxy that lists tools as <prefix>query (PDW's intelligence__query, for one) shows the
// card its own tool's prefixed name in hostContext.toolInfo, and the card calls <prefix>query.
// All text it shows is set with textContent, never parsed as HTML.

import { botSummaries, botWords, lineDiff, longChange, NO_REASON, TOO_LARGE_DIFF } from "./lib/botchange";

const APP_PROTOCOL = "2026-01-26";
const UUID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;
const FINISHED_RUN = new Set(["succeeded", "failed", "canceled"]);
// Live polling backs off and then stops; Refresh always reads again.
const POLL_STEPS: Array<[number, number]> = [[2 * 60_000, 3_000], [15 * 60_000, 10_000], [60 * 60_000, 30_000]];
const EMBED_READY_TIMEOUT_MS = 5_000;
// In a bot's chat: how far from the screen a card's panel is loaded, and how long buttons that just
// came, or moved, take no tap, so one meant for what was there before decides nothing.
const NEAR_SCREEN = "600px";
const SETTLE_MS = 400;
const SETTLE_CHANGED_MS = 1_500; // when the request itself changed under the reader

type Json = null | boolean | number | string | Json[] | { [k: string]: Json };
type Obj = { [k: string]: Json };
type Row = { [k: string]: Json };
type Tone = "warn" | "ok" | "bad" | "info" | "muted";

interface Target {
  kind: "proposal" | "ask" | "schedule" | "agent_token" | "signoff";
  id: string; // proposal, run, workflow schedule or agent token request UUID
  ask: number; // a sign-off's ask event id (workflow_run_events.id) the result was for; 0 otherwise
  prefillId: string; // the MCP prefill this result made, if any
  url: string; // the browser page where the human acts
  embedUrl: string; // presigned /embed/workflow-proposals/{id}?token=... (or workflow-schedules)
}

interface State {
  args: Obj;
  toolError: string;
  target: Target | null;
  details: Row | null;
  prefill: Row | null;
  status: Row | null;
  readError: string;
  refreshFailures: number;
  refreshWarning: string;
  actionError: string;
  actionBusy: boolean;
  deferred: boolean;
  detailsOpen: boolean;
  confirmRevoke: boolean;
  changedWhileOpen: boolean;
  checkedAt: Date | null;
  polling: boolean;
  unfamiliar: string[]; // what about an agent token request the card cannot show
  groupExcluded: Record<string, true>;
  groupOutcomes: Record<string, { status: string; message?: string }> | null;
}

const state: State = {
  args: {},
  toolError: "",
  target: null,
  details: null,
  prefill: null,
  status: null,
  readError: "",
  refreshFailures: 0,
  refreshWarning: "",
  actionError: "",
  actionBusy: false,
  deferred: false,
  detailsOpen: false,
  confirmRevoke: false,
  changedWhileOpen: false,
  checkedAt: null,
  polling: false,
  unfamiliar: [],
  groupExcluded: {},
  groupOutcomes: null,
};

const host: Window = window.parent;
let nextID = 1;
const pending = new Map<number, { resolve: (v: Json) => void; reject: (e: Error) => void }>();
let pollTimer: ReturnType<typeof setTimeout> | undefined;
let pollStarted = 0;
let tornDown = false;
let lastHeight = -1;
let lastRender = ""; // what the card last drew, so a poll that changed nothing redraws nothing
const expanded = new Set<string>(); // long blocks the human opened with Show all
let footEl: HTMLElement | null = null;
let chatFor = ""; // the target the chat box was made for; it survives redraws
let embedFor = ""; // the proposal id the approval frame was mounted for; it survives redraws
let embedFrame: HTMLIFrameElement | null = null;
let embedVersionShown = ""; // the schedule version_us the frame last said it shows
let embedRevisionShown = 0; // the proposal revision the frame last said it shows
// waiting: its place is kept, and it loads once the card is near the screen (bot chat only)
let embedState: "idle" | "waiting" | "loading" | "ready" | "unavailable" = "idle";
let embedLinkEnded = false; // the panel said its link is no longer good, so loading it again is no use
let embedTimer: ReturnType<typeof setTimeout> | undefined;
let embedNear: IntersectionObserver | null = null;
let embedMismatches = 0; // panels in a row that showed another version than the card had read
let slotShows = ""; // which buttons of its own the card shows in the panel's place, "" for none
let settleTimer: ReturnType<typeof setTimeout> | undefined;
let widthSeen = 0; // the card's width when its text boxes were last sized
let currentTheme = "";
let initialized = false; // the host answered ui/initialize; nothing but it is sent before
let compactMode = false; // true when hosted inside Intelligence Bot Chat
// The tools this card's own tool might be (the tools whose results it renders), longest first, so
// the prefix a host or proxy put before them is what is left.
const CARD_TOOLS = ["propose_mutation", "workflow_prefill", "show_agent_token", "show_proposal", "show_schedule", "show_signoff"];
let toolPrefix = ""; // what the host puts before this server's tool names ("" when nothing)

// prefixOf is the prefix before one of CARD_TOOLS in name (a tool name as the host knows it), or "".
function prefixOf(name: string): string {
  for (const t of CARD_TOOLS) {
    if (name.endsWith(t) && /^[A-Za-z0-9_.:\/-]*$/.test(name.slice(0, -t.length))) return name.slice(0, -t.length);
  }
  return "";
}

function safeOrigin(raw: string): string {
  try {
    const u = new URL(raw);
    return u.protocol === "https:" || u.protocol === "http:" ? u.origin : "";
  } catch {
    return "";
  }
}

const EMBED_ORIGIN = safeOrigin(document.getElementById("app")?.dataset.embedOrigin ?? "");

function isObj(v: unknown): v is Obj {
  return typeof v === "object" && v !== null && !Array.isArray(v);
}

function str(v: Json | undefined): string {
  if (v === null || v === undefined) return "";
  return typeof v === "string" ? v : String(v);
}

function post(msg: Obj): void {
  host.postMessage(msg, "*");
}

function request(method: string, params: Obj): Promise<Json> {
  const id = nextID++;
  return new Promise((resolve, reject) => {
    pending.set(id, { resolve, reject });
    post({ jsonrpc: "2.0", id, method, params });
  });
}

function notify(method: string, params: Obj): void {
  post({ jsonrpc: "2.0", method, params });
}

window.addEventListener("message", (ev: MessageEvent) => {
  if (embedFrame && EMBED_ORIGIN && ev.source === embedFrame.contentWindow) {
    if (ev.origin === EMBED_ORIGIN) {
      onEmbedMessage(ev.data);
      return;
    }
    // When this outer MCP App frame itself has an opaque origin (sandbox without allow-same-origin),
    // its child embed iframe inherits the opaque origin ("null"). ev.source already pins the sender
    // to our own embedFrame.contentWindow, and onEmbedMessage only handles passive UI signals.
    if (ev.origin === "null" && (window.origin === "null" || (isObj(ev.data) && ev.data.type === "intelligence:embed-unavailable"))) {
      onEmbedMessage(ev.data);
      return;
    }
    return;
  }
  if (ev.source !== host) return;
  const msg: unknown = ev.data;
  if (!isObj(msg) || msg.jsonrpc !== "2.0") return;
  const id = msg.id;
  const method = typeof msg.method === "string" ? msg.method : "";
  if (!method && typeof id === "number") {
    const p = pending.get(id);
    if (!p) return;
    pending.delete(id);
    if (isObj(msg.error)) p.reject(new Error(str(msg.error.message) || "host error"));
    else p.resolve(msg.result === undefined ? null : msg.result);
    return;
  }
  const params = isObj(msg.params) ? msg.params : {};
  switch (method) {
    case "ui/notifications/tool-input":
      state.args = isObj(params.arguments) ? params.arguments : {};
      render();
      return;
    case "ui/notifications/tool-result":
      onToolResult(params);
      return;
    case "ui/notifications/tool-cancelled":
      state.toolError = "The tool call was cancelled.";
      render();
      return;
    case "ui/notifications/host-context-changed":
      applyHostContext(params);
      return;
    case "ui/resource-teardown":
      teardown();
      if (id !== undefined) post({ jsonrpc: "2.0", id, result: {} });
      return;
  }
  if (id !== undefined && method) post({ jsonrpc: "2.0", id, error: { code: -32601, message: "method not found" } });
});

function applyHostContext(ctx: Obj): void {
  const root = document.documentElement;
  const info = isObj(ctx.toolInfo) ? ctx.toolInfo : {};
  const tool = isObj(info.tool) ? info.tool : {};
  if (typeof tool.name === "string") toolPrefix = prefixOf(tool.name);
  if (ctx.theme === "dark" || ctx.theme === "light") {
    currentTheme = ctx.theme;
    root.dataset.theme = ctx.theme;
    root.style.colorScheme = ctx.theme;
    if (embedFrame?.contentWindow && EMBED_ORIGIN) {
      embedFrame.contentWindow.postMessage({ type: "intelligence:embed-theme", theme: currentTheme }, window.origin === "null" ? "*" : EMBED_ORIGIN);
    }
  }
  // A height that changes alone is the phone's keyboard: a card that shrank for it would move its
  // buttons as the owner types the password.
  const keyboard = compactMode && widthSeen === window.innerWidth;
  if (typeof ctx.viewportHeight === "number" && Number.isFinite(ctx.viewportHeight) && ctx.viewportHeight > 0 && !keyboard) {
    widthSeen = window.innerWidth;
    const h = Math.max(200, Math.min(480, Math.round(ctx.viewportHeight * (compactMode ? 0.33 : 0.4)))); // a chat shows the sentence, the text and Approve together
    root.style.setProperty("--whole-max-h", h + "px");
  }
  const styles = isObj(ctx.styles) ? ctx.styles : {};
  const vars = isObj(styles.variables) ? styles.variables : {};
  for (const [name, value] of Object.entries(vars)) {
    if (/^--[A-Za-z0-9-]+$/.test(name) && typeof value === "string" && value.length < 500) {
      root.style.setProperty(name, value);
    }
  }
  reportSize();
}

// onToolResult finds what the result is about: a proposal propose_mutation queued, or the
// proposal or waiting ask a workflow_prefill suggested something for.
function onToolResult(result: Obj): void {
  state.target = null;
  state.toolError = "";
  state.actionError = "";
  state.deferred = false;
  state.detailsOpen = false;
  state.confirmRevoke = false;
  state.changedWhileOpen = false;
  state.unfamiliar = [];
  state.groupExcluded = {};
  state.groupOutcomes = null;
  if (result.isError === true) {
    const content = Array.isArray(result.content) ? result.content : [];
    const text = content.map((c) => (isObj(c) && c.type === "text" ? str(c.text) : "")).join("\n").trim();
    state.toolError = text || "The tool call failed.";
    render();
    return;
  }
  const sc = isObj(result.structuredContent) ? result.structuredContent : {};
  const url = safeURL(str(sc.approvalURL) || str(sc.reviewURL) || str(sc.scheduleURL) || str(sc.agentTokenURL) || str(sc.signoffURL));
  if (str(sc.signoffURL) && UUID_RE.test(str(sc.id))) {
    const id = str(sc.id);
    const ask = typeof sc.askEventId === "number" && Number.isSafeInteger(sc.askEventId) && sc.askEventId > 0 ? sc.askEventId : 0;
    const embed = ask ? safeEmbedURL(str(sc.embedURL), id, "signoffs") : "";
    state.target = { kind: "signoff", id, ask, prefillId: "", url, embedUrl: embed && new URL(embed).searchParams.get("ask") === String(ask) ? embed : "" };
  } else if (str(sc.agentTokenURL) && UUID_RE.test(str(sc.id))) {
    const id = str(sc.id);
    state.target = { kind: "agent_token", id, ask: 0, prefillId: "", url, embedUrl: safeEmbedURL(str(sc.embedURL), id, "agent-tokens") };
  } else if (str(sc.scheduleURL) && UUID_RE.test(str(sc.id))) {
    const id = str(sc.id);
    state.target = { kind: "schedule", id, ask: 0, prefillId: "", url, embedUrl: safeEmbedURL(str(sc.embedURL), id, "workflow-schedules") };
  } else if (str(sc.approvalURL) && UUID_RE.test(str(sc.id))) {
    const id = str(sc.id);
    state.target = { kind: "proposal", id, ask: 0, prefillId: "", url, embedUrl: safeEmbedURL(str(sc.embedURL), id) };
  } else if (sc.target === "proposal" && UUID_RE.test(str(sc.proposalId))) {
    const id = str(sc.proposalId);
    state.target = { kind: "proposal", id, ask: 0, prefillId: uuidOr(sc.id), url, embedUrl: safeEmbedURL(str(sc.embedURL), id) };
  } else if (sc.target === "ask" && UUID_RE.test(str(sc.runId))) {
    state.target = { kind: "ask", id: str(sc.runId), ask: 0, prefillId: uuidOr(sc.id), url, embedUrl: "" };
  } else {
    state.toolError = "This result has no proposal, run or schedule to show.";
  }
  render();
  if (state.target) {
    pollStarted = Date.now();
    void loadDetails().then(() => schedulePoll());
  }
}

function uuidOr(v: Json | undefined): string {
  const s = str(v);
  return UUID_RE.test(s) ? s : "";
}

function safeURL(raw: string): string {
  try {
    const u = new URL(raw);
    return u.protocol === "https:" || u.protocol === "http:" ? u.href : "";
  } catch {
    return "";
  }
}

function safeEmbedURL(raw: string, id: string, panel: "workflow-proposals" | "workflow-schedules" | "agent-tokens" | "signoffs" = "workflow-proposals"): string {
  if (!raw || !EMBED_ORIGIN) return "";
  try {
    const u = new URL(raw);
    if (u.protocol !== "https:" && u.protocol !== "http:") return "";
    if (u.origin !== EMBED_ORIGIN) return "";
    if (u.pathname !== `/embed/${panel}/` + id) return "";
    if (!u.searchParams.get("token")) return "";
    return u.href;
  } catch {
    return "";
  }
}

// query runs one read-only SELECT through the host's tools/call bridge, as the MCP token the
// host already holds, and returns its rows as objects. Interpolated ids are checked UUIDs.
async function query(sql: string): Promise<Row[]> {
  const res = await request("tools/call", { name: toolPrefix + "query", arguments: { query: sql, limit: 5 } });
  if (!isObj(res)) throw new Error("no result");
  if (res.isError === true) {
    const content = Array.isArray(res.content) ? res.content : [];
    throw new Error(content.map((c) => (isObj(c) ? str(c.text) : "")).join(" ").trim() || "query failed");
  }
  const sc = isObj(res.structuredContent) ? res.structuredContent : {};
  const cols = Array.isArray(sc.columns) ? sc.columns.map((c) => (isObj(c) ? str(c.name) : "")) : [];
  const rows = Array.isArray(sc.rows) ? sc.rows : [];
  return rows.map((r) => {
    const row: Row = {};
    if (Array.isArray(r)) cols.forEach((name, i) => (row[name] = r[i] ?? null));
    return row;
  });
}

// The app's reads. Each is one whole statement, marked so a Go test can run it against the
// schema; $ID is replaced with a checked UUID.
const PROPOSAL_DETAILS_SQL = `SELECT /* mcp-app:proposal-details */ p.id, p.operation, p.summary, p.reason, p.input, p.host, p.repo,
       p.proposer, p.revision, p.secret_slots, p.created_at, p.expires_at, p.effective_status, p.reject_reason, p.decided_at, p.started_run_id,
       md5(coalesce(p.summary, '') || E'\x1f' || coalesce(p.input, '') || E'\x1f' || coalesce(p.host, '') || E'\x1f' || coalesce(p.repo, '') || E'\x1f' || coalesce(p.proposed_state::text, '')) AS content_hash,
       r.status AS run_status,
       p.bot_id, p.bot_slug, p.bot_name,
       pa.asker_kind, pa.asker_name AS pa_asker_name, pa.asker_verified, coalesce(pa.asker_run_id::text, '') AS asker_run_id, pa.asker_host,
       coalesce(
         CASE WHEN pa.asker_verified AND pa.asker_name <> '' THEN pa.asker_name END,
         (SELECT o.name FROM bots o WHERE o.id = k.bot_id),
         (SELECT nullif(btrim(a.title), '') FROM agents a WHERE wp.filed_by_agent_id <> '' AND a.id = wp.filed_by_agent_id AND 'host:' || a.host = wp.proposer LIMIT 1),
         substring(btrim(wp.proposed_by) FROM '^[[:alpha:]][[:alpha:] .''-]{0,39}$'),
         'An agent') AS asker_name,
       coalesce(nullif(p.bot_name, ''), p.proposed_state->>'name', p.before_state->>'name', w.name) AS workflow_name,
       p.proposed_state->'definition'->>'host' AS workflow_host,
       p.before_state->'definition'->>'host' AS before_host,
       p.before_state->'definition'->'project'->>'mode' AS project_mode,
       p.before_state->'definition'->'project'->>'directory' AS project_directory,
       (SELECT count(*) FROM workflow_proposal_dependencies d WHERE d.proposal_id = p.id) AS dep_count,
       EXISTS (SELECT 1 FROM hosts h WHERE h.name = p.host AND h.ephemeral) AS on_devbox,
       CASE WHEN p.before_state IS NULL THEN NULL
            WHEN p.operation LIKE 'bot_%' OR p.operation = 'channel_post' THEN p.before_state - 'updatedAt'
            ELSE jsonb_build_object('name', p.before_state->'name',
              'description', p.before_state->'description', 'definition', p.before_state->'definition') END AS before_doc,
       CASE WHEN p.proposed_state IS NULL THEN NULL
            WHEN p.operation LIKE 'bot_%' OR p.operation = 'channel_post' THEN p.proposed_state - 'updatedAt'
            ELSE jsonb_build_object('name', p.proposed_state->'name',
              'description', p.proposed_state->'description', 'definition', p.proposed_state->'definition') END AS proposed_doc,
       CASE WHEN p.operation = 'bot_update' THEN bot_setting_effects(bot_update_diff(p.before_state, p.proposed_state)) ELSE '[]'::jsonb END AS bot_effects,
       CASE WHEN p.operation = 'bot_update' AND p.effective_status = 'pending' THEN coalesce(
         (SELECT jsonb_agg(jsonb_build_object(
            'proposalId', m.proposal_id::text, 'revision', m.revision,
            'botId', coalesce(m.bot_id::text, ''), 'botSlug', m.bot_slug, 'botName', m.bot_name, 'botEmoji', m.bot_emoji,
            'summary', m.summary, 'reason', m.reason,
            'adviceBotName', m.advice_bot_name, 'adviceVerdict', m.advice_verdict,
            'adviceReason', m.advice_reason, 'adviceAboutSelf', m.advice_about_self,
            'fromPrimaryBot', m.from_primary_bot
          ) ORDER BY lower(m.bot_name), m.created_at DESC, m.proposal_id)
          FROM bot_update_proposal_groups g
          JOIN bot_update_proposal_groups m ON m.account_id = g.account_id AND m.group_key = g.group_key
          WHERE g.proposal_id = p.id), '[]'::jsonb) ELSE '[]'::jsonb END AS group_members,
       coalesce(adv.bot_name, '') AS advice_bot_name,
       coalesce(adv.recommendation, '') AS advice_verdict,
       coalesce(adv.note, '') AS advice_reason,
       coalesce(adv.about_self, false) AS advice_about_self,
       coalesce((SELECT b.is_primary FROM bots b WHERE b.id = k.bot_id AND b.deleted_at IS NULL), false) AS from_primary_bot
FROM workflow_proposal_status p
LEFT JOIN workflow_proposals wp ON wp.id = p.id
CROSS JOIN LATERAL proposal_asker(p.account_id, p.proposer, p.filed_by_agent_id, p.proposed_by, p.run_id, p.created_at, p.id) pa
LEFT JOIN LATERAL asking_bot(wp.account_id, wp.owner_bot_id, CASE WHEN wp.proposer LIKE 'host:%' THEN substr(wp.proposer, 6) END, wp.filed_by_agent_id, wp.proposed_by, wp.created_at, wp.id) k ON true
LEFT JOIN LATERAL (
  SELECT pf.bot_name, pf.recommendation, pf.note, pf.about_self
  FROM workflow_prefills pf
  WHERE pf.active AND pf.source = 'primary_bot' AND pf.target_kind = 'proposal' AND pf.proposal_id = p.id
  ORDER BY pf.created_at DESC, pf.id DESC LIMIT 1
) adv ON true
LEFT JOIN workflows w ON w.id = p.workflow_id
LEFT JOIN workflow_runs r ON r.id = p.started_run_id
WHERE p.id = '$ID' LIMIT 1`;

const PROPOSAL_STATUS_SQL = `SELECT /* mcp-app:proposal-status */ p.id, p.operation, p.revision, p.effective_status, p.reject_reason,
       p.decided_at, p.started_run_id, r.status AS run_status,
       coalesce(adv.bot_name, '') AS advice_bot_name,
       coalesce(adv.recommendation, '') AS advice_verdict,
       coalesce(adv.note, '') AS advice_reason,
       coalesce(adv.about_self, false) AS advice_about_self,
       md5(coalesce(p.summary, '') || E'\x1f' || coalesce(p.input, '') || E'\x1f' || coalesce(p.host, '') || E'\x1f' || coalesce(p.repo, '') || E'\x1f' || coalesce(p.proposed_state::text, '')) AS content_hash
FROM workflow_proposal_status p
LEFT JOIN LATERAL (
  SELECT pf.bot_name, pf.recommendation, pf.note, pf.about_self
  FROM workflow_prefills pf
  WHERE pf.active AND pf.source = 'primary_bot' AND pf.target_kind = 'proposal' AND pf.proposal_id = p.id
  ORDER BY pf.created_at DESC, pf.id DESC LIMIT 1
) adv ON true
LEFT JOIN workflow_runs r ON r.id = p.started_run_id
WHERE p.id = '$ID' LIMIT 1`;

const RUN_SQL = `SELECT /* mcp-app:run */ r.id, coalesce(nullif(r.task_summary, ''), r.title) AS title, r.host,
       r.requested_repo, w.name AS workflow_name, v.definition->'steps'->r.step->>'title' AS step_title,
       r.requested_at, r.status, r.note, r.error, r.answer_expected
FROM workflow_runs r
LEFT JOIN workflows w ON w.id = r.workflow_id
LEFT JOIN workflow_versions v ON v.workflow_id = r.workflow_id AND v.version = r.version
WHERE r.id = '$ID' LIMIT 1`;

// A run on its sign-off step, with the ask it waits on now (ask_event_id, on this visit to the
// step) and, of the ask the card was shown for ($ASK), its words, the secrets it asks for and the
// sign-off policy's review before it.
const SIGNOFF_SQL = `SELECT /* mcp-app:signoff */ r.id, coalesce(nullif(r.task_summary, ''), r.title) AS title, r.host,
       coalesce(nullif(r.repo, ''), r.requested_repo) AS repo, r.runtime, w.name AS workflow_name, r.step,
       v.definition->'steps'->r.step->>'title' AS step_title, v.definition->'steps'->r.step->>'kind' AS step_kind,
       coalesce((v.definition->'steps'->r.step->>'requireHumanSignoff')::boolean, false) AS require_human,
       r.status, r.error,
       (SELECT e.id FROM workflow_run_events e WHERE e.run_id = r.id AND e.kind = 'ask' AND e.step = r.step
          AND e.id > (SELECT coalesce(max(x.id), 0) FROM workflow_run_events x WHERE x.run_id = r.id AND x.to_step = r.step)
        ORDER BY e.id DESC LIMIT 1) AS ask_event_id,
       a.text AS ask_text, a.at AS asked_at,
       (SELECT e.at FROM workflow_run_events e WHERE e.run_id = r.id AND e.id > a.id AND e.kind = 'signoff_approved' AND e.step = a.step ORDER BY e.id ASC LIMIT 1) AS approved_at,
       (SELECT e.at FROM workflow_run_events e WHERE e.run_id = r.id AND e.id > a.id AND e.kind = 'reply' AND e.step = a.step ORDER BY e.id ASC LIMIT 1) AS replied_at,
       (SELECT e.at FROM workflow_run_events e WHERE e.run_id = r.id AND e.id > a.id AND e.kind = 'cancel' ORDER BY e.id ASC LIMIT 1) AS canceled_at,
       r.finished_at,
       (SELECT count(*) FROM workflow_run_secrets s WHERE s.run_id = r.id AND s.ask_event_id = a.id AND s.status = 'pending' AND NOT s.inferred) AS secrets_pending,
       (SELECT jsonb_build_object('decision', sr.decision, 'reasons', sr.reasons, 'files', coalesce(jsonb_array_length(sr.files), 0))
          FROM signoff_reviews sr WHERE sr.run_id = r.id AND sr.step = a.step AND sr.created_at <= a.at
         ORDER BY sr.id DESC LIMIT 1) AS review
FROM workflow_runs r
LEFT JOIN workflows w ON w.id = r.workflow_id
LEFT JOIN workflow_versions v ON v.workflow_id = r.workflow_id AND v.version = r.version
LEFT JOIN workflow_run_events a ON a.id = coalesce(nullif($ASK, 0), (SELECT e.id FROM workflow_run_events e WHERE e.run_id = r.id AND e.kind = 'ask' ORDER BY e.id DESC LIMIT 1)) AND a.run_id = r.id AND a.kind = 'ask'
WHERE r.id = '$ID' LIMIT 1`;

const PREFILL_SQL = `SELECT /* mcp-app:prefill */ id, target_kind, recommendation, note, summary, input, reply_text,
       repo, host, status, active, created_by
FROM workflow_prefills WHERE id = '$ID' LIMIT 1`;

const PROPOSAL_PREFILL_SQL = `SELECT /* mcp-app:proposal-prefill */ id, target_kind, recommendation, note, summary, input,
       reply_text, repo, host, status, active, created_by
FROM workflow_prefills WHERE proposal_id = '$ID' AND target_kind = 'proposal' AND active AND source <> 'primary_bot'
ORDER BY created_at DESC, id LIMIT 1`;

const SCHEDULE_SQL = `SELECT /* mcp-app:schedule */ s.id, s.name, s.status, s.approved_at, w.name AS workflow_name,
       s.cron, s.timezone, s.every_seconds, s.run_at, s.host, s.repo, s.input, s.overlap, s.max_runs,
       s.expires_at, s.next_fire_at, s.created_by, s.updated_by, s.source, s.end_reason, s.runs_may_end,
       CASE WHEN s.pending_model IS NOT NULL THEN jsonb_build_object('modelGroup', s.orchestrator_model_group,
         'provider', s.orchestrator_provider, 'model', s.orchestrator_model, 'thinking', s.orchestrator_thinking) END AS model_now,
       s.pending_model, (SELECT jsonb_object_agg(t, g.name) FROM model_groups g, unnest(g.token || g.token_aliases) t WHERE g.deleted_at IS NULL) AS group_names,
       floor(extract(epoch from s.updated_at) * 1000000)::bigint::text AS version_us,
       coalesce(
         (SELECT o.name FROM bots o WHERE o.id = k.bot_id),
         substring(btrim(s.created_by) FROM '^[[:alpha:]][[:alpha:] .''-]{0,39}$'),
         'An agent') AS asker_name
FROM workflow_schedules s
LEFT JOIN LATERAL asking_bot(s.account_id, NULL, CASE WHEN s.created_by LIKE 'host:%' THEN substr(s.created_by, 6) END, '', s.created_by, s.created_at) k ON true
LEFT JOIN workflows w ON w.id = s.workflow_id
WHERE s.id = '$ID' LIMIT 1`;

// An agent token request, as a whole row of agent_approval_token_status (so a column added later is
// seen, not silently dropped), with the names of the workflow or run its scopes name and every
// workflow it names (agent_approval_token_workflows: asked for, granted, and each one's project).
const AGENT_TOKEN_SQL = `SELECT /* mcp-app:agent-token */ to_jsonb(t) AS request,
       coalesce(
         (SELECT o.name FROM bots o WHERE o.id = k.bot_id),
         (SELECT nullif(btrim(a.title), '') FROM agents a WHERE a.host = t.requested_host AND a.id = t.requested_agent_id),
         'An agent') AS asker_name,
       (SELECT w.name FROM workflows w WHERE t.requested_scope = 'workflow' AND w.id::text = t.requested_scope_value) AS requested_workflow_name,
       (SELECT coalesce(nullif(r.task_summary, ''), r.title) FROM workflow_runs r
         WHERE t.requested_scope = 'run' AND r.id::text = t.requested_scope_value) AS requested_run_title,
       (SELECT w.name FROM workflows w WHERE t.scope = 'workflow' AND w.id::text = t.scope_value) AS workflow_name,
       (SELECT coalesce(nullif(r.task_summary, ''), r.title) FROM workflow_runs r
         WHERE t.scope = 'run' AND r.id::text = t.scope_value) AS run_title,
       (SELECT coalesce(jsonb_agg(jsonb_build_object('id', w.workflow_id, 'name', w.workflow_name, 'deleted', w.workflow_deleted,
               'requested', w.requested, 'granted', w.granted, 'project', w.project, 'host', w.workflow_host,
               'runtime', w.workflow_runtime) ORDER BY lower(w.workflow_name), w.workflow_id), '[]'::jsonb)
         FROM agent_approval_token_workflows w WHERE w.token_id = t.id) AS workflows,
       coalesce(adv.bot_name, '') AS advice_bot_name,
       coalesce(adv.recommendation, '') AS advice_verdict,
       coalesce(adv.note, '') AS advice_reason,
       coalesce((SELECT b.is_primary FROM bots b WHERE b.id = k.bot_id AND b.deleted_at IS NULL), false) AS from_primary_bot
FROM agent_approval_token_status t
LEFT JOIN LATERAL asking_bot(t.account_id, t.bot_id, t.requested_host, t.requested_agent_id, t.requested_agent_id, t.created_at) k ON true
LEFT JOIN LATERAL (
  SELECT pf.bot_name, pf.recommendation, pf.note
  FROM workflow_prefills pf
  WHERE pf.active AND pf.source = 'primary_bot' AND pf.target_kind = 'permission' AND pf.token_id = t.id
  ORDER BY pf.created_at DESC, pf.id DESC LIMIT 1
) adv ON true
WHERE t.id = '$ID' LIMIT 1`;

// Every column of agent_approval_token_status the card knows how to show. Any other column that
// holds a value (a permission added later), or a scope or action it does not know, makes the card
// refuse to frame the decision panel and send the owner to Intelligence instead.
// TestAgentTokenKnownColumnsMatchTheSchema keeps this equal to the view's columns.
// bot_id, bot_name and bot_slug name a bot's agent session (README, Bots: Agent sessions): "Asked by bot ...".
const AGENT_TOKEN_FIELDS = new Set([
  "account_id", "actions", "active", "claimed_at", "created_at", "decided_at", "decided_by", "decided_via",
  "decision_note", "effective_status", "expires_at", "id", "last_used_at", "reason", "request_expires_at",
  "launch_repos", "requested_actions", "requested_agent_id", "requested_host", "requested_launch_repos",
  "requested_scope", "requested_scope_value", "requested_ttl_seconds", "requested_workflow_ids", "revoke_reason",
  "revoked_at", "revoked_by", "scope", "scope_value", "status", "token_prefix", "ttl_seconds", "use_count",
  "workflow_ids", "bot_id", "bot_name", "bot_slug",
]);
const AGENT_TOKEN_SCOPES = new Set(["all", "repo", "workflow", "workflows", "run"]);
const AGENT_TOKEN_ACTIONS: Record<string, string> = {
  approve: "Approve a waiting run’s sign-off step",
  deny: "Deny what a waiting run asked (an ask or a sign-off)",
  input: "Reply to a run’s ask, or send a live run more input",
  launch: "Launch a run of a selected workflow (Factory Task included) with its input, in its project, and cancel live runs this token started (or its bot owns) with a reason",
  create: "Create a new workflow or non-primary bot (never starts a run, turns on a trigger or changes a default)",
  "proposal-approve": "Riskier: approve pending run proposals in scope on your behalf (never its own or edited proposals, nor one with no filer on record; the agents on a host share its V1 host key, so the filer is the agent’s own word)",
  "proposal-reject": "Reject pending proposals in scope with a recorded reason",
  "proposal-edit": "Edit a pending proposal’s summary, input, repo, or proposed state as a new revision (resets any prior approval)",
  "proposal-withdraw": "Withdraw any pending proposal in scope (not only its own) with a recorded reason",
  "proposal-approve-privileged": "High risk: also approve proposals that create or change workflows, bots, schedules, secrets, or tokens",
  bot_edit: "Edit any bot’s model/model group, runtime, primary flag, role, status, notify policy, files and routines, and say which computers bots may run on (requires scope all)",
  bot_delete: "Archive/delete any bot (requires scope all)",
  bot_unarchive: "Bring back (unarchive) any archived bot, with its routines (requires scope all)",
};
const AGENT_TOKEN_RUN_ACTIONS = ["approve", "deny", "input"];
const AGENT_TOKEN_ENDED = new Set(["denied", "request_expired", "expired", "revoked"]);

function emptyValue(v: Json | undefined): boolean {
  if (v === null || v === undefined || v === false || v === 0 || v === "") return true;
  if (Array.isArray(v)) return v.length === 0;
  return isObj(v) && Object.keys(v).length === 0;
}

function strings(v: Json | undefined): string[] {
  return Array.isArray(v) ? v.map((x) => str(x)) : [];
}

// agentTokenRow flattens the read: the request's own columns, plus the names its scopes point at.
// It reports what in it the card does not know.
function agentTokenRow(row: Row): [Row, string[]] {
  let req: Json | undefined = row.request;
  if (typeof req === "string") {
    try {
      req = JSON.parse(req) as Json;
    } catch {
      req = null;
    }
  }
  if (!isObj(req)) return [{}, ["an unreadable request"]];
  const unknown: string[] = [];
  for (const [k, v] of Object.entries(req)) {
    if (!AGENT_TOKEN_FIELDS.has(k) && !emptyValue(v)) unknown.push(k);
  }
  for (const k of ["requested_scope", "scope"]) {
    const v = str(req[k]);
    if (v && !AGENT_TOKEN_SCOPES.has(v)) unknown.push("scope " + v);
  }
  for (const a of [...strings(req.requested_actions), ...strings(req.actions)]) {
    if (!(a in AGENT_TOKEN_ACTIONS) && !unknown.includes("action " + a)) unknown.push("action " + a);
  }
  const out: Row = { ...req };
  for (const k of ["asker_name", "requested_workflow_name", "requested_run_title", "workflow_name", "run_title"]) out[k] = row[k] ?? null;
  let wfs: Json | undefined = row.workflows;
  if (typeof wfs === "string") {
    try {
      wfs = JSON.parse(wfs) as Json;
    } catch {
      wfs = null;
    }
  }
  out.workflows = Array.isArray(wfs) ? wfs : [];
  return [out, unknown.sort()];
}

// projectReach says which repositories a run of a workflow could work in, as the server's
// workflow.ProjectReach does, and whether that is any repository the launching agent names.
function projectReach(w: Row): [string, boolean] {
  let p: Json | undefined = w.project;
  if (typeof p === "string") {
    try {
      p = JSON.parse(p) as Json;
    } catch {
      p = null;
    }
  }
  if (!isObj(p)) return ["unknown project", false];
  switch (str(p.mode)) {
    case "fixed": return ["fixed: " + str(p.directory), false];
    case "map": {
      const dirs: string[] = [];
      for (const r of Array.isArray(p.routes) ? p.routes : []) {
        if (!isObj(r)) continue;
        const d = str(r.directory) + (str(r.slug) ? " (" + str(r.slug) + ")" : "");
        if (!dirs.includes(d)) dirs.push(d);
      }
      return ["routes: " + dirs.join(", "), false];
    }
    case "match":
      if (str(w.runtime) === "container" || !str(w.host)) return ["match: any repository the agent names (or the one its finder picks)", true];
      return ["match: any repository host " + str(w.host) + " reports that the agent names (or the one its finder picks)", true];
  }
  return ["project mode " + str(p.mode), false];
}

// agentTokenWorkflows lists the workflows a request names that were asked for (granted false) or
// granted (true): each one's name, id and project reach. open names those a launch could take to
// any repository the agent names (none when launch repositories restrict it).
function agentTokenWorkflows(d: Row, granted: boolean, launch: boolean, repos: string[], includeIds = true): { text: string; open: string[] } {
  const lines: string[] = [];
  const open: string[] = [];
  for (const w of Array.isArray(d.workflows) ? d.workflows : []) {
    if (!isObj(w) || w[granted ? "granted" : "requested"] !== true) continue;
    const [reach, any] = projectReach(w);
    const name = str(w.name) || "(no name)";
    const idSuffix = includeIds ? " (" + str(w.id) + ")" : "";
    lines.push(name + (w.deleted === true ? " (deleted)" : "") + idSuffix + "\n  " + reach + (launch && any && !repos.length ? " · any repository" : ""));
    if (launch && any && !repos.length) open.push(name);
  }
  return { text: lines.join("\n"), open };
}

// agentTokenLaunchText says where launches may start: launchRepos only (restricting launches,
// never the run actions), or each workflow's own project.
function agentTokenLaunchText(actions: string[], repos: string[]): string {
  if (!actions.includes("launch")) return "";
  if (!repos.length) return "Each workflow’s project, as listed";
  const run = actions.filter((a) => AGENT_TOKEN_RUN_ACTIONS.includes(a));
  return "Only " + repos.join(", ") + " (this restricts launches only" + (run.length ? ": " + run.join(", ") + " cover those workflows’ runs in any repository" : "") + ")";
}

// agentTokenGrantFields shows a grant's workflows (for a selection, or with launch) and where
// launches may start, with a warning for workflows a launch could take to any repository.
function agentTokenGrantFields(parent: HTMLElement, d: Row, scope: string, actions: string[], repos: string[], granted: boolean): void {
  const launch = actions.includes("launch");
  if (scope !== "workflows" && !launch) return;
  const { text, open } = agentTokenWorkflows(d, granted, launch, repos);
  block(parent, granted ? "Granted workflows" : "Workflows", text, "prose");
  field(parent, "Launch in", agentTokenLaunchText(actions, repos));
  if (open.length) {
    const warn = el("p", "error", "With no launch repositories set, the agent may launch " + open.join(", ") + " in any repository the host reports, of its own choosing.");
    warn.dataset.openLaunch = "";
    parent.append(warn);
  }
}

function ttlText(secs: number): string {
  if (!Number.isFinite(secs) || secs <= 0) return "";
  const plural = (n: number, unit: string): string => n + " " + unit + (n === 1 ? "" : "s");
  if (secs % 86400 === 0) return plural(secs / 86400, "day");
  if (secs % 3600 === 0) return plural(secs / 3600, "hour");
  if (secs % 60 === 0) return plural(secs / 60, "minute");
  return plural(secs, "second");
}

// agentTokenScopeText says what a scope covers, naming its workflow or run.
function agentTokenScopeText(scope: string, value: string, name: string): string {
  switch (scope) {
    case "all": return "Every run in this account";
    case "repo": return "One repository: " + value;
    case "workflow": return "One workflow: " + (name ? name + " (" + value + ")" : value);
    case "workflows": return "Selected workflows (listed below)";
    case "run": return "One run: " + (name ? name + " (" + value + ")" : value);
  }
  return scope + (value ? ": " + value : "");
}

function agentTokenActionsText(actions: string[]): string {
  return actions.map((a) => a + ": " + (AGENT_TOKEN_ACTIONS[a] ?? "a permission this card does not know")).join("\n");
}

function when(v: Json | undefined): string {
  const raw = str(v);
  if (!raw) return "";
  const d = new Date(raw);
  return Number.isNaN(d.getTime()) ? raw : d.toLocaleString();
}

function sql(template: string, id: string): string {
  if (!UUID_RE.test(id)) throw new Error("not a UUID: " + id);
  return template.replace("$ID", id);
}

function proposalSQL(id: string, full: boolean): string {
  return sql(full ? PROPOSAL_DETAILS_SQL : PROPOSAL_STATUS_SQL, id);
}

function runSQL(id: string): string {
  return sql(RUN_SQL, id);
}

// targetSQL is the read for a target's details (full) or its status.
function targetSQL(t: Target, full: boolean): string {
  switch (t.kind) {
    case "proposal": return proposalSQL(t.id, full);
    case "schedule": return sql(SCHEDULE_SQL, t.id);
    case "ask": return runSQL(t.id);
    case "agent_token": return sql(AGENT_TOKEN_SQL, t.id);
    case "signoff": {
      if (!Number.isSafeInteger(t.ask) || t.ask < 0) throw new Error("not an ask id");
      return sql(SIGNOFF_SQL, t.id).replace("$ASK", String(t.ask));
    }
  }
}

// signoffWaits: the run still waits on the very ask the card was shown for.
function signoffWaits(t: Target, s: Row): boolean {
  const st = str(s.status);
  return t.ask > 0 && str(s.ask_event_id) === String(t.ask) && (st === "waiting" || st === "parked_signoff");
}

// secretsPending is how many secrets the ask still waits on.
function secretsPending(s: Row): number {
  return Number(s.secrets_pending ?? 0) || 0;
}

function signoffKind(d: Row): string {
  if (str(d.runtime) === "container" || str(d.status) === "parked_signoff") return "parked";
  return d.require_human === true || str(d.require_human) === "true" ? "required" : "ordinary";
}

// readRow is what the card keeps of a target's row; for an agent token request it also notes what
// the card cannot show.
function readRow(t: Target, row: Row | undefined): Row | null {
  if (!row) return null;
  if (t.kind !== "agent_token") return row;
  const [flat, unknown] = agentTokenRow(row);
  state.unfamiliar = unknown;
  return flat;
}

// scheduleNeedsApproval: a schedule an agent made or changed, or staged paused and never
// approved, waits for the owner (as the schedules page offers Approve), as does a change of only the
// model of an approved one, which keeps running meanwhile.
function scheduleNeedsApproval(s: Row): boolean {
  const st = str(s.status);
  return modelAsked(s) !== "" || st === "pending_approval" || (st === "paused" && !s.approved_at);
}

const CRON_DAYS: Record<string, string> = { "*": "daily", "1-5": "weekdays", "0,6": "weekends", "6,0": "weekends", "0": "Sundays", "7": "Sundays",
  "1": "Mondays", "2": "Tuesdays", "3": "Wednesdays", "4": "Thursdays", "5": "Fridays", "6": "Saturdays" };

// cadenceText says when a schedule runs in words, as the schedules page does (schedule.CadenceText).
function cadenceText(s: Row): string {
  if (str(s.run_at)) {
    const at = new Date(str(s.run_at));
    return "once at " + (Number.isNaN(at.getTime()) ? str(s.run_at) : at.toLocaleString());
  }
  if (s.every_seconds !== null && s.every_seconds !== undefined && str(s.every_seconds) !== "") {
    const secs = Number(s.every_seconds);
    const h = Math.floor(secs / 3600);
    const m = Math.floor((secs % 3600) / 60);
    const rest = secs % 60;
    return "every " + ((h ? h + "h" : "") + (m ? m + "m" : "") + (rest ? rest + "s" : "") || "0s");
  }
  const cron = str(s.cron);
  const f = cron.trim().split(/\s+/);
  if (f.length === 5 && f[2] === "*" && f[3] === "*") {
    const num = (x: string): boolean => /^(0|[1-9][0-9]?)$/.test(x);
    const pad = (x: string): string => x.padStart(2, "0");
    if (num(f[0]!) && f[1] === "*" && f[4] === "*") return "hourly at :" + pad(f[0]!);
    const days = CRON_DAYS[f[4]!];
    if (num(f[0]!) && num(f[1]!) && days) return `${days} at ${pad(f[1]!)}:${pad(f[0]!)}`;
  }
  return cron ? "cron " + cron : "";
}

// modelText is what a schedule's runs use in words, as the schedules page has it (schedule.Model.Text).
function modelText(v: Json | undefined, names: Json | undefined): string {
  const m = parseJsonVal(v);
  if (!isObj(m)) return "";
  const group = str(m.modelGroup);
  if (group) {
    const named = parseJsonVal(names);
    return "model group " + ((isObj(named) && str(named[group])) || group);
  }
  if (!str(m.provider)) return "the workflow's own model";
  return [str(m.provider), str(m.model), str(m.thinking) ? str(m.thinking) + " thinking" : ""].filter(Boolean).join(" · ");
}

// modelAsked is the model a schedule's waiting change asks for, "" when none waits.
function modelAsked(s: Row): string {
  return modelText(s.pending_model, s.group_names);
}

function schedulePlace(s: Row): string {
  const host = str(s.host);
  return host === "auto" ? "any host with room" : host || "the machine with the most room";
}

// prefillSQL reads the prefill this result made, or else the newest still-active one on the
// proposal, so a propose_mutation card shows a suggestion made after it.
function prefillSQL(t: Target): string {
  return t.prefillId ? sql(PREFILL_SQL, t.prefillId) : sql(PROPOSAL_PREFILL_SQL, t.id);
}

function wantsPrefill(t: Target): boolean {
  return t.prefillId !== "" || t.kind === "proposal";
}

async function loadDetails(): Promise<void> {
  const t = state.target;
  if (!t) return;
  try {
    const rows = await query(targetSQL(t, true));
    state.details = readRow(t, rows[0]);
    state.status = state.details;
    if (wantsPrefill(t)) state.prefill = (await query(prefillSQL(t)))[0] ?? null;
    state.refreshFailures = 0;
    state.refreshWarning = "";
    state.readError = state.details ? "" : "Not found in this account.";
  } catch (e) {
    state.readError = "Could not read live status: " + (e instanceof Error ? e.message : String(e));
  }
  state.checkedAt = new Date();
  render();
}

async function refreshStatus(): Promise<void> {
  const t = state.target;
  if (!t) return;
  if (!state.details) return loadDetails();
  try {
    const rows = await query(targetSQL(t, false));
    const row = readRow(t, rows[0]);
    if (row) {
      let changed = false;
      if (t.kind === "proposal" && state.details) {
        const revChanged = row.revision !== undefined && state.details.revision !== undefined && str(row.revision) !== str(state.details.revision);
        const hashChanged = row.content_hash !== undefined && state.details.content_hash !== undefined && str(row.content_hash) !== str(state.details.content_hash);
        if (revChanged || hashChanged) changed = true;
      } else if (t.kind === "schedule" && state.details) {
        const verChanged = str(row.version_us) !== str(state.details.version_us) && (str(row.version_us) !== "" || str(state.details.version_us) !== "");
        const bodyChanged = str(row.input) !== str(state.details.input) || str(row.cron) !== str(state.details.cron) || str(row.timezone) !== str(state.details.timezone) || str(row.overlap) !== str(state.details.overlap);
        if (verChanged || bodyChanged) {
          changed = true;
          state.details = row;
        }
      }
      state.status = state.status ? { ...state.status, ...row } : row;
      if (t.kind === "agent_token") state.details = row;
      if (changed) {
        requestChanged();
        if (t.kind === "proposal") {
          const fullRows = await query(targetSQL(t, true));
          const fullRow = readRow(t, fullRows[0]);
          if (fullRow) {
            state.details = fullRow;
            state.status = fullRow;
          }
        }
      }
    }
    if (t.prefillId) state.prefill = (await query(prefillSQL(t)))[0] ?? state.prefill;
    else if (wantsPrefill(t)) state.prefill = (await query(prefillSQL(t)))[0] ?? null;
    state.refreshFailures = 0;
    state.refreshWarning = "";
    state.readError = "";
  } catch (e) {
    state.refreshFailures++;
    if (state.refreshFailures >= 3) {
      state.refreshWarning = "Could not check live status: " + (e instanceof Error ? e.message : String(e));
    }
  }
  state.checkedAt = new Date();
  render();
}

function isPendingTarget(): boolean {
  const t = state.target;
  const s = state.status;
  if (!t || !s) return true;
  if (t.kind === "schedule") return scheduleNeedsApproval(s);
  if (t.kind === "agent_token") return str(s.effective_status) === "pending";
  if (t.kind === "signoff") return signoffWaits(t, s);
  if (t.kind === "proposal") return str(s.effective_status) === "pending";
  return str(s.status) === "waiting" || str(s.status) === "parked_signoff";
}

// settled reports when the card has nothing left to wait for.
function settled(): boolean {
  const t = state.target;
  const s = state.status;
  if (!t || !s) return false;
  if (t.kind === "schedule") return !scheduleNeedsApproval(s);
  if (t.kind === "agent_token") return AGENT_TOKEN_ENDED.has(str(s.effective_status));
  if (t.kind === "signoff") return !signoffWaits(t, s);
  if (t.kind === "proposal") {
    if (s.effective_status === "pending") return false;
    return !s.started_run_id || FINISHED_RUN.has(str(s.run_status));
  }
  return FINISHED_RUN.has(str(s.status));
}

function schedulePoll(): void {
  clearTimeout(pollTimer);
  state.polling = false;
  if (tornDown || !state.target || settled()) {
    render();
    return;
  }
  let delay: number;
  if (compactMode && isPendingTarget()) {
    // Keep checking every 3s while pending and visible so decisions made elsewhere fold within 5s.
    delay = 3_000;
  } else {
    const elapsed = Date.now() - pollStarted;
    const step = POLL_STEPS.find(([until]) => elapsed < until);
    if (!step) {
      render();
      return;
    }
    delay = step[1];
  }
  state.polling = true;
  render();
  pollTimer = setTimeout(() => {
    if (document.hidden) return schedulePoll();
    void refreshStatus().then(() => schedulePoll());
  }, delay);
}

if (typeof document !== "undefined") {
  document.addEventListener("visibilitychange", () => {
    if (!document.hidden && !tornDown && state.target && !settled()) {
      pollStarted = Date.now();
      void refreshStatus().then(() => schedulePoll());
    }
  });
}

function teardown(): void {
  tornDown = true;
  clearTimeout(pollTimer);
  clearTimeout(embedTimer);
  embedNear?.disconnect();
  boxObserver?.disconnect();
  state.polling = false;
}

function clearEmbed(slot: Element | null, nextState: "idle" | "waiting" | "loading" | "unavailable"): void {
  clearTimeout(embedTimer);
  embedNear?.disconnect();
  embedNear = null;
  embedFrame = null;
  embedState = nextState;
  if (slot) slot.replaceChildren();
}

// requestChanged drops the panel of a request that is no longer the one the card shows. The next
// render frames it again, beside what it asks now.
function requestChanged(): void {
  state.changedWhileOpen = true;
  embedFor = "";
  lastRender = "";
  const slot = document.querySelector<HTMLElement>(".embed-slot");
  clearEmbed(slot, "idle");
  if (slot && compactMode) settle(slot, SETTLE_CHANGED_MS);
}

// settle lets no tap reach the panel's place for ms: its buttons just came there, or moved.
let settledAt = 0;
function settle(slot: HTMLElement, ms = SETTLE_MS): void {
  settledAt = Math.max(settledAt, Date.now() + ms);
  slot.classList.add("settling");
  clearTimeout(settleTimer);
  settleTimer = setTimeout(() => slot.classList.remove("settling"), settledAt - Date.now());
}

// ownButtons puts buttons of the card's own in the panel's place, as kind.
function ownButtons(slot: HTMLElement, kind: string, ...els: HTMLElement[]): void {
  slot.replaceChildren(...els);
  if (kind !== slotShows) settle(slot);
  slotShows = kind;
}

// emptySlot leaves nothing under the card: it is decided, put off or could not be read.
function emptySlot(slot: HTMLElement): void {
  embedFor = "";
  clearEmbed(slot, "idle");
  slot.style.minHeight = "";
  slotShows = "";
}

// PANEL_PX is how high each kind's panel is with nothing but its buttons (a sign-off's with the password),
// so its place is kept before it loads. TestBotChatWaitingCardsBrowser holds these to the panels.
const PANEL_PX: Record<Target["kind"], number> = { proposal: 60, agent_token: 60, schedule: 40, signoff: 97, ask: 0 };

function notifyDecisionResult(outcome: "confirm" | "reject"): void {
  const t = state.target;
  if (!t) return;
  let targetVersion = "";
  if (t.kind === "signoff") {
    const ask = t.ask || Number(state.status?.ask_event_id ?? 0);
    if (ask > 0) targetVersion = String(ask);
  } else if (t.kind === "schedule") {
    targetVersion = str(state.details?.version_us) || str(state.status?.version_us) || embedVersionShown;
  } else if (t.kind === "proposal") {
    const rev = Number(state.details?.revision ?? state.status?.revision ?? embedRevisionShown);
    if (rev > 0) targetVersion = String(rev);
  }
  notify("intelligence/decision-result", {
    outcome,
    targetKind: t.kind,
    targetId: t.id,
    ...(targetVersion ? { targetVersion } : {}),
  });
}

function onEmbedMessage(raw: unknown): void {
  if (!isObj(raw)) return;
  const type = typeof raw.type === "string" ? raw.type : "";
  switch (type) {
    case "intelligence:embed-ready": {
      clearTimeout(embedTimer);
      // M1: never reveal Approve if the panel loaded a newer revision/version than what the card displays.
      const t = state.target;
      const d = state.details;
      const propMismatch = compactMode && t?.kind === "proposal" && d && typeof raw.revision === "number" && raw.revision > 0 && Number(d.revision) > 0 && raw.revision !== Number(d.revision);
      const schedMismatch = compactMode && t?.kind === "schedule" && d && typeof raw.version === "string" && raw.version !== "" && str(d.version_us) !== "" && raw.version !== str(d.version_us);
      if (propMismatch || schedMismatch) {
        if (++embedMismatches > 3) return embedFailed();
        requestChanged();
        void loadDetails().then(() => schedulePoll());
        return;
      }
      embedMismatches = 0;
      embedState = "ready";
      if (typeof raw.version === "string" && raw.version) embedVersionShown = raw.version;
      if (typeof raw.revision === "number" && raw.revision > 0) embedRevisionShown = raw.revision;
      if (embedFrame && !compactMode) embedFrame.classList.remove("pending");
      if (currentTheme && embedFrame?.contentWindow && EMBED_ORIGIN) {
        embedFrame.contentWindow.postMessage({ type: "intelligence:embed-theme", theme: currentTheme }, window.origin === "null" ? "*" : EMBED_ORIGIN);
      }
      if (footEl) footEl.textContent = footText();
      reportSize();
      return;
    }
    case "intelligence:embed-height":
      if (embedFrame && typeof raw.height === "number" && Number.isFinite(raw.height) && raw.height > 0) {
        embedFrame.style.height = Math.min(1200, Math.max(40, Math.ceil(raw.height))) + "px";
        const slot = embedFrame.parentElement;
        if (compactMode && embedState === "ready" && slot && embedFrame.classList.contains("pending")) {
          slot.querySelector(".embed-wait")?.remove();
          embedFrame.classList.remove("pending");
          settle(slot);
        }
        reportSize();
      }
      return;
    case "intelligence:embed-decided":
      notifyDecisionResult("confirm");
      state.deferred = false;
      pollStarted = Date.now();
      void refreshStatus().then(() => schedulePoll());
      return;
    case "intelligence:embed-failed":
      notifyDecisionResult("reject");
      return;
    case "intelligence:embed-not-now":
      state.deferred = true;
      render();
      return;
    case "intelligence:embed-changed":
      notifyDecisionResult("reject");
      requestChanged();
      pollStarted = Date.now();
      void loadDetails().then(() => schedulePoll());
      return;
    case "intelligence:embed-unavailable":
      embedLinkEnded = str(raw.reason as Json).startsWith("link-");
      embedFailed();
      return;
  }
}

// embedFailed: the panel cannot be used here. The card says so and offers what is left.
function embedFailed(): void {
  clearEmbed(document.querySelector(".embed-slot"), "unavailable");
  if (footEl) footEl.textContent = footText();
  if (compactMode) render();
  reportSize();
}

// openButton is Open in Intelligence for url, none without one.
function openButton(url: string): HTMLElement[] {
  if (!url) return [];
  const open = el("button", "primary", "Open in Intelligence");
  open.type = "button";
  open.dataset.action = "open";
  open.addEventListener("click", () => openLink(url));
  return [open];
}

// panelMissing says, in the panel's place, that its buttons are not there, with what can be done.
function panelMissing(url: string): HTMLElement {
  const box = el("div", "embed-wait");
  const said = el("p", "error", embedLinkEnded
    ? "The link for these buttons has ended. Reload the chat for a new one, or open it in Intelligence."
    : "The buttons have not loaded.");
  said.setAttribute("role", "alert");
  const acts = el("div", "read-actions");
  if (!embedLinkEnded) {
    const retry = el("button", "secondary", "Try again");
    retry.type = "button";
    retry.dataset.action = "retry-panel";
    retry.addEventListener("click", () => {
      embedFor = "";
      embedState = "idle";
      embedMismatches = 0;
      lastRender = "";
      render();
    });
    acts.append(retry);
  }
  acts.append(...openButton(url));
  box.append(said, acts);
  return box;
}

// whenNear calls load once slot is within NEAR_SCREEN of what is on the screen, so a long chat does not
// load every card's panel at once. scrollMargin reaches past the edge of the chat's own scroller.
function whenNear(slot: Element, load: () => void): void {
  if (typeof IntersectionObserver === "undefined") return load();
  const margins: IntersectionObserverInit & { scrollMargin?: string } = { rootMargin: NEAR_SCREEN, scrollMargin: NEAR_SCREEN };
  embedNear = new IntersectionObserver((seen) => {
    if (!seen.some((e) => e.isIntersecting)) return;
    embedNear?.disconnect();
    embedNear = null;
    load();
  }, margins);
  embedNear.observe(slot);
}

function syncEmbed(slot: HTMLElement, t: Target | null, allowEmbed = true): void {
  // A schedule's panel only approves: once it no longer waits for approval there is nothing to frame.
  // An agent token request's panel is framed only once the card has read the request, found it
  // waiting on the owner, and knows everything in it.
  let framed = false;
  if (compactMode) {
    framed = allowEmbed && !!t && !state.deferred && !!state.status && isPendingTarget() &&
      ((t.kind === "proposal") ||
        (t.kind === "schedule") ||
        (t.kind === "agent_token" && state.unfamiliar.length === 0) ||
        (t.kind === "signoff"));
  } else {
    framed = t?.kind === "proposal" || (t?.kind === "schedule" && !(state.status && !scheduleNeedsApproval(state.status))) ||
      (t?.kind === "agent_token" && str(state.status?.effective_status) === "pending" && state.unfamiliar.length === 0) ||
      (t?.kind === "signoff" && !!state.status && signoffWaits(t, state.status));
  }
  const baseURL = t && framed && EMBED_ORIGIN && safeOrigin(t.url) === EMBED_ORIGIN ? t.embedUrl : "";
  const wantURL = baseURL ? (() => {
    const u = new URL(baseURL);
    if (compactMode) u.searchParams.set("compact", "1");
    return u.toString();
  })() : "";
  if (!wantURL) {
    if (embedFor) {
      embedFor = "";
      clearEmbed(slot, "idle");
    }
    return;
  }
  if (wantURL === embedFor) return;
  embedFor = wantURL;
  embedLinkEnded = false;
  if (!compactMode || !t) return loadEmbed(slot, t, wantURL);
  slotShows = "";
  clearEmbed(slot, "waiting");
  slot.style.minHeight = PANEL_PX[t.kind] + "px";
  slot.append(el("p", "embed-wait", "Loading the buttons…"));
  whenNear(slot, () => loadEmbed(slot, t, wantURL));
}

function loadEmbed(slot: HTMLElement, t: Target | null, wantURL: string): void {
  const wait = slot.querySelector(".embed-wait");
  clearEmbed(slot, "loading");
  const u = new URL(wantURL);
  if (currentTheme) u.searchParams.set("theme", currentTheme);
  const frame = document.createElement("iframe");
  frame.className = "embed-frame pending";
  frame.title = t?.kind === "schedule" ? "Intelligence schedule approval" : t?.kind === "agent_token" ? "Intelligence agent token decision" : t?.kind === "signoff" ? "Intelligence sign-off" : "Intelligence proposal approval";
  frame.src = u.toString();
  embedFrame = frame;
  slot.replaceChildren(...(wait ? [wait] : []), frame);
  embedTimer = setTimeout(() => {
    if (embedState !== "loading") return;
    if (!compactMode) return embedFailed();
    // A slow panel may still come: it loads on behind the notice, and takes its place when it does.
    slot.querySelector(".embed-wait")?.replaceWith(panelMissing(t?.url ?? ""));
    settle(slot);
    reportSize();
  }, EMBED_READY_TIMEOUT_MS);
}

// statusLabel turns proposal and run statuses into the words and colour the card shows.
function statusLabel(): [string, Tone] {
  const t = state.target;
  const s = state.status;
  if (!t || !s) return ["Loading", "muted"];
  const run = (st: string): [string, Tone] => {
    switch (st) {
      case "waiting": return ["Waiting on you", "warn"];
      case "parked_signoff": return ["Waiting on your sign-off", "warn"];
      case "queued": return ["Queued", "info"];
      case "finding_project": return ["Finding the project", "info"];
      case "starting": return ["Starting", "info"];
      case "running": return ["Running", "info"];
      case "succeeded": return ["Succeeded", "ok"];
      case "failed": return ["Failed", "bad"];
      case "canceled": return ["Canceled", "muted"];
    }
    return [st || "Unknown", "muted"];
  };
  if (t.kind === "ask") {
    // A run parked for its sign-off still waits on the owner: it is not answered.
    const [label, tone] = run(str(s.status));
    return str(s.status) === "waiting" || str(s.status) === "parked_signoff" ? [label, tone] : ["Answered · " + label, tone];
  }
  if (t.kind === "signoff") {
    if (signoffWaits(t, s)) return [secretsPending(s) ? "Waiting on you · it also asks for secrets" : "Waiting on your sign-off", "warn"];
    const st = str(s.status);
    if ((st === "waiting" || st === "parked_signoff") && str(s.ask_event_id)) return ["It asked again · show it again", "info"];
    if (FINISHED_RUN.has(st)) return ["Answered · " + run(st)[0], run(st)[1]];
    return ["Answered · " + run(st)[0].toLowerCase(), "ok"];
  }
  if (t.kind === "agent_token") {
    switch (str(s.effective_status)) {
      case "pending": return ["Waiting for your decision", "warn"];
      case "request_expired": return ["Ended undecided", "muted"];
      case "denied": return ["Denied", "bad"];
      case "approved": return ["Approved · waiting for the agent to claim it", "ok"];
      case "active": return ["Approved · Active", "ok"];
      case "expired": return ["Approved · Expired", "muted"];
      case "revoked": return ["Approved · Revoked", "muted"];
    }
    return [str(s.effective_status) || "Unknown", "muted"];
  }
  if (t.kind === "schedule") {
    if (modelAsked(s)) return ["New model waiting for your approval", "warn"];
    switch (str(s.status)) {
      case "pending_approval": return ["Waiting for your approval", "warn"];
      case "paused": return s.approved_at ? ["Approved · paused", "info"] : ["Staged · waiting for your approval", "warn"];
      case "active": return [s.approved_at ? "Approved · active" : "Active", "ok"];
      case "ended": return ["Ended", "muted"];
    }
    return [str(s.status) || "Unknown", "muted"];
  }
  switch (str(s.effective_status)) {
    case "pending": return ["Waiting for your review", "warn"];
    case "applied":
      if (str(s.operation) === "channel_post") return ["Approved · posted", "ok"];
      if (s.started_run_id) return ["Approved · run " + run(str(s.run_status))[0].toLowerCase(), "ok"];
      return ["Approved", "ok"];
    case "rejected": return ["Rejected", "bad"];
    case "withdrawn": return ["Withdrawn", "muted"];
    case "expired": return ["Expired", "muted"];
    case "stale": return [str(s.operation).startsWith("bot_") ? "Stale: the bot changed" : str(s.operation) === "channel_post" ? "Stale: its channel or topic changed" : "Stale: the workflow changed", "muted"];
    case "undone": return ["Undone", "muted"];
  }
  return [str(s.effective_status) || "Unknown", "muted"];
}

const OPERATION: Record<string, string> = {
  run: "Run proposal",
  create: "New workflow proposal",
  update: "Workflow change proposal",
  delete: "Workflow deletion proposal",
  bot_create: "New bot proposal",
  bot_update: "Bot change proposal",
  bot_delete: "Bot deletion proposal",
  bot_unarchive: "Bring back an archived bot",
  channel_post: "Message for Channels",
};

function el<K extends keyof HTMLElementTagNameMap>(tag: K, cls?: string, text?: string): HTMLElementTagNameMap[K] {
  const node = document.createElement(tag);
  if (cls) node.className = cls;
  if (text !== undefined) node.textContent = text;
  return node;
}

function field(parent: HTMLElement, label: string, value: string): void {
  if (!value) return;
  const row = el("div", "field");
  row.append(el("span", "label", label), el("span", "value", value));
  parent.append(row);
}

// block shows long text (a brief, a diff, a draft) clamped, with a toggle to show all of it.
function block(parent: HTMLElement, label: string, text: string, cls = ""): void {
  if (!text) return;
  const wrap = el("section", "block");
  wrap.append(el("div", "label", label));
  const open = expanded.has(label);
  const pre = el("pre", "text " + (open ? "" : "clamped ") + cls, text);
  wrap.append(pre);
  if (text.split("\n").length > 10 || text.length > 900) {
    const toggle = el("button", "link", open ? "Show less" : "Show all");
    toggle.type = "button";
    toggle.addEventListener("click", () => {
      const clamped = pre.classList.toggle("clamped");
      if (clamped) expanded.delete(label);
      else expanded.add(label);
      toggle.textContent = clamped ? "Show all" : "Show less";
      reportSize();
    });
    wrap.append(toggle);
  } else {
    pre.classList.remove("clamped");
  }
  parent.append(wrap);
}

function pretty(v: Json | undefined): string {
  if (v === null || v === undefined) return "";
  if (typeof v === "string") {
    try {
      return JSON.stringify(JSON.parse(v) as Json, null, 2);
    } catch {
      return v;
    }
  }
  return JSON.stringify(v, null, 2);
}

function footText(): string {
  const checked = state.checkedAt ? "Checked " + state.checkedAt.toLocaleTimeString() + (state.polling ? " · updating live" : "") + ". " : "";
  if (state.target?.kind === "ask") {
    return checked + "Only you can answer, in Intelligence; this card cannot reply for you.";
  }
  if (state.target?.kind === "signoff") {
    const t = state.target;
    if (state.status && !signoffWaits(t, state.status)) return checked + "This card was for one ask; it no longer waits on it. See where the run is in Intelligence.";
    if (embedState === "ready") return checked + "Only you can sign off or reply, with your Intelligence password in the panel below; this chat and the agent cannot.";
    return checked + "Sign off in Intelligence; this card cannot sign off.";
  }
  if (state.target?.kind === "agent_token") {
    if (state.unfamiliar.length) return checked + "Decide it in Intelligence: this card cannot show all it asks for.";
    if (state.status && str(state.status.effective_status) !== "pending") return checked + "Revoke it or see what the agent did with it in Intelligence.";
    if (embedState === "ready") return checked + "Only you can decide, in the panel below: everything the agent asked is checked; uncheck any you do not grant.";
    return checked + "Decide it in Intelligence; this card cannot decide anything.";
  }
  if (state.target?.kind === "schedule") {
    if (state.status && !scheduleNeedsApproval(state.status)) return checked + "Pause, change or delete it in Intelligence.";
    if (embedState === "ready") return checked + "Inline approval below uses a presigned, schedule-scoped link that approves only the version it shows.";
    return checked + "Approve it in Intelligence; this card cannot approve anything.";
  }
  if (embedState === "ready") {
    return checked + "Inline approvals below use a presigned, proposal-scoped link.";
  }
  return checked + "Approve or reject in Intelligence; this card cannot approve anything.";
}

function localShortTime(v: Json | undefined): string {
  const raw = str(v);
  if (!raw) return "";
  const d = new Date(raw);
  if (Number.isNaN(d.getTime())) return "";
  const now = new Date();
  const sameDay = d.getFullYear() === now.getFullYear() && d.getMonth() === now.getMonth() && d.getDate() === now.getDate();
  return sameDay
    ? d.toLocaleTimeString([], { hour: "numeric", minute: "2-digit" })
    : d.toLocaleString([], { month: "short", day: "numeric", hour: "numeric", minute: "2-digit" });
}

function compactComputer(host: string): string {
  return host === "auto" ? "Whichever is free" : host || "The workflow's own";
}

function parseJsonVal(v: Json | undefined): Json | null {
  if (v === null || v === undefined) return null;
  if (typeof v === "string") {
    try {
      return JSON.parse(v) as Json;
    } catch {
      return null;
    }
  }
  return v;
}

const SHORT_ACTION: Record<string, string> = {
  approve: "approve sign-offs",
  deny: "deny asks",
  input: "reply to runs",
  launch: "launch runs",
  create: "create workflows",
  "proposal-approve": "approve proposals",
  "proposal-reject": "reject proposals",
  "proposal-edit": "edit proposals",
  "proposal-withdraw": "withdraw proposals",
  "proposal-approve-privileged": "approve privileged changes",
  bot_edit: "edit any bot",
  bot_delete: "delete any bot",
  bot_unarchive: "bring back any archived bot",
};

function joinList(items: string[]): string {
  if (items.length === 0) return "";
  if (items.length === 1) return items[0]!;
  if (items.length === 2) return items[0] + " and " + items[1];
  return items.slice(0, -1).join(", ") + ", and " + items[items.length - 1];
}

function compactAgentTokenScope(d: Row): string {
  const scope = str(d.requested_scope);
  const val = str(d.requested_scope_value);
  switch (scope) {
    case "all": return "Every run in your account";
    case "repo": return val || "One repository";
    case "workflow": return str(d.requested_workflow_name) || "One workflow";
    case "workflows": {
      const names = (Array.isArray(d.workflows) ? d.workflows : [])
        .filter((w) => isObj(w) && w.requested === true)
        .map((w) => str((w as Row).name) || "(unnamed)");
      return names.length ? names.join(", ") : "Selected workflows";
    }
    case "run": return str(d.requested_run_title) || "One run";
  }
  return scope || "";
}

// comebackFacts says what a bot_unarchive proposal brings back and what it does not.
function comebackFacts(d: Row): Array<[string, string]> {
  const doc = parseJsonVal(d.proposed_doc);
  if (!isObj(doc)) return [];
  const list = (v: Json | undefined): string => strings(v).map((s) => s.replace(/\.$/, "")).join(". ");
  const facts: Array<[string, string]> = [["Comes back", list(doc.comesBack)], ["Does not", list(doc.staysEnded)]];
  return facts.filter(([, v]) => v !== "");
}

// channelPost is the message of a channel_post proposal, as the server read it when it was proposed: where it
// goes, its whole text, and what posting it does (bot.PostSnapshot).
function channelPost(d: Row): { reply: boolean; channel: string; topic: string; text: string; effects: string[]; refs: string[] } | null {
  const doc = parseJsonVal(d.proposed_doc);
  if (str(d.operation) !== "channel_post" || !isObj(doc)) return null;
  const refs = Array.isArray(doc.refs) ? doc.refs.filter(isObj).map((r) => str(r.kind).replace(/_/g, " ") + ": " + (str(r.title) || str(r.id) || str(r.path))) : [];
  return { reply: str(doc.topicId) !== "", channel: "#" + str(doc.channel), topic: str(doc.topic), text: str(doc.text), effects: strings(doc.effects), refs };
}

function compactProposalSecretNames(d: Row): string[] {
  const parsed = parseJsonVal(d.secret_slots);
  if (!Array.isArray(parsed)) return [];
  return parsed.map((s) => (isObj(s) ? str(s.name) : "")).filter(Boolean);
}

function compactRisks(t: Target, d: Row, s: Row): Array<{ danger: boolean; text: string }> {
  const risks: Array<{ danger: boolean; text: string }> = [];
  if (t.kind === "agent_token") {
    const actions = strings(d.requested_actions);
    const repos = strings(d.requested_launch_repos);
    if (state.unfamiliar.length) {
      risks.push({ danger: true, text: "Has permissions this card cannot show: review in Intelligence." });
    }
    if (str(d.requested_scope) === "all") {
      risks.push({ danger: false, text: "Wide scope: covers every run in your account." });
    }
    const { open } = agentTokenWorkflows(d, false, actions.includes("launch"), repos);
    if (open.length) {
      risks.push({ danger: true, text: "Wide scope: may launch " + open.join(", ") + " in any repository." });
    }
    if (actions.includes("proposal-approve-privileged")) {
      risks.push({ danger: true, text: "Wide scope: can approve workflow, bot, schedule, secret, and token changes." });
    }
    if (actions.includes("bot_edit")) {
      risks.push({ danger: true, text: "Wide scope: can edit any bot's model, files, and routines, and let bots run on any of your computers." });
    }
    if (actions.includes("bot_delete")) {
      risks.push({ danger: true, text: "Can delete: may archive or delete any bot." });
    }
    if (actions.includes("bot_unarchive")) {
      risks.push({ danger: true, text: "Wide scope: can bring back any archived bot, with its routines." });
    }
  } else if (t.kind === "proposal") {
    const op = str(d.operation) || str(state.args.operation);
    if (op === "delete" || op === "bot_delete") {
      risks.push({ danger: true, text: op === "bot_delete" ? "Deletes this bot and ends its active turns and routines." : "Deletes this workflow." });
    }
    if (Number(d.revision) > 1 || state.changedWhileOpen) {
      risks.push({ danger: false, text: Number(d.revision) > 1 ? "Edited (revision " + str(d.revision) + "): review the updated details before approving." : "Edited: this request changed while open; review it again before approving." });
    }
    if (d.on_devbox === true || str(d.on_devbox) === "true") {
      risks.push({ danger: false, text: "Spending: runs on a burst devbox with hourly cost." });
    }
    const secrets = compactProposalSecretNames(d);
    if (secrets.length) {
      risks.push({ danger: false, text: "Secrets: asks for optional " + secrets.join(", ") + "." });
    }
    const propDoc = parseJsonVal(d.proposed_doc);
    if (isObj(propDoc)) {
      const def = isObj(propDoc.definition) ? propDoc.definition : null;
      if (propDoc.primary === true) risks.push({ danger: false, text: "Wide scope: sets this bot as the primary bot." });
      if (def && str(def.pdw) === "write") risks.push({ danger: false, text: "Wide scope: requests read and write PDW access." });
      if (def && str(def.trigger) === "email") risks.push({ danger: false, text: "Triggers automatically on incoming email." });
    }
  } else if (t.kind === "schedule") {
    if (state.changedWhileOpen || (str(d.updated_by) && str(d.updated_by) !== str(d.created_by))) {
      risks.push({ danger: false, text: str(d.updated_by) && str(d.updated_by) !== str(d.created_by) ? "Edited by " + str(d.updated_by) + ": review the updated schedule before approving." : "Edited: this schedule changed while open; review it again before approving." });
    }
  } else if (t.kind === "signoff") {
    const n = secretsPending(s);
    if (n) {
      risks.push(t.embedUrl ? { danger: false, text: "Also asks for " + (n === 1 ? "a secret" : n + " secrets") + "." }
        : { danger: true, text: "Secrets: open in Intelligence so secrets are not dismissed." });
    }
    const review = parseJsonVal(s.review ?? d.review);
    if (isObj(review)) {
      const reasons = strings(review.reasons);
      if (reasons.length) {
        risks.push({ danger: false, text: "Needs you: " + reasons.join("; ") });
      }
    }
  }
  return risks;
}

type Fact = [label: string, value: string];

interface CompactSummary {
  sentence: string;
  facts: Fact[]; // all facts that matter for the decision
  subject: string;
}

interface BotEffectItem {
  key: string;
  label: string;
  effect: string;
  old: string;
  new: string;
  ownerOnly: boolean;
}

interface BotGroupMemberItem {
  proposalId: string;
  revision: number;
  botId: string;
  botSlug: string;
  botName: string;
  botEmoji: string;
  summary: string;
  reason: string;
  adviceBotName: string;
  adviceVerdict: string;
  adviceReason: string;
  adviceAboutSelf: boolean;
  fromPrimaryBot: boolean;
}

function parseBotEffects(d: Row): BotEffectItem[] {
  const raw = parseJsonVal(d.bot_effects);
  if (!Array.isArray(raw)) return [];
  const out: BotEffectItem[] = [];
  for (const item of raw) {
    if (!isObj(item)) continue;
    out.push({
      key: str(item.key),
      label: str(item.label) || str(item.key),
      effect: str(item.effect),
      old: str(item.old),
      new: str(item.new),
      ownerOnly: item.ownerOnly === true,
    });
  }
  return out;
}

function parseGroupMembers(d: Row): BotGroupMemberItem[] {
  const raw = parseJsonVal(d.group_members);
  if (!Array.isArray(raw)) return [];
  const out: BotGroupMemberItem[] = [];
  for (const item of raw) {
    if (!isObj(item) || !UUID_RE.test(str(item.proposalId))) continue;
    out.push({
      proposalId: str(item.proposalId),
      revision: Number(item.revision ?? 0),
      botId: str(item.botId),
      botSlug: str(item.botSlug),
      botName: str(item.botName) || str(item.botSlug),
      botEmoji: str(item.botEmoji),
      summary: str(item.summary),
      reason: str(item.reason),
      adviceBotName: str(item.adviceBotName),
      adviceVerdict: str(item.adviceVerdict),
      adviceReason: str(item.adviceReason),
      adviceAboutSelf: item.adviceAboutSelf === true,
      fromPrimaryBot: item.fromPrimaryBot === true,
    });
  }
  return out;
}

function truthfulProposalAsker(d: Row): { label: string; claimed: boolean; unknown: boolean; runId: string; host: string; at: string } {
  const kind = str(d.asker_kind);
  const host = str(d.asker_host);
  const at = localShortTime(d.created_at);
  if (kind === "bot") return { label: str(d.pa_asker_name) || str(d.asker_name) || "A bot", claimed: false, unknown: false, runId: "", host, at };
  if (kind === "run") return { label: str(d.pa_asker_name) || str(d.asker_name) || "A workflow run", claimed: false, unknown: false, runId: str(d.asker_run_id), host, at };
  if (kind === "agent") return { label: str(d.pa_asker_name) || str(d.asker_name) || "An agent session", claimed: false, unknown: false, runId: "", host, at };
  if (kind === "claimed") return { label: str(d.pa_asker_name) || str(d.asker_name) || "An agent", claimed: true, unknown: false, runId: "", host, at };
  if (kind === "unknown") return { label: "Unknown asker", claimed: false, unknown: true, runId: "", host, at };
  return { label: str(d.asker_name) || "An agent", claimed: false, unknown: false, runId: "", host, at };
}

function renderBotEffectsEl(effects: BotEffectItem[]): HTMLElement {
  const ul = el("ul", "bot-effects");
  for (const e of effects) {
    const li = el("li", "bot-effect-item");
    if (e.effect) li.append(el("div", "bot-effect-sentence", e.effect));
    const vals = el("div", "bot-effect-values", e.label + ": ");
    const long = longChange(e);
    if (long) vals.append(document.createTextNode(long.size));
    else vals.append(el("code", "", e.old), document.createTextNode(" → "), el("code", "", e.new));
    li.append(vals);
    if (long?.diff) {
      const pre = el("pre", "whole-text", long.diff);
      pre.dataset.effectDiff = "";
      pre.tabIndex = 0;
      li.append(pre);
    }
    ul.append(li);
  }
  return ul;
}

// groupWhys is why each bot of the group is changed, or null when the whole group has one reason.
function groupWhys(members: BotGroupMemberItem[]): Array<[string, string]> | null {
  const reasons = botWords(members, (m) => m.reason);
  return reasons.length > 1 ? reasons.map((r) => [r.bots, r.text || NO_REASON]) : null;
}

// perBot lists what is said of each bot of a group when it is not the same for all.
function perBot(entries: Array<[string, string]>): HTMLElement {
  const ul = el("ul", "per-bot");
  for (const [bots, words] of entries) {
    const li = el("li");
    li.append(el("strong", "", bots + ": "), document.createTextNode(words));
    ul.append(li);
  }
  return ul;
}

// reviewGroupAgain leaves the outcomes of a group decision for the request as it is now, when its
// own proposal still waits: every bot of it that failed or was left out can be decided again.
function reviewGroupAgain(): void {
  state.groupOutcomes = null;
  state.groupExcluded = {};
  state.actionError = "";
  pollStarted = Date.now();
  void loadDetails().then(() => schedulePoll());
}

function runGroupDecision(action: "approve" | "reject", members: BotGroupMemberItem[]): void {
  if (state.actionBusy) return;
  const selected = members.filter((m) => !state.groupExcluded[m.proposalId]);
  if (selected.length === 0) return;
  state.actionBusy = true;
  state.actionError = "";
  render();
  const ids = selected.map((m) => m.proposalId);
  const revisions: Record<string, number> = {};
  for (const m of selected) {
    if (m.revision > 0) revisions[m.proposalId] = m.revision;
  }
  const selSet = new Set(ids);
  request("intelligence/decide-proposal-group", { action, ids, revisions, reason: action === "reject" ? "Not now" : "" })
    .then((res) => {
      state.actionBusy = false;
      const outcomes: Record<string, { status: string; message?: string }> = {};
      const list = isObj(res) && Array.isArray(res.results) ? res.results : [];
      const byId = new Map<string, { status: string; message?: string }>();
      for (const r of list) {
        if (isObj(r) && typeof r.id === "string") {
          byId.set(r.id, { status: str(r.status), message: str(r.message) });
        }
      }
      for (const m of members) {
        const got = byId.get(m.proposalId);
        if (got) outcomes[m.proposalId] = got;
        else if (!selSet.has(m.proposalId)) outcomes[m.proposalId] = { status: "left_out" };
        else outcomes[m.proposalId] = { status: "error", message: "no result" };
      }
      state.groupOutcomes = outcomes;
      pollStarted = Date.now();
      return refreshStatus().then(() => schedulePoll());
    })
    .catch((e: unknown) => {
      state.actionBusy = false;
      state.actionError = e instanceof Error ? e.message : String(e);
      render();
    });
}

function compactSummaryAndFacts(t: Target, d: Row, s: Row): CompactSummary {
  if (t.kind === "agent_token") {
    const who = str(d.asker_name) || "An agent";
    const acts = strings(d.requested_actions).map((a) => SHORT_ACTION[a] ?? a);
    const what = acts.length ? joinList(acts) : "an approval token";
    const ttl = ttlText(Number(d.requested_ttl_seconds));
    const sentence = who + " wants to " + what + (ttl ? " for " + ttl : "") + ".";
    const facts: Array<[string, string]> = [];
    if (str(d.reason)) facts.push(["Why", str(d.reason)]);
    const scope = compactAgentTokenScope(d);
    if (scope) facts.push(["Scope", scope]);
    const repos = strings(d.requested_launch_repos);
    if (repos.length) facts.push(["Launch in", repos.join(", ")]);
    if (str(d.request_expires_at)) {
      const exp = localShortTime(d.request_expires_at);
      if (exp) facts.push(["Request ends", exp]);
    }
    return { sentence, facts, subject: str(d.reason) || what };
  }
  if (t.kind === "proposal") {
    const op = str(d.operation) || str(state.args.operation);
    const wf = str(d.workflow_name) || str(d.title) || "a workflow";
    const who = str(d.asker_name) || "An agent";
    const summary = str(d.summary) || str(state.args.summary);
    if (op === "run") {
      // Match previewOf in internal/web/ts/bots_next/needs.ts: exact words, facts and order.
      const sentence = who + " wants to run " + wf + (summary ? ": " + summary : ".");
      const repoVal = str(d.repo) || str(state.args.repo);
      const mode = str(d.project_mode);
      const dir = str(d.project_directory);
      const repo = repoVal || (mode === "fixed" && dir) || (mode === "map" ? "Chosen by the workflow from its list" : "Found by the workflow");
      const comp = compactComputer(str(d.host) || str(state.args.host) || str(d.before_host) || str(d.workflow_host));
      const facts: Array<[string, string]> = [
        ["Repository", repo],
        ["Computer", comp],
      ];
      const deps = Number(d.dep_count ?? 0);
      if (deps > 0) {
        facts.push(["Starts", "after " + (deps === 1 ? "another run or request" : deps + " other runs or requests")]);
      }
      const prompt = str(d.input) || str(state.args.input);
      if (prompt) facts.push(["Prompt", prompt]);
      return { sentence, facts, subject: summary || wf };
    }
    if (op === "channel_post") {
      const p = channelPost(d);
      const where = p ? (p.reply ? `reply in “${p.topic}” (${p.channel})` : `start the topic “${p.topic}” in ${p.channel}`) : "post in Channels";
      const facts: Fact[] = [];
      if (str(d.reason)) facts.push(["Why", str(d.reason)]);
      if (summary) facts.push(["What", summary]);
      if (p?.effects.length) facts.push(["On approval", p.effects.join(" ")]);
      if (p?.refs.length) facts.push(["Points at", p.refs.join(", ")]);
      const exp = localShortTime(d.expires_at);
      if (exp) facts.push(["Expires", exp]);
      return { sentence: `${who} wants to ${where}, in your name.`, facts, subject: summary || where };
    }
    const verb: Record<string, string> = {
      create: "create workflow",
      update: "update workflow",
      delete: "delete workflow",
      bot_create: "create bot",
      bot_update: "update bot",
      bot_delete: "delete bot",
      bot_unarchive: "bring back archived bot",
    };
    const asker = op === "bot_update" ? truthfulProposalAsker(d) : null;
    const members = op === "bot_update" ? parseGroupMembers(d) : [];
    const isGroup = members.length > 1;
    let sentence = who + " wants to " + (verb[op] ?? "change") + " " + wf + ".";
    if (op === "bot_update" && asker) {
      const actionText = isGroup ? `change ${members.length} bots` : `update bot ${wf}`;
      if (asker.unknown) {
        sentence = `Unknown asker wants to ${actionText} (did not say who it is${asker.host ? " · " + asker.host : ""}${asker.at ? " · " + asker.at : ""}).`;
      } else if (asker.claimed) {
        sentence = `${asker.label} (claimed) wants to ${actionText}.`;
      } else if (asker.runId) {
        sentence = `Run "${asker.label}" wants to ${actionText}.`;
      } else {
        sentence = `${asker.label} wants to ${actionText}.`;
      }
    }
    // A change to a bot's settings is drawn from its effects instead (renderCompact).
    const facts: Fact[] = [];
    if (str(d.reason)) facts.push(["Why", str(d.reason)]);
    if (summary) facts.push(["What", summary]);
    if (op === "bot_create") {
      const propDoc = parseJsonVal(d.proposed_doc);
      if (isObj(propDoc)) {
        facts.push(["Main chat", propDoc.ownerMain === true ? "Only you and the bot; other work in the background" : "Everyone"]);
      }
    }
    if (op === "bot_unarchive") facts.push(...comebackFacts(d));
    const comp = str(d.host) || str(d.workflow_host);
    if (comp) facts.push(["Computer", compactComputer(comp)]);
    const exp = localShortTime(d.expires_at);
    if (exp) facts.push(["Expires", exp]);
    return { sentence, facts, subject: summary || wf };
  }
  if (t.kind === "schedule") {
    const who = str(d.asker_name) || "An agent";
    const wf = str(d.workflow_name) || str(d.name) || "a workflow";
    const cad = cadenceText(d);
    const tz = !str(d.run_at) ? str(d.timezone) : "";
    const whenText = cad && tz && !cad.includes(tz) ? cad + " (" + tz + ")" : cad;
    const exp = localShortTime(d.expires_at);
    const asked = modelAsked(d);
    if (asked) {
      const facts: Array<[string, string]> = [["Now", modelText(d.model_now, d.group_names)], ["Asked for", asked], ["Runs", whenText + ", unchanged until you approve"]];
      const by = parseJsonVal(d.pending_model);
      return { sentence: ((isObj(by) && str(by.by)) || "An agent") + " wants another model for " + (str(d.name) || wf) + ".", facts, subject: str(d.name) || wf };
    }
    const sentence = who + " wants to schedule " + wf + (whenText ? " " + whenText : "") + ".";
    const facts: Array<[string, string]> = [];
    if (str(d.name) && str(d.name) !== wf) facts.push(["Schedule", str(d.name)]);
    facts.push(["Computer", compactComputer(str(d.host)) + (str(d.repo) ? " · " + str(d.repo) : "")]);
    const limits = [str(d.max_runs) ? "at most " + str(d.max_runs) + " runs" : "", exp ? "until " + exp : ""].filter(Boolean).join(" · ");
    facts.push(["Limit", limits || "No end date"]);
    if (d.runs_may_end === true) facts.push(["Ending", "its V2 runs may end it"]);
    const overlap = str(d.overlap);
    if (overlap === "queue") facts.push(["Overlap", "Queue behind running"]);
    else if (overlap === "allow") facts.push(["Overlap", "Run alongside active"]);
    if (str(d.input)) facts.push(["Input", str(d.input)]);
    return { sentence, facts, subject: str(d.name) || wf };
  }
  if (t.kind === "signoff") {
    const wf = str(d.workflow_name) || str(d.title) || "A run";
    const step = str(d.step_title) || "its sign-off step";
    const sentence = wf + " wants your sign-off on " + step + ".";
    const facts: Array<[string, string]> = [];
    if (str(d.workflow_name) && str(d.title)) facts.push(["Task", str(d.title)]);
    const ask = str(s.ask_text) || str(d.ask_text);
    if (ask) facts.push(["Asks", ask]);
    const place = [str(d.repo), str(d.host)].filter(Boolean).join(" · ");
    if (place) facts.push(["Where", place]);
    const review = parseJsonVal(s.review ?? d.review);
    return { sentence, facts, subject: str(d.title) || step };
  }
  const wf = str(d.workflow_name) || str(d.title) || "A run";
  const facts: Array<[string, string]> = [
    ...(str(d.step_title) ? [["Step", str(d.step_title)] as [string, string]] : []),
    ...(str(s.note) || str(d.note) ? [["Asks", str(s.note) || str(d.note)] as [string, string]] : []),
  ];
  return {
    sentence: wf + " has a question for you.",
    facts,
    subject: str(d.title) || wf,
  };
}

function buildWholeBox(t: Target, d: Row, s: Row, facts: Fact[]): { box: HTMLElement; tooLarge: boolean } {
  const box = el("div", "whole-box");
  box.dataset.whole = "";
  const op = str(d.operation) || str(state.args.operation);

  // For plain run proposals, match Whole in bots_next/needsyou.tsx: all facts, then full Prompt in a scrollable box.
  const dlFacts: Array<[string, string]> = [];
  let wholeLabel = "";
  let wholeText = "";
  let wholeProse = true;
  let tooLarge = false;

  if (t.kind === "proposal") {
    if (op === "run") {
      const summary = str(d.summary) || str(state.args.summary);
      const wf = str(d.workflow_name) || str(d.title);
      if (summary) dlFacts.push(["What", summary]);
      if (wf) dlFacts.push(["Workflow", wf]);
      for (const [k, v] of facts) {
        if (k !== "Prompt") dlFacts.push([k, v]);
      }
      wholeLabel = "Prompt";
      wholeText = str(d.input) || str(state.args.input);
    } else {
      for (const [k, v] of facts) dlFacts.push([k, v]);
      if ((op === "update" || op === "bot_update") && d.before_doc && d.proposed_doc) {
        wholeLabel = "Change";
        wholeText = lineDiff(pretty(d.before_doc), pretty(d.proposed_doc));
        wholeProse = false;
        if (wholeText === TOO_LARGE_DIFF) tooLarge = true;
      } else if (op === "create" || op === "bot_create") {
        wholeLabel = "Proposed";
        wholeText = pretty(d.proposed_doc);
        wholeProse = false;
      } else if (op === "channel_post") {
        const p = channelPost(d);
        wholeLabel = "Message";
        wholeText = p?.text ?? "";
        // approved here only once its text is here to be read
        if (!wholeText) tooLarge = true;
      } else if (op === "bot_delete" || op === "delete") {
        wholeLabel = op === "bot_delete" ? "Bot to archive" : "Workflow to delete";
        wholeText = pretty(d.before_doc);
        wholeProse = false;
      }
    }
  } else if (t.kind === "agent_token") {
    for (const [k, v] of facts) {
      if (k !== "Why") dlFacts.push([k, v]);
    }
    const actions = strings(d.requested_actions);
    const repos = strings(d.requested_launch_repos);
    const parts: string[] = [];
    if (str(d.reason)) parts.push("Why: " + str(d.reason));
    if (actions.length) parts.push("What it may do:\n" + agentTokenActionsText(actions));
    // M8: omit raw workflow UUIDs in the whole request (UUIDs stay in Details only).
    const { text: wfText } = agentTokenWorkflows(d, false, actions.includes("launch"), repos, false);
    if (wfText) parts.push("Workflows:\n" + wfText);
    wholeLabel = "Full request";
    wholeText = parts.join("\n\n");
  } else if (t.kind === "schedule") {
    for (const [k, v] of facts) {
      if (k !== "Input") dlFacts.push([k, v]);
    }
    if (str(d.overlap) && !facts.some(([k]) => k === "Overlap")) dlFacts.push(["Overlap", str(d.overlap)]);
    wholeLabel = "Input each run gets";
    wholeText = str(d.input);
    wholeProse = false;
  } else if (t.kind === "signoff") {
    for (const [k, v] of facts) {
      if (k !== "Asks") dlFacts.push([k, v]);
    }
    const review = parseJsonVal(s.review ?? d.review);
    if (isObj(review) && Number(review.files ?? 0) > 0) {
      dlFacts.push(["Changed", str(review.files) + " file" + (Number(review.files) === 1 ? "" : "s")]);
    }
    wholeLabel = "The run asks";
    wholeText = str(s.ask_text) || str(d.ask_text);
  } else {
    for (const [k, v] of facts) dlFacts.push([k, v]);
  }

  if (dlFacts.length) {
    const dl = el("dl", "whole-facts");
    for (const [k, v] of dlFacts) {
      if (!v) continue;
      const dd = el("dd");
      dd.append(el("div", "fact-text", v));
      dl.append(el("dt", "", k), dd);
    }
    if (dl.childElementCount) box.append(dl);
  }
  if (wholeText) {
    if (wholeLabel) box.append(el("span", "whole-label", wholeLabel));
    const pre = el("pre", wholeProse ? "whole-text prose" : "whole-text", wholeText);
    pre.dataset.wholeText = "";
    pre.tabIndex = 0;
    box.append(pre);
  }
  return { box, tooLarge };
}

// cueOverflow makes it plain, under each text of the card that is longer than its box, that there is
// more to read, and again when its end is reached. A redraw keeps where the reader was (places).
const SCROLL_BOXES = ".whole-text, .fact-text";
let boxObserver: ResizeObserver | null = null;
const readPlaces = (card: Element): Map<string, number> =>
  new Map([...card.querySelectorAll<HTMLElement>(SCROLL_BOXES)].map((box) => [box.textContent ?? "", box.scrollTop]));
function cueOverflow(card: Element, places: Map<string, number>): void {
  const syncs = new Map<Element, () => void>();
  boxObserver = typeof ResizeObserver === "undefined" ? null : new ResizeObserver((sized) => sized.forEach((e) => syncs.get(e.target)?.()));
  for (const box of card.querySelectorAll<HTMLElement>(SCROLL_BOXES)) {
    const cue = el("p", "more-cue");
    cue.setAttribute("aria-hidden", "true"); // the whole text is there for a screen reader
    const sync = (): void => {
      const over = box.scrollHeight > box.clientHeight + 1;
      const more = over && box.scrollTop + box.clientHeight < box.scrollHeight - 2;
      cue.hidden = !over;
      cue.textContent = more ? "Scroll for the rest" : "End of the text";
      box.classList.toggle("more", more);
      if (over) box.tabIndex = 0;
    };
    box.after(cue);
    box.scrollTop = places.get(box.textContent ?? "") ?? 0;
    box.addEventListener("scroll", sync, { passive: true });
    syncs.set(box, sync);
    sync();
    boxObserver?.observe(box);
  }
}

function compactDecidedInfo(t: Target, d: Row, s: Row): { label: string; tone: Tone; at: string; canUndo: boolean; canRevoke: boolean } {
  const [rawLabel, tone] = statusLabel();
  if (t.kind === "agent_token") {
    const eff = str(s.effective_status);
    const label = eff === "approved" || eff === "active" ? "Approved" : eff === "denied" ? "Denied" : eff === "revoked" ? "Revoked" : eff === "expired" || eff === "request_expired" ? "Expired" : rawLabel;
    const at = localShortTime(eff === "revoked" ? (d.revoked_at || d.decided_at) : eff === "expired" ? d.expires_at : eff === "request_expired" ? d.request_expires_at : d.decided_at);
    return { label, tone, at, canUndo: false, canRevoke: eff === "approved" || eff === "active" };
  }
  if (t.kind === "proposal") {
    const eff = str(s.effective_status);
    const op = str(s.operation) || str(d.operation);
    const label = eff === "applied" ? "Approved" : eff === "rejected" ? "Declined" : eff === "undone" ? "Undone" : eff === "withdrawn" ? "Withdrawn" : eff === "expired" ? "Expired" : eff === "stale" ? "Stale" : rawLabel;
    const at = localShortTime(s.decided_at || d.decided_at);
    return { label, tone, at, canUndo: eff === "applied" && op !== "run" && op !== "channel_post", canRevoke: false };
  }
  if (t.kind === "schedule") {
    const st = str(s.status);
    const label = s.approved_at ? (st === "paused" ? "Approved · paused" : "Approved") : st === "ended" ? "Ended" : rawLabel;
    const at = localShortTime(s.approved_at || d.approved_at);
    return { label, tone, at, canUndo: false, canRevoke: false };
  }
  if (t.kind === "signoff") {
    const st = str(s.status);
    const approvedAt = str(s.approved_at || d.approved_at);
    const repliedAt = str(s.replied_at || d.replied_at);
    const canceledAt = str(s.canceled_at || d.canceled_at);
    const finishedAt = str(s.finished_at || d.finished_at);
    // M2: a recorded decision (Signed off or Replied) wins over the run's later status,
    // and each label is paired strictly with its own event's timestamp.
    if (approvedAt) return { label: "Signed off", tone: "ok", at: localShortTime(approvedAt), canUndo: false, canRevoke: false };
    if (repliedAt) return { label: "Replied", tone: "info", at: localShortTime(repliedAt), canUndo: false, canRevoke: false };
    if (st === "canceled") return { label: "Canceled", tone: "muted", at: localShortTime(canceledAt || finishedAt), canUndo: false, canRevoke: false };
    if (st === "failed") return { label: "Failed", tone: "bad", at: localShortTime(finishedAt), canUndo: false, canRevoke: false };
    if ((st === "waiting" || st === "parked_signoff") && str(s.ask_event_id)) return { label: "Asked again", tone: "info", at: "", canUndo: false, canRevoke: false };
    return { label: "Answered", tone: "info", at: localShortTime(finishedAt), canUndo: false, canRevoke: false };
  }
  return { label: rawLabel, tone, at: "", canUndo: false, canRevoke: false };
}

function runHostAction(method: "intelligence/undo-proposal" | "intelligence/revoke-agent-token", id: string): void {
  if (state.actionBusy) return;
  state.actionBusy = true;
  state.actionError = "";
  render();
  request(method, { id })
    .then(() => {
      state.actionBusy = false;
      state.confirmRevoke = false;
      state.actionError = "";
      pollStarted = Date.now();
      return refreshStatus().then(() => schedulePoll());
    })
    .catch((e: unknown) => {
      state.actionBusy = false;
      const msg = e instanceof Error ? e.message : String(e);
      state.actionError = msg ? (msg.endsWith(".") ? msg : msg + ".") : "Could not complete that action.";
      render();
    });
}

function buildCompactDetails(t: Target, d: Row, s: Row): HTMLElement {
  const details = el("details", "card-details");
  details.open = state.detailsOpen;
  const summary = el("summary", "", "Details");
  details.append(summary);
  const inner = el("div", "details-body");
  const meta = el("div", "meta");
  const op = str(d.operation) || str(state.args.operation);

  if (t.kind === "agent_token") {
    const agent = str(d.requested_agent_id);
    if (str(d.bot_id)) field(meta, "Asked by", "bot " + (str(d.bot_name) || "(archived)") + " (" + (str(d.bot_slug) || str(d.bot_id)) + ")");
    else field(meta, "Asked by", (agent ? "agent " + agent + " on " : "") + "host " + str(d.requested_host));
    field(meta, "Request", t.id);
    if (str(d.request_expires_at)) field(meta, "Request ends", when(d.request_expires_at));
    if (str(d.decided_at)) field(meta, "Decided", when(d.decided_at) + (str(d.decided_by) ? " by " + str(d.decided_by) : ""));
    if (meta.childElementCount) inner.append(meta);
    block(inner, "Why", str(d.reason), "prose");
    block(inner, "What it may do", agentTokenActionsText(strings(d.requested_actions)), "prose");
    agentTokenGrantFields(inner, d, str(d.requested_scope), strings(d.requested_actions), strings(d.requested_launch_repos), false);
    if (str(d.status) === "approved") {
      field(inner, "Granted scope", agentTokenScopeText(str(d.scope), str(d.scope_value), str(d.workflow_name) || str(d.run_title)));
      field(inner, "Granted actions", strings(d.actions).join(", "));
      if (str(d.expires_at)) field(inner, "Until", when(d.expires_at));
    }
    if (str(d.decision_note)) block(inner, "Note", str(d.decision_note), "prose");
  } else if (t.kind === "proposal") {
    field(meta, "Proposal", t.id);
    if (str(d.proposer)) field(meta, "Proposer", str(d.proposer));
    if (str(d.expires_at)) field(meta, "Expires", when(d.expires_at));
    if (meta.childElementCount) inner.append(meta);
    if (op === "run") block(inner, "Prompt", str(d.input) || str(state.args.input));
    if ((op === "update" || op === "bot_update") && d.before_doc && d.proposed_doc) {
      block(inner, "Change", lineDiff(pretty(d.before_doc), pretty(d.proposed_doc)), "diff");
    } else if (op === "create" || op === "bot_create") {
      block(inner, "Proposed", pretty(d.proposed_doc));
    } else if (op === "bot_delete" && d.before_doc) {
      block(inner, "Bot to archive", pretty(d.before_doc));
    } else if (op === "bot_unarchive") {
      for (const [k, v] of comebackFacts(d)) block(inner, k, v, "prose");
    } else if (op === "channel_post") {
      block(inner, "Message", channelPost(d)?.text ?? "", "prose");
    }
    if (str(s.reject_reason)) block(inner, "Declined because", str(s.reject_reason), "prose");
    renderPrefill(inner);
  } else if (t.kind === "schedule") {
    field(meta, "Schedule", t.id);
    if (d.runs_may_end === true) field(meta, "Ending", "its V2 runs may end it");
    if (str(d.overlap)) field(meta, "Overlap", str(d.overlap));
    if (str(d.created_by)) field(meta, "From", str(d.created_by));
    if (str(d.next_fire_at)) field(meta, "Next run", when(d.next_fire_at));
    if (meta.childElementCount) inner.append(meta);
    block(inner, "Input each run gets", str(d.input));
  } else if (t.kind === "signoff") {
    field(meta, "Run", t.id);
    if (str(d.asked_at)) field(meta, "Asked", when(d.asked_at));
    if (meta.childElementCount) inner.append(meta);
    block(inner, "The run asks", str(s.ask_text) || str(d.ask_text), "prose");
    const review = parseJsonVal(s.review ?? d.review);
    if (isObj(review) && Number(review.files) > 0) {
      field(inner, "Changed", str(review.files) + " file" + (Number(review.files) === 1 ? "" : "s"));
    }
  } else {
    field(meta, "Run", t.id);
    if (meta.childElementCount) inner.append(meta);
    block(inner, "The run asks", str(s.note) || str(d.note), "prose");
    renderPrefill(inner);
  }

  const links = el("div", "actions");
  if (t.url) {
    const open = el("button", "link", "Open in Intelligence");
    open.type = "button";
    open.dataset.action = "open";
    open.addEventListener("click", () => openLink(t.url));
    links.append(open);
  }
  const refresh = el("button", "link", "Refresh");
  refresh.type = "button";
  refresh.dataset.action = "refresh";
  refresh.addEventListener("click", () => {
    pollStarted = Date.now();
    void refreshStatus().then(() => schedulePoll());
  });
  links.append(refresh);
  inner.append(links);
  details.append(inner);
  details.addEventListener("toggle", () => {
    state.detailsOpen = details.open;
    reportSize();
  });
  return details;
}

function adviceVerdictLabel(v: string): string {
  switch (v) {
    case "approve": return "Approve";
    case "not_now": return "Not now";
    case "look_first": return "Look first";
    default: return "";
  }
}

function buildAdviceEl(t: Target, d: Row, s: Row): HTMLElement | null {
  if (t.kind !== "proposal" && t.kind !== "agent_token") return null;
  const hasStatusAdvice = "advice_verdict" in s;
  const verdict = hasStatusAdvice ? str(s.advice_verdict) : str(d.advice_verdict);
  const botName = hasStatusAdvice ? str(s.advice_bot_name) : str(d.advice_bot_name);
  const reason = hasStatusAdvice ? str(s.advice_reason) : str(d.advice_reason);
  const aboutSelf = hasStatusAdvice
    ? (s.advice_about_self === true || str(s.advice_about_self) === "true")
    : (d.advice_about_self === true || str(d.advice_about_self) === "true");
  const label = adviceVerdictLabel(verdict);
  if (label && reason) {
    const p = el("p", "card-advice v-" + verdict);
    p.dataset.advice = "";
    p.dataset.adviceVerdict = verdict;
    const speaker = (botName || "Primary bot") + (aboutSelf ? ", about itself" : "");
    p.append(el("strong", "", speaker + ": " + label + "."), document.createTextNode(" " + reason));
    return p;
  }
  if (d.from_primary_bot === true || str(d.from_primary_bot) === "true") {
    const p = el("p", "card-advice muted", "Own request — no separate advice.");
    p.dataset.advice = "";
    p.dataset.adviceSelf = "";
    return p;
  }
  if (state.prefill) return null;
  const p = el("p", "card-advice muted", "No advice yet.");
  p.dataset.advice = "";
  p.dataset.advicePending = "";
  return p;
}

function renderCompact(shell: Element, body: Element, embedSlot: HTMLElement, detailsSlot: Element, chatSlot: Element): void {
  shell.classList.add("compact");
  boxObserver?.disconnect(); // the texts it watched go with the card this one replaces
  const card = el("div", "card-body");
  const t = state.target;
  const d = state.details ?? {};
  const s = state.status ?? {};

  if (state.toolError) {
    card.append(el("p", "error", state.toolError));
    body.replaceWith(card);
    emptySlot(embedSlot);
    detailsSlot.replaceChildren();
    chatSlot.replaceChildren();
    chatFor = "";
    footEl = null;
    reportSize();
    return;
  }
  if (!t || (!state.details && !state.readError)) {
    card.append(el("p", "foot", "Loading…"));
    body.replaceWith(card);
    emptySlot(embedSlot);
    detailsSlot.replaceChildren();
    chatSlot.replaceChildren();
    footEl = null;
    reportSize();
    return;
  }

  // M11: Never show Approve when request details failed to load or are missing.
  if (state.readError || !state.details) {
    card.append(el("p", "error", state.readError || "Could not load this request."));
    const acts = el("div", "actions");
    const retry = el("button", "secondary", "Try again");
    retry.type = "button";
    retry.dataset.action = "retry";
    retry.addEventListener("click", () => {
      pollStarted = Date.now();
      void loadDetails().then(() => schedulePoll());
    });
    acts.append(retry);
    if (t.url) {
      const open = el("button", "primary", "Open in Intelligence");
      open.type = "button";
      open.dataset.action = "open";
      open.addEventListener("click", () => openLink(t.url));
      acts.append(open);
    }
    card.append(acts);
    body.replaceWith(card);
    emptySlot(embedSlot);
    detailsSlot.replaceChildren();
    chatSlot.replaceChildren();
    chatFor = "";
    footEl = null;
    reportSize();
    return;
  }

  const { sentence, facts, subject } = compactSummaryAndFacts(t, d, s);
  const pending = isPendingTarget();
  const op = str(d.operation) || str(state.args.operation);
  const botEffects = t.kind === "proposal" && op === "bot_update" ? parseBotEffects(d) : [];
  const groupMembers = t.kind === "proposal" && op === "bot_update" ? parseGroupMembers(d) : [];
  const isBotGroup = groupMembers.length > 1;

  if (!pending && !state.groupOutcomes) {
    const info = compactDecidedInfo(t, d, s);
    const line = el("div", "decided-line");
    line.append(el("span", "decided-dot " + info.tone));
    // M10: include what was decided AND when (local time, never truncated).
    const whatText = subject ? info.label + ": " + subject : info.label;
    line.append(el("span", "decided-text", whatText));
    if (info.at) line.append(el("span", "decided-at", info.at));
    const acts = el("div", "decided-actions");
    if (info.canUndo) {
      const btn = el("button", "secondary", "Undo");
      btn.type = "button";
      btn.dataset.action = "undo";
      btn.disabled = state.actionBusy;
      btn.addEventListener("click", () => runHostAction("intelligence/undo-proposal", t.id));
      acts.append(btn);
    }
    if (info.canRevoke) {
      if (state.confirmRevoke) {
        const box = el("span", "confirm-revoke");
        box.append(el("span", "", "Revoke?"));
        const yes = el("button", "danger", "Yes");
        yes.type = "button";
        yes.dataset.action = "revoke-confirm";
        yes.disabled = state.actionBusy;
        yes.addEventListener("click", () => runHostAction("intelligence/revoke-agent-token", t.id));
        const no = el("button", "secondary", "No");
        no.type = "button";
        no.dataset.action = "revoke-cancel";
        no.disabled = state.actionBusy;
        no.addEventListener("click", () => {
          state.confirmRevoke = false;
          render();
        });
        box.append(yes, no);
        acts.append(box);
      } else {
        const btn = el("button", "secondary", "Revoke");
        btn.type = "button";
        btn.dataset.action = "revoke";
        btn.disabled = state.actionBusy;
        btn.addEventListener("click", () => {
          state.confirmRevoke = true;
          render();
        });
        acts.append(btn);
      }
    }
    const runID = str(s.started_run_id);
    if (t.kind === "proposal" && UUID_RE.test(runID) && t.url) {
      const runURL = safeURL(new URL(t.url).origin + "/workflow-runs/" + runID);
      const btn = el("button", "link", "Open run");
      btn.type = "button";
      btn.dataset.action = "open-run";
      btn.addEventListener("click", () => openLink(runURL));
      acts.append(btn);
    }
    const detBtn = el("button", "link", state.detailsOpen ? "Hide" : "Details");
    detBtn.type = "button";
    detBtn.dataset.action = "toggle-details";
    detBtn.addEventListener("click", () => {
      state.detailsOpen = !state.detailsOpen;
      render();
    });
    acts.append(detBtn);
    line.append(acts);
    card.append(line);
    if (state.actionError) card.append(el("p", "error", state.actionError));
    if (state.readError) card.append(el("p", "error", state.readError));
    else if (state.refreshWarning) card.append(el("p", "error", state.refreshWarning));
    body.replaceWith(card);
    emptySlot(embedSlot);
    if (state.detailsOpen) detailsSlot.replaceChildren(buildCompactDetails(t, d, s));
    else detailsSlot.replaceChildren();
    chatSlot.replaceChildren();
    chatFor = "";
    footEl = null;
    reportSize();
    return;
  }

  if (state.deferred) {
    const line = el("div", "decided-line");
    line.append(el("span", "decided-dot muted"));
    line.append(el("span", "decided-text", ["Left for later", subject].filter(Boolean).join(" · ")));
    const acts = el("div", "decided-actions");
    const reopen = el("button", "secondary", "Review");
    reopen.type = "button";
    reopen.dataset.action = "reopen";
    reopen.addEventListener("click", () => {
      state.deferred = false;
      render();
    });
    acts.append(reopen);
    line.append(acts);
    card.append(line);
    body.replaceWith(card);
    emptySlot(embedSlot);
    detailsSlot.replaceChildren();
    chatSlot.replaceChildren();
    footEl = null;
    reportSize();
    return;
  }

  const summaryEl = el("p", "card-summary", sentence);
  if (t.kind === "proposal" && op === "bot_update") {
    const asker = truthfulProposalAsker(d);
    if (asker.runId && t.url) {
      const runLink = el("button", "link", "Open run");
      runLink.type = "button";
      runLink.style.marginLeft = "6px";
      runLink.addEventListener("click", () => openLink(safeURL(new URL(t.url).origin + "/workflow-runs/" + asker.runId)));
      summaryEl.append(runLink);
    }
  }
  card.append(summaryEl);
  if (!isBotGroup) {
    const adviceEl = buildAdviceEl(t, d, s);
    if (adviceEl) card.append(adviceEl);
  }
  let tooLargeDiff = false;
  if (t.kind === "proposal" && op === "bot_update" && botEffects.length > 0) {
    const box = el("div", "whole-box");
    box.dataset.whole = "";
    const whys = groupWhys(groupMembers);
    if (whys) {
      box.append(el("strong", "note", "Why, for each bot"), perBot(whys));
    } else if (str(d.reason)) {
      const why = el("p", "note");
      why.append(el("strong", "", "Why: "), document.createTextNode(str(d.reason)));
      box.append(why);
    }
    // What cannot be read here is not approved here, whether for one bot or for a group.
    tooLargeDiff = botEffects.some((e) => longChange(e)?.tooLarge);
    box.append(renderBotEffectsEl(botEffects));
    const said = botSummaries(groupMembers);
    const sum = said[0]?.text || str(d.summary) || str(state.args.summary);
    if (sum) {
      const fn = el("div", "filer-note");
      fn.append(el("strong", "", "Filer’s words"), said[0]?.bots ? perBot(said.map((w) => [w.bots, w.text])) : document.createTextNode(sum));
      box.append(fn);
    }
    if (isBotGroup) {
      const ul = el("ul", "group-bots");
      for (const m of groupMembers) {
        const li = el("li", "group-bot-row");
        const top = el("div", "group-bot-top");
        const outcome = state.groupOutcomes?.[m.proposalId];
        const ticked = !state.groupExcluded[m.proposalId];
        const lbl = el("label", "group-bot-label");
        const cb = document.createElement("input");
        cb.type = "checkbox";
        cb.checked = ticked;
        cb.disabled = state.actionBusy || outcome !== undefined || tooLargeDiff;
        cb.addEventListener("change", () => {
          if (cb.checked) delete state.groupExcluded[m.proposalId];
          else state.groupExcluded[m.proposalId] = true;
          render();
        });
        const av = el("span", "group-bot-avatar", m.botEmoji || (m.botName[0] ?? "?").toUpperCase());
        lbl.append(cb, av, document.createTextNode(m.botName));
        top.append(lbl);
        if (outcome) {
          const st = el("span", "group-bot-status " + (outcome.status === "approved" ? "ok" : outcome.status === "rejected" || outcome.status === "left_out" || outcome.status === "undone" ? "muted" : "bad"));
          st.textContent = outcome.status === "approved" ? "Applied"
            : outcome.status === "rejected" ? "Not now"
              : outcome.status === "left_out" ? "Left open"
                : outcome.status === "undone" ? "Undone"
                  : "Failed: " + (outcome.message || outcome.status);
          top.append(st);
          if (outcome.status === "approved") {
            const undo = el("button", "secondary", "Undo");
            undo.type = "button";
            undo.style.padding = "2px 8px";
            undo.style.fontSize = "11.5px";
            undo.disabled = state.actionBusy;
            undo.addEventListener("click", () => {
              state.actionBusy = true;
              render();
              request("intelligence/undo-proposal", { id: m.proposalId })
                .then(() => {
                  state.actionBusy = false;
                  if (state.groupOutcomes) state.groupOutcomes[m.proposalId] = { status: "undone" };
                  render();
                })
                .catch((e: unknown) => {
                  state.actionBusy = false;
                  state.actionError = e instanceof Error ? e.message : String(e);
                  render();
                });
            });
            top.append(undo);
          }
        } else if (!ticked) {
          top.append(el("span", "group-bot-status muted", "Stays open"));
        }
        li.append(top);
        if (m.adviceVerdict && m.adviceReason) {
          const ap = el("p", "card-advice v-" + m.adviceVerdict);
          const sp = (m.adviceBotName || "Primary bot") + (m.adviceAboutSelf ? ", about itself" : "");
          ap.append(el("strong", "", sp + ": " + adviceVerdictLabel(m.adviceVerdict) + "."), document.createTextNode(" " + m.adviceReason));
          li.append(ap);
        } else if (m.fromPrimaryBot) {
          li.append(el("p", "card-advice muted", "Own request — no separate advice."));
        }
        ul.append(li);
      }
      box.append(ul);
    }
    card.append(box);
  } else {
    const built = buildWholeBox(t, d, s, facts);
    tooLargeDiff = built.tooLarge;
    card.append(built.box);
  }
  for (const r of compactRisks(t, d, s)) {
    card.append(el("p", r.danger ? "risk-box danger" : "risk-box", r.text));
  }
  if (state.actionError) card.append(el("p", "error", state.actionError));
  if (state.refreshWarning) card.append(el("p", "error", state.refreshWarning));

  const top = embedSlot.offsetTop;
  const places = readPlaces(body);
  body.replaceWith(card);
  cueOverflow(card, places);
  if (embedSlot.childElementCount && embedSlot.offsetTop !== top) settle(embedSlot);

  // Buttons of the card's own, where no panel is framed.
  const actions = (kind: string, cls: string, ...buttons: HTMLElement[]): void => {
    syncEmbed(embedSlot, null, false);
    embedSlot.style.minHeight = "";
    const acts = el("div", cls);
    acts.append(...buttons);
    ownButtons(embedSlot, kind, ...(buttons.length ? [acts] : []));
  };
  if (state.groupOutcomes) {
    const again = el("button", "primary", "Review again");
    again.type = "button";
    again.dataset.action = "group-again";
    again.addEventListener("click", reviewGroupAgain);
    actions("again", "read-actions", ...(pending && !state.actionBusy ? [again] : []));
  } else if (tooLargeDiff) {
    // M9: what is too large to show here is not approved here, for one bot or a group.
    actions("open", "read-actions", ...openButton(t.url));
  } else if (isBotGroup) {
    const selCount = groupMembers.filter((m) => !state.groupExcluded[m.proposalId]).length;
    const noBtn = el("button", "secondary", "Not now");
    noBtn.type = "button";
    noBtn.dataset.action = "group-reject";
    noBtn.disabled = state.actionBusy || selCount === 0;
    noBtn.addEventListener("click", () => runGroupDecision("reject", groupMembers));
    const yesBtn = el("button", "primary", selCount > 0 ? `Approve (${selCount})` : "Approve");
    yesBtn.type = "button";
    yesBtn.dataset.action = "group-approve";
    yesBtn.disabled = state.actionBusy || selCount === 0;
    yesBtn.addEventListener("click", () => runGroupDecision("approve", groupMembers));
    actions("group", "group-actions", noBtn, yesBtn);
  } else {
    syncEmbed(embedSlot, t, true);
    if (!embedFor) {
      actions("open", "read-actions", ...openButton(t.url));
    } else if (embedState === "unavailable") {
      // The panel's place stays as high as it was, so what is under it does not move.
      ownButtons(embedSlot, "failed", panelMissing(t.url));
    }
  }

  detailsSlot.replaceChildren(buildCompactDetails(t, d, s));
  chatSlot.replaceChildren();
  chatFor = "";
  footEl = null;
  reportSize();
}

// render draws the card. The card body is redrawn only when what it shows changed (a poll that
// read the same status just updates the time), and the chat box is kept, so neither a half-typed
// message nor focus is lost.
function render(): void {
  const app = document.getElementById("app");
  if (!app) return;
  // M3: omit state.polling and transient embedState in compactMode so unchanged polls never redraw or reset scrollTop.
  const sig = JSON.stringify([compactMode, state.args, state.toolError, state.target, state.details, state.prefill, state.status, state.readError, state.refreshWarning, state.actionError, state.actionBusy, state.deferred, state.detailsOpen, state.confirmRevoke, state.changedWhileOpen, compactMode ? false : state.polling, state.unfamiliar, compactMode && embedState === "unavailable", state.groupExcluded, state.groupOutcomes]);
  if (sig === lastRender) {
    if (footEl) footEl.textContent = footText();
    return;
  }
  lastRender = sig;
  let shell = app.querySelector("article.card");
  let body = app.querySelector(".card-body");
  let embedSlot = app.querySelector<HTMLElement>(".embed-slot");
  let detailsSlot = app.querySelector(".details-slot");
  let chatSlot = app.querySelector(".chat-slot");
  if (!shell || !body || !embedSlot || !detailsSlot || !chatSlot) {
    shell = el("article", "card");
    body = el("div", "card-body");
    embedSlot = el("div", "embed-slot");
    detailsSlot = el("div", "details-slot");
    chatSlot = el("div", "chat-slot");
    shell.append(body, embedSlot, detailsSlot, chatSlot);
    app.replaceChildren(shell);
  }
  if (compactMode) {
    renderCompact(shell, body, embedSlot, detailsSlot, chatSlot);
    return;
  }
  shell.classList.remove("compact");
  detailsSlot.replaceChildren();
  const card = el("div", "card-body");
  const t = state.target;
  const d = state.details ?? {};
  const args = state.args;

  if (state.toolError) {
    const head = el("header", "head");
    head.append(el("span", "kind", "Intelligence"), pill("Not queued", "bad"));
    card.append(head, el("p", "error", state.toolError));
    body.replaceWith(card);
    syncEmbed(embedSlot, null);
    chatSlot.replaceChildren();
    chatFor = "";
    footEl = null;
    reportSize();
    return;
  }

  const op = str(d.operation) || str(args.operation);
  const kind = t?.kind === "signoff" ? ({ ordinary: "Sign-off", required: "Required sign-off", parked: "Sign-off · parked run" }[signoffKind(d)] ?? "Sign-off") : t?.kind === "ask" ? "Question from a run" : t?.kind === "schedule" ? "Workflow schedule" : t?.kind === "agent_token" ? "Agent token request" : OPERATION[op] ?? (t ? "Proposal" : "Intelligence review");
  const head = el("header", "head");
  const [label, tone] = statusLabel();
  head.append(el("span", "kind", kind), pill(t ? label : "Waiting for the result", t ? tone : "muted"));
  card.append(head);

  const title = t?.kind === "schedule" ? str(d.name) : t?.kind === "agent_token" ? (state.details ? "An agent asks for an approval token" : "") : str(d.workflow_name) || str(d.title);
  if (title) card.append(el("h1", "title", title));

  const meta = el("div", "meta");
  let note = "";
  if (t?.kind === "signoff") {
    field(meta, "Task", str(d.workflow_name) ? str(d.title) : "");
    field(meta, "Step", str(d.step_title));
    field(meta, "Host", str(d.host));
    field(meta, "Repo", str(d.repo));
  } else if (t?.kind === "ask") {
    field(meta, "Task", str(d.workflow_name) ? str(d.title) : "");
    field(meta, "Step", str(d.step_title));
    field(meta, "Host", str(d.host));
    field(meta, "Repo", str(d.requested_repo));
  } else if (t?.kind === "agent_token") {
    const agent = str(d.requested_agent_id);
    if (str(d.bot_id)) {
      field(meta, "Asked by", "bot " + (str(d.bot_name) || "(archived)") + " (" + (str(d.bot_slug) || str(d.bot_id)) + "), for its agent session: only its own turns use it, from approval");
    } else {
      field(meta, "Asked by", str(d.requested_host) ? (agent ? "agent " + agent + " on " : "") + "host " + str(d.requested_host) : "");
    }
    if (str(d.requested_scope)) {
      field(meta, "Scope", agentTokenScopeText(str(d.requested_scope), str(d.requested_scope_value), str(d.requested_workflow_name) || str(d.requested_run_title)));
    }
    field(meta, "May", strings(d.requested_actions).join(", "));
    const ttl = ttlText(Number(d.requested_ttl_seconds));
    field(meta, "For", ttl ? ttl + " from approval" : "");
    if (str(d.effective_status) === "pending") field(meta, "Request ends", when(d.request_expires_at));
  } else if (t?.kind === "schedule") {
    field(meta, "Workflow", str(d.workflow_name));
    const when = cadenceText(d);
    field(meta, "When", when && str(d.timezone) ? when + " (" + str(d.timezone) + ")" : when);
    if (state.details) field(meta, "Runs on", schedulePlace(d));
    field(meta, "Repo", str(d.repo));
    if (modelAsked(d)) field(meta, "Model", modelText(d.model_now, d.group_names) + " → " + modelAsked(d));
    const limits = [str(d.max_runs) ? "at most " + str(d.max_runs) + " runs" : "", str(d.expires_at) ? "until " + new Date(str(d.expires_at)).toLocaleString() : ""];
    field(meta, "Limit", limits.filter(Boolean).join(" · "));
    if (d.runs_may_end === true) field(meta, "Ending", "its V2 runs may end it");
    const by = str(d.updated_by) && str(d.updated_by) !== str(d.created_by) ? str(d.created_by) + " · changed by " + str(d.updated_by) : str(d.created_by);
    field(meta, "From", by);
  } else {
    if (op === "bot_update") {
      const asker = truthfulProposalAsker(d);
      const whoText = asker.unknown
        ? `Did not say who it is${asker.host ? " · " + asker.host : ""}${asker.at ? " · " + asker.at : ""}`
        : asker.claimed ? `${asker.label} (claimed — not verified)` : asker.label;
      field(meta, "Asked by", whoText);
      if (str(d.reason)) field(meta, "Why", str(d.reason));
      const members = parseGroupMembers(d);
      field(meta, "Bot", str(d.bot_name) || str(d.bot_slug) || str(args.botSlug) || str(args.botId));
      const others = members.filter((m) => m.proposalId !== t?.id);
      if (others.length) {
        note = `The same change waits for ${others.length} more ${others.length === 1 ? "bot" : "bots"} (${others.map((m) => m.botName).join(", ")}). ` +
          `This card decides ${str(d.bot_name) || str(d.bot_slug) || "this bot"} only: open it in Intelligence to decide them together.`;
      }
    } else if (op === "channel_post") {
      const p = channelPost(d);
      field(meta, "Channel", p?.channel ?? "");
      field(meta, p?.reply ? "Reply in" : "New topic", p?.topic ?? "");
      field(meta, "Asked by", str(d.asker_name));
    } else if (op.startsWith("bot_")) {
      field(meta, "Bot", str(d.bot_slug) || str(args.botSlug) || str(args.botId));
    }
    field(meta, "Host", str(d.host) || str(args.host) || str(d.workflow_host));
    field(meta, "Repo", str(d.repo) || str(args.repo));
  }
  if (t) field(meta, t.kind === "ask" || t.kind === "signoff" ? "Run" : t.kind === "schedule" ? "Schedule" : t.kind === "agent_token" ? "Request" : "Proposal", t.id.slice(0, 8));
  if (meta.childElementCount) card.append(meta);
  if (note && isPendingTarget()) {
    const p = el("p", "note", note);
    p.dataset.oneBot = "";
    card.append(p);
  }

  const s = state.status ?? {};
  if (t && isPendingTarget()) {
    const adviceEl = buildAdviceEl(t, d, s);
    if (adviceEl) card.append(adviceEl);
  }
  if (t?.kind === "signoff") {
    const waits = !!state.status && signoffWaits(t, state.status);
    block(card, waits ? "The run asks" : "The run asked", str(s.ask_text) || str(d.ask_text), "prose");
    let review: Json | undefined = s.review ?? d.review;
    if (typeof review === "string") {
      try {
        review = JSON.parse(review) as Json;
      } catch {
        review = null;
      }
    }
    if (isObj(review)) {
      block(card, "Why it needs you", strings(review.reasons).join("\n"), "prose");
      if (Number(review.files) > 0) field(card, "Changed", review.files + " file" + (Number(review.files) === 1 ? "" : "s") + " (listed in the panel and in Intelligence)");
    }
    if (signoffKind(d) !== "ordinary") field(card, "Approval", "Only Approve sign-off moves the run past this step; a reply never does");
    const n = waits ? secretsPending(s) : 0;
    if (n) {
      card.append(el("p", "note", "It also asks for " + (n === 1 ? "a secret" : n + " secrets") + ": give " + (n === 1 ? "it" : "them") +
        (t.embedUrl ? " in Intelligence's panel below, never in the chat." : " on its page in Intelligence, never in the chat.")));
    }
  } else if (t?.kind === "ask") {
    const waits = str(s.status) === "waiting" || str(s.status) === "parked_signoff";
    block(card, waits ? "The run asks" : "The run asked", str(s.note) || str(d.note), "prose");
  } else if (t?.kind === "agent_token") {
    block(card, "Why", str(d.reason), "prose");
    block(card, "What it may do", agentTokenActionsText(strings(d.requested_actions)), "prose");
    agentTokenGrantFields(card, d, str(d.requested_scope), strings(d.requested_actions), strings(d.requested_launch_repos), false);
    if (strings(d.requested_actions).some((a) => a === "launch" || a === "create")) {
      field(card, "Launch, create", "Asked for: approving as asked grants them; uncheck them to leave them out");
    }
    if (str(d.status) === "approved") {
      const granted = el("section", "prefill");
      const gh = el("div", "prefill-head");
      gh.append(el("span", "label", "Granted"));
      granted.append(gh);
      field(granted, "Scope", agentTokenScopeText(str(d.scope), str(d.scope_value), str(d.workflow_name) || str(d.run_title)));
      field(granted, "May", strings(d.actions).join(", "));
      agentTokenGrantFields(granted, d, str(d.scope), strings(d.actions), strings(d.launch_repos), true);
      field(granted, "For", ttlText(Number(d.ttl_seconds)));
      field(granted, "Until", when(d.expires_at));
      field(granted, "Claimed", str(d.claimed_at) ? when(d.claimed_at) : "not yet");
      field(granted, "Revoked", str(d.revoked_at) ? when(d.revoked_at) + (str(d.revoke_reason) ? ": " + str(d.revoke_reason) : "") : "");
      field(granted, "Used", str(d.use_count) && str(d.use_count) !== "0" ? str(d.use_count) + " times" : "");
      card.append(granted);
    }
    if (str(d.decided_at)) {
      const via = str(d.decided_via) === "mcp_card" ? " in a chat" : str(d.decided_via) === "browser" ? " in Intelligence" : "";
      field(card, "Decided", when(d.decided_at) + " by " + str(d.decided_by) + via);
    }
    block(card, str(d.status) === "denied" ? "Denied because" : "Note", str(d.decision_note), "prose");
    if (state.unfamiliar.length) {
      card.append(el("p", "error", "This request has permissions this card cannot show (" + state.unfamiliar.join(", ") + "), so it offers no decision here. Review it all in Intelligence."));
    }
  } else if (t?.kind === "schedule") {
    block(card, "Input each run gets", str(d.input));
    if (str(s.status) === "ended" && str(s.end_reason)) block(card, "Ended because", str(s.end_reason), "prose");
  } else {
    const effects = op === "bot_update" ? parseBotEffects(d) : [];
    if (effects.length > 0) {
      card.append(renderBotEffectsEl(effects));
      block(card, "Filer’s words", str(d.summary) || str(args.summary), "prose");
    } else {
      block(card, "Summary", str(d.summary) || str(args.summary), "prose");
    }
    if (op === "run") block(card, "Task brief", str(d.input) || str(args.input));
    if (op === "update" && d.before_doc && d.proposed_doc) {
      block(card, "Change", lineDiff(pretty(d.before_doc), pretty(d.proposed_doc)), "diff");
    } else if (op === "bot_update" && effects.length === 0 && d.before_doc && d.proposed_doc) {
      block(card, "Change", lineDiff(pretty(d.before_doc), pretty(d.proposed_doc)), "diff");
    } else if (op === "create") {
      block(card, "New workflow", pretty(d.proposed_doc));
    } else if (op === "bot_create") {
      block(card, "New bot", pretty(d.proposed_doc));
    } else if (op === "bot_delete" && d.before_doc) {
      block(card, "Bot to archive", pretty(d.before_doc));
    } else if (op === "bot_unarchive") {
      for (const [k, v] of comebackFacts(d)) block(card, k, v, "prose");
    } else if (op === "channel_post") {
      const p = channelPost(d);
      if (p) {
        block(card, "Message", p.text, "prose");
        block(card, "On approval", ["Posted in your name.", ...p.effects].join("\n"), "prose");
        block(card, "Points at", p.refs.join("\n"), "prose");
      }
    }
  }
  if (str(s.reject_reason)) block(card, "Rejected because", str(s.reject_reason), "prose");
  if (str(s.error)) block(card, "Error", str(s.error));

  renderPrefill(card);

  if (state.readError) card.append(el("p", "error", state.readError));
  else if (state.refreshWarning) card.append(el("p", "error", state.refreshWarning));

  const actions = el("div", "actions");
  const open = el("button", "primary", t?.kind === "ask" || t?.kind === "signoff" ? "Open in Intelligence to answer" : "Open in Intelligence");
  open.type = "button";
  open.dataset.action = "open";
  open.disabled = !t?.url;
  open.addEventListener("click", () => openLink(t?.url ?? ""));
  actions.append(open);
  const runID = str(s.started_run_id);
  if (t?.kind === "proposal" && UUID_RE.test(runID) && t.url) {
    const runURL = safeURL(new URL(t.url).origin + "/workflow-runs/" + runID);
    const runBtn = el("button", "secondary", "Open run");
    runBtn.type = "button";
    runBtn.dataset.action = "open-run";
    runBtn.addEventListener("click", () => openLink(runURL));
    actions.append(runBtn);
  }
  if (t) {
    const refresh = el("button", "secondary", "Refresh");
    refresh.type = "button";
    refresh.dataset.action = "refresh";
    refresh.addEventListener("click", () => {
      pollStarted = Date.now();
      void refreshStatus().then(() => schedulePoll());
    });
    actions.append(refresh);
  }
  card.append(actions);

  footEl = el("p", "foot", footText());
  card.append(footEl);

  body.replaceWith(card);
  syncEmbed(embedSlot, t);
  const chatKey = t ? t.kind + ":" + t.id : "";
  if (chatKey !== chatFor) {
    chatFor = chatKey;
    chatSlot.replaceChildren(...(t ? [chatBox(t)] : []));
  }
  reportSize();
}

function renderPrefill(card: HTMLElement): void {
  const p = state.prefill;
  const args = state.args;
  const own = state.target?.prefillId ?? "";
  if (!state.target || (!own && !p)) return;
  const d = state.details ?? {};
  const s = state.status ?? {};
  const hasPrimaryAdvice = Boolean(("advice_verdict" in s ? str(s.advice_verdict) : str(d.advice_verdict)) && ("advice_reason" in s ? str(s.advice_reason) : str(d.advice_reason)));
  const fromArgs = (k: string): string => (own ? str(args[k]) : "");
  const sum = str(p?.summary) || fromArgs("summary");
  const host = str(p?.host) || fromArgs("host");
  const repo = str(p?.repo) || fromArgs("repo");
  const inp = str(p?.input) || fromArgs("input");
  const hasProposalEdits = state.target.kind === "proposal" && Boolean(sum || host || repo || inp);
  // While primary-bot advice is active on a proposal, never show a second opinion from an MCP prefill;
  // keep any suggested edits visible without the prefill's recommendation/note.
  if (hasPrimaryAdvice && state.target.kind === "proposal" && !hasProposalEdits) return;
  const rec = hasPrimaryAdvice && state.target.kind === "proposal" ? "" : (str(p?.recommendation) || (own ? str(args.recommend) : ""));
  const box = el("section", "prefill");
  const head = el("div", "prefill-head");
  head.append(el("span", "label", hasPrimaryAdvice && state.target.kind === "proposal" ? "Suggested edits" : "Suggestion for you"));
  if (rec) head.append(pill("Recommends " + rec.replace("_", " "), rec === "deny" ? "bad" : rec === "approve" ? "ok" : "info"));
  if (p && p.active === false) head.append(pill(str(p.status) === "dismissed" ? "Dismissed" : "No longer waiting", "muted"));
  box.append(head);
  const note = hasPrimaryAdvice && state.target.kind === "proposal" ? "" : (str(p?.note) || fromArgs("note"));
  if (note) box.append(el("p", "note", note));
  if (state.target.kind === "ask") {
    block(box, "Drafted reply", str(p?.reply_text) || inp);
  } else {
    field(box, "Summary", sum);
    field(box, "Host", host);
    field(box, "Repo", repo);
    block(box, "Suggested brief", inp);
  }
  card.append(box);
}

// chatBox lets the human send a message about this proposal or ask into the chat (ui/message),
// for the agent to act on; it never reaches Intelligence directly.
function chatBox(t: Target): HTMLElement {
  const box = el("div", "chat");
  const input = el("textarea", "chat-input");
  input.rows = 1;
  input.placeholder = t.kind === "signoff" ? "Ask the agent about this change…" : t.kind === "ask" ? "Ask the agent to change the draft…" : t.kind === "schedule" ? "Ask the agent to change this schedule…" : t.kind === "agent_token" ? "Ask the agent about this request…" : "Ask the agent to revise this…";
  input.setAttribute("aria-label", "Message the agent");
  const send = el("button", "secondary", "Send to chat");
  send.type = "button";
  send.dataset.action = "message";
  send.addEventListener("click", () => {
    const text = input.value.trim();
    if (!text) return;
    const about = t.kind === "signoff" ? "Intelligence run " + t.id + " (its sign-off)" : t.kind === "ask" ? "Intelligence run " + t.id + " (its waiting ask)" : t.kind === "schedule" ? "Intelligence workflow schedule " + t.id : t.kind === "agent_token" ? "Intelligence agent token request " + t.id : "Intelligence proposal " + t.id;
    request("ui/message", { role: "user", content: [{ type: "text", text: text + "\n\n(About " + about + ".)" }] })
      .then(() => {
        note.textContent = "Sent to the chat.";
        input.value = "";
      })
      .catch((e: unknown) => {
        note.textContent = "The host did not send it: " + (e instanceof Error ? e.message : String(e));
      })
      .finally(() => reportSize());
  });
  const note = el("span", "chat-note");
  note.setAttribute("role", "status");
  box.append(input, send, note);
  return box;
}

function openLink(url: string): void {
  if (!url) return;
  request("ui/open-link", { url }).catch((e: unknown) => {
    state.readError = "The host did not open the link (" + (e instanceof Error ? e.message : String(e)) + "): " + url;
    render();
  });
}

function pill(text: string, tone: Tone): HTMLElement {
  const p = el("span", "pill " + tone, text);
  p.dataset.tone = tone;
  return p;
}

function reportSize(): void {
  if (!initialized) return;
  // In a bot's chat the card keeps the place it was given until it has read what it shows.
  if (compactMode && !state.toolError && !state.readError && !state.details) return;
  const height = Math.ceil(document.documentElement.getBoundingClientRect().height);
  if (height === lastHeight) return;
  lastHeight = height;
  notify("ui/notifications/size-changed", { height });
}

if (typeof ResizeObserver !== "undefined") {
  new ResizeObserver(() => reportSize()).observe(document.documentElement);
}

render();
request("ui/initialize", {
  protocolVersion: APP_PROTOCOL,
  appInfo: { name: "intelligence-review", version: "1" },
  appCapabilities: { availableDisplayModes: ["inline"] },
})
  .catch(() => null)
  .then((res) => {
    initialized = true;
    compactMode = isObj(res) && isObj(res.hostInfo) && str(res.hostInfo.name) === "intelligence-bot-chat";
    notify("ui/notifications/initialized", {});
    if (isObj(res) && isObj(res.hostContext)) applyHostContext(res.hostContext);
    if (compactMode) render();
    reportSize();
  });
