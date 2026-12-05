// Fleet: every run and worker a Grimm session tracks, grouped by state, as the phone's Fleet tab
// shows them. This module is the model: pure functions from the rows the stream sends
// (grimm_session_status, grimm_worker_status, grimm_session_workflow_items) to Fleet rows, and the
// per-row timeline that thread update lines and notices are filed into instead of the chat.

import { PROVIDER, shortModelName } from "./dom";
import { describeTool } from "./tools";
import { treeLine } from "./tree";
import type {
  GrimmQuotaCandidate,
  GrimmSession,
  GrimmThreadItem,
  GrimmUpdateSubject,
  GrimmWorker,
  GrimmWorkflowItem,
} from "./types";

export type FleetGroupId = "needs" | "failed" | "landing" | "running" | "queued" | "idle" | "done";

export const FLEET_GROUPS: readonly { id: FleetGroupId; label: string }[] = [
  { id: "needs", label: "Needs you" },
  { id: "failed", label: "Failed or stalled" },
  { id: "landing", label: "Landing" },
  { id: "running", label: "Running" },
  { id: "queued", label: "Queued" },
  { id: "idle", label: "Idle" },
  { id: "done", label: "Done today" },
];

export interface FleetEvent {
  id: string;
  at: string;
  text: string;
  level: string;
}

export interface FleetRow {
  key: string;
  kind: "run" | "worker" | "manager";
  group: FleetGroupId;
  title: string;
  sub: string;
  stage: string;
  host: string;
  since: string;
  sinceLabel: string;
  status: string;
  statusCls: string;
  waitsOn: string;
  href: string;
  worker: string;
  events: FleetEvent[];
  depth?: number; // a sub-worker's level under the top of its tree (1: a child), shown indented
}

export interface FleetInput {
  session: GrimmSession;
  workers: readonly GrimmWorker[];
  runs: readonly GrimmWorkflowItem[];
  events?: FleetTimeline;
  now?: Date;
}

export function fleetFirstLine(s: string | undefined | null, max = 140): string {
  const t = String(s || "").trim();
  if (!t) return "";
  const line = t.split("\n").map((x) => x.trim()).find(Boolean) || "";
  return line.length > max ? line.slice(0, max) + "…" : line;
}

// fleetSameDay: whether iso falls on now's local calendar day.
export function fleetSameDay(iso: string | undefined | null, now: Date): boolean {
  if (!iso) return false;
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return false;
  return d.getFullYear() === now.getFullYear() && d.getMonth() === now.getMonth() && d.getDate() === now.getDate();
}

export function fleetRunKey(r: GrimmWorkflowItem): string {
  return "r:" + (r.run_id || r.proposal_id || r.item_key || "");
}

export function fleetWorkerKey(name: string): string {
  return "w:" + name;
}

export const FLEET_MANAGER_KEY = "grimm";

// workerActivity: one line for what a running worker is doing now, from its newest transcript entry.
export function workerActivity(w: GrimmWorker): string {
  const a = w.activity;
  if (!a || typeof a !== "object") return "";
  if (a.type === "tool_call") return describeTool(a).label;
  if (a.type === "reasoning") return "Thinking…";
  if (a.type === "assistant_message") return String(a.text || "").replace(/\s+/g, " ").slice(0, 200);
  return "";
}

function fleetAskLabel(r: GrimmWorkflowItem): string {
  const ak = r.ask_kind || (r.require_human_signoff || r.step_kind === "signoff" ? "signoff" : "");
  if (ak === "signoff") return "Your sign-off";
  if (ak === "secret") return "A secret from you";
  return "Your answer";
}

function fleetIsLanding(r: GrimmWorkflowItem): boolean {
  return r.step_id === "land" || /\bland(ing)?\b/i.test(r.step_title || "");
}

// fleetRunRow places a linked workflow run (or a proposal not yet started) in its group; a run the
// session untracked, or one that ended before today, is not shown.
export function fleetRunRow(r: GrimmWorkflowItem, now: Date): FleetRow | null {
  if (r.link_status === "released") return null;
  const key = fleetRunKey(r);
  if (key === "r:") return null;
  const title = (r.run_title || r.summary || fleetFirstLine(r.input) || r.workflow_name || "Workflow").trim();
  const count = r.step_count ?? 0;
  const step = r.run_step ?? -1;
  const stage = r.run_id && count > 0 && step >= 0
    ? `${Math.min(step + 1, count)} of ${count}${r.step_title || r.step_id ? " · " + (r.step_title || r.step_id) : ""}`
    : "";
  const row: FleetRow = {
    key, kind: "run", group: "running", title, sub: r.workflow_name || "Workflow", stage, host: r.host || "",
    since: r.run_created_at || r.created_at || "", sinceLabel: "", status: "", statusCls: "", waitsOn: "",
    href: r.run_id ? `/workflow-runs/${r.run_id}` : (r.proposal_id ? `/workflow-proposals/${r.proposal_id}` : ""),
    worker: "", events: [],
  };
  const set = (group: FleetGroupId, status: string, cls: string, waitsOn: string): FleetRow => {
    row.group = group; row.status = status; row.statusCls = cls; row.waitsOn = waitsOn;
    return row;
  };
  if (r.mode === "steer" && r.link_status === "pending") return set("needs", "Steer request", "waiting", "Your approval to steer it");
  if (r.run_id) {
    switch (r.run_status) {
      case "waiting":
      case "parked_signoff": // a V2 run parked for Zach's sign-off
        return set("needs", "Waiting on you", "waiting", fleetFirstLine(r.waiting_on || r.run_note) || fleetAskLabel(r));
      case "failed":
        row.since = r.run_finished_at || row.since; row.sinceLabel = "ended";
        return set("failed", "Failed", "error", fleetFirstLine(r.run_error) || "Look at the run");
      case "stalled":
        return set("failed", "Stalled", "warn", fleetFirstLine(r.run_error || r.waiting_on) || "No progress");
      case "dependency_blocked":
        return set("failed", "Blocked on dep", "error", fleetDeps(r) || "A dependency failed");
      case "queued":
        return set("queued", "Queued", "queued", fleetFirstLine(r.queue_reason) || "A free slot on the host");
      case "waiting_dependency":
        return set("queued", "Waiting on dep", "queued", fleetDeps(r) || "Another run");
      case "succeeded":
      case "canceled":
        if (!fleetSameDay(r.run_finished_at || r.run_updated_at, now)) return null;
        row.since = r.run_finished_at || r.run_updated_at || row.since; row.sinceLabel = "ended";
        return set("done", r.run_status === "succeeded" ? "Succeeded" : "Canceled", r.run_status === "succeeded" ? "done" : "muted",
          fleetFirstLine(r.done_summary) || "");
      default: {
        const waits = r.sent_back ? `Sent back: ${fleetFirstLine(r.last_back_reason) || "an earlier step"}` : fleetFirstLine(r.waiting_on);
        if (fleetIsLanding(r)) return set("landing", "Landing", "running", waits);
        const label = r.run_status === "starting" ? "Starting" : r.run_status === "finding_project" ? "Finding project" : r.sent_back ? "Sent back" : "Running";
        return set("running", label, r.sent_back ? "warn" : "running", waits);
      }
    }
  }
  switch (r.proposal_status) {
    case "pending":
      return set("needs", "Proposal", "pending", "Your approval to start");
    case "applied":
      return set("queued", "Approved", "queued", "The run to start");
    case "stale":
      return set("failed", "Stale", "warn", "The workflow changed since the proposal");
    default:
      if (!fleetSameDay(r.decided_at || r.created_at, now)) return null;
      row.since = r.decided_at || row.since; row.sinceLabel = "ended";
      return set("done", r.proposal_status === "rejected" ? "Denied" : r.proposal_status === "withdrawn" ? "Withdrawn" : "Expired", "muted",
        fleetFirstLine(r.reject_reason || r.withdraw_reason));
  }
}

function fleetDeps(r: GrimmWorkflowItem): string {
  const deps = Array.isArray(r.dependencies) ? r.dependencies : [];
  return deps.map((d) => d.title || String(d.id || "").slice(0, 8)).filter(Boolean).join(", ");
}

// fleetTreeStage is a worker's place in its tree: the parent it is under, then its hire budget and
// its sub-workers' rollup when it leads a tree.
function fleetTreeStage(w: GrimmWorker, all: readonly GrimmWorker[]): string {
  const tree = treeLine(w, all);
  if (w.status === "archived" || !w.parent) return tree;
  return tree ? `under ${w.parent} · ${tree}` : `under ${w.parent}`;
}

// fleetWorkerRow places a worker in its group; an archived worker shows only on the day it was archived.
export function fleetWorkerRow(w: GrimmWorker, now: Date, all: readonly GrimmWorker[] = []): FleetRow | null {
  const model = shortModelName(w.model, "");
  const row: FleetRow = {
    key: fleetWorkerKey(w.name), kind: "worker", group: "running", title: w.name,
    sub: `${w.role || "worker"} · ${PROVIDER[w.provider] || w.provider}${model ? " " + model : ""}`,
    stage: fleetTreeStage(w, all), host: w.host || "",
    since: w.turn_at || w.created_at || "", sinceLabel: "", status: w.status, statusCls: "running", waitsOn: "",
    href: "", worker: w.name, events: [],
  };
  if (w.status === "archived") {
    if (!fleetSameDay(w.archived_at, now)) return null;
    row.group = "done"; row.status = "Archived"; row.statusCls = "muted";
    row.since = w.archived_at || row.since; row.sinceLabel = "ended";
    row.waitsOn = fleetFirstLine(w.archive_reason);
    return row;
  }
  if (w.requires_attention) {
    row.group = "needs"; row.status = "Needs you"; row.statusCls = "waiting";
    row.waitsOn = fleetFirstLine(w.attention_reason) || "A permission or answer";
    return row;
  }
  switch (w.status) {
    case "failed":
      row.group = "failed"; row.status = "Failed"; row.statusCls = "error";
      row.waitsOn = fleetFirstLine(w.last_response) || "A new task or archiving";
      break;
    case "starting":
      row.group = "running"; row.status = "Starting"; row.statusCls = "running";
      row.since = w.created_at || row.since;
      row.waitsOn = "Its agent to start";
      break;
    case "running":
      row.group = "running"; row.status = "Running"; row.statusCls = "running";
      row.waitsOn = workerActivity(w);
      break;
    default:
      row.group = "idle"; row.status = "Idle"; row.statusCls = "muted";
      row.since = w.finished_at || w.turn_at || w.created_at || "";
      row.waitsOn = `A message from ${w.parent || "Grimm"}`;
  }
  return row;
}

// fleetManagerRow is Grimm itself: the home of update lines about neither a worker nor a run.
export function fleetManagerRow(s: GrimmSession, now: Date): FleetRow | null {
  if (!s.id) return null;
  const model = shortModelName(s.manager_model || "claude-opus-5-5", s.manager_thinking);
  const row: FleetRow = {
    key: FLEET_MANAGER_KEY, kind: "manager", group: "idle", title: "Grimm", sub: `manager · ${model}`, stage: "",
    host: s.host || "", since: s.manager_turn_at || "", sinceLabel: "", status: "Idle", statusCls: "muted",
    waitsOn: "Your next message", href: "", worker: "", events: [],
  };
  const st = s.manager_state || "offline";
  if (s.status === "archived") {
    row.group = fleetSameDay(s.manager_turn_at, now) ? "done" : "idle";
    row.status = "Ended"; row.waitsOn = "";
  } else if (s.workspace_error || (st === "offline" && s.manager_error)) {
    row.group = "failed"; row.status = "Error"; row.statusCls = "error";
    row.waitsOn = fleetFirstLine(s.workspace_error || s.manager_error);
  } else if (st === "working" || st === "starting") {
    row.group = "running"; row.status = st === "starting" ? "Starting" : "Working"; row.statusCls = "running";
    row.waitsOn = s.pending_updates ? `${s.pending_updates} update${s.pending_updates === 1 ? "" : "s"} queued` : "";
  }
  if (s.host_online === false) row.waitsOn = `${s.host || "Its host"} to come back online`;
  return row;
}

function fleetSinceMs(row: FleetRow): number {
  const ms = row.since ? Date.parse(row.since) : 0;
  return Number.isFinite(ms) ? ms : 0;
}

const KIND_ORDER: Record<FleetRow["kind"], number> = { manager: 0, run: 1, worker: 2 };

const GROUP_ORDER = new Map(FLEET_GROUPS.map((g, i) => [g.id, i]));

// buildFleet returns every row, grouped in FLEET_GROUPS order; within a group the manager comes
// first, then runs, then workers, each newest first. A live worker's live sub-workers follow it,
// oldest first and indented by depth, at any depth: the whole tree sits in the group of its most
// urgent member (so a sub-worker that needs you takes its tree to Needs you), and each row keeps
// its own status. Archived workers stay flat in Done today.
export function buildFleet(input: FleetInput): { id: FleetGroupId; label: string; rows: FleetRow[] }[] {
  const now = input.now || new Date();
  const rows: FleetRow[] = [];
  const mgr = fleetManagerRow(input.session, now);
  if (mgr) rows.push(mgr);
  for (const r of input.runs) {
    const row = fleetRunRow(r, now);
    if (row) rows.push(row);
  }
  const live = new Map<string, { w: GrimmWorker; row: FleetRow }>();
  for (const w of input.workers) {
    const row = fleetWorkerRow(w, now, input.workers);
    if (!row) continue;
    rows.push(row);
    if (w.status !== "archived") live.set(w.name, { w, row });
  }
  if (input.events) for (const row of rows) row.events = input.events.get(row.key);

  // the live tree: children by parent, oldest first; a row is nested when its parent has a live row
  const kids = new Map<string, FleetRow[]>();
  const nested = new Set<FleetRow>();
  for (const { w, row } of live.values()) {
    if (!w.parent || w.parent === w.name || !live.has(w.parent)) continue;
    nested.add(row);
    const arr = kids.get(w.parent) || [];
    arr.push(row);
    kids.set(w.parent, arr);
  }
  const created = (r: FleetRow): number => {
    const t = Date.parse(live.get(r.worker)?.w.created_at || "");
    return Number.isNaN(t) ? 0 : t;
  };
  for (const arr of kids.values()) arr.sort((a, b) => (created(a) - created(b)) || (a.key < b.key ? -1 : a.key > b.key ? 1 : 0));
  const below = (row: FleetRow, depth: number, seen: Set<string>): FleetRow[] => {
    const out: FleetRow[] = [];
    for (const k of kids.get(row.worker) || []) {
      if (seen.has(k.worker) || depth > 16) continue;
      seen.add(k.worker);
      k.depth = depth;
      out.push(k, ...below(k, depth + 1, seen));
    }
    return out;
  };
  const trees = new Map<FleetRow, FleetRow[]>();
  for (const row of rows) {
    if (nested.has(row) || row.kind !== "worker" || !kids.has(row.worker)) continue;
    const sub = below(row, 1, new Set([row.worker]));
    let group = row.group;
    for (const k of sub) if ((GROUP_ORDER.get(k.group) ?? 99) < (GROUP_ORDER.get(group) ?? 99)) group = k.group;
    row.group = group;
    for (const k of sub) k.group = group;
    trees.set(row, sub);
  }
  return FLEET_GROUPS.map((g) => ({
    ...g,
    rows: rows.filter((r) => r.group === g.id && !nested.has(r)).sort((a, b) =>
      (KIND_ORDER[a.kind] - KIND_ORDER[b.kind]) || (fleetSinceMs(b) - fleetSinceMs(a)) || (a.key < b.key ? -1 : a.key > b.key ? 1 : 0))
      .flatMap((r) => [r, ...(trees.get(r) || [])]),
  })).filter((g) => g.rows.length > 0);
}

// fleetRowSig changes whenever a row's rendering would (elapsed time ticks in place, not here).
export function fleetRowSig(row: FleetRow): string {
  return JSON.stringify([row.group, row.depth ?? 0, row.title, row.sub, row.stage, row.host, row.since, row.sinceLabel, row.status, row.statusCls,
    row.waitsOn, row.href, row.worker, row.events.length, row.events.map((e) => e.id + "\u0000" + e.text + "\u0000" + e.level)]);
}

// ---------- timelines: thread update lines and notices filed under their worker or run ----------

const MAX_EVENTS_PER_ROW = 50;

export class FleetTimeline {
  private readonly byKey = new Map<string, FleetEvent[]>();
  private readonly itemKeys = new Map<string, Set<string>>(); // thread item id -> row keys it filed events under
  private readonly itemSig = new Map<string, string>();       // thread item id -> body it was filed with

  get(key: string): FleetEvent[] {
    return this.byKey.get(key) || [];
  }

  // filedAs: the body an item was filed with, so a reused update row is filed again when it changes.
  filedAs(itemId: string): string | undefined {
    return this.itemSig.get(itemId);
  }

  private drop(itemId: string): Set<string> {
    const touched = new Set<string>();
    for (const key of this.itemKeys.get(itemId) || []) {
      const list = this.byKey.get(key);
      if (!list) continue;
      this.byKey.set(key, list.filter((e) => !e.id.startsWith(itemId + ":")));
      touched.add(key);
    }
    this.itemKeys.delete(itemId);
    return touched;
  }

  private add(itemId: string, key: string, ev: FleetEvent): void {
    let list = this.byKey.get(key);
    if (!list) { list = []; this.byKey.set(key, list); }
    list.push(ev);
    list.sort((a, b) => (a.at < b.at ? -1 : a.at > b.at ? 1 : a.id < b.id ? -1 : 1));
    if (list.length > MAX_EVENTS_PER_ROW) list.splice(0, list.length - MAX_EVENTS_PER_ROW);
    let keys = this.itemKeys.get(itemId);
    if (!keys) { keys = new Set(); this.itemKeys.set(itemId, keys); }
    keys.add(key);
  }

  // fileUpdate files one thread update row by the subjects grimm_update_subjects gives it; with
  // none, its summaries go to the manager's row. It returns the row keys whose timelines changed.
  fileUpdate(item: GrimmThreadItem, subjects: readonly GrimmUpdateSubject[]): Set<string> {
    const touched = this.drop(item.item_id);
    const at = item.at || "";
    if (subjects.length) {
      subjects.forEach((s, i) => {
        const key = s.worker ? fleetWorkerKey(s.worker) : s.run_id ? "r:" + s.run_id : FLEET_MANAGER_KEY;
        this.add(item.item_id, key, { id: `${item.item_id}:${s.wakeup_id ?? i}`, at: s.at || at, text: fleetFirstLine(s.summary, 240), level: "" });
        touched.add(key);
      });
    } else {
      const sums = (item.data?.summaries || []).filter(Boolean);
      const lines = sums.length ? sums : [fleetFirstLine(item.body, 240) || "Update"];
      lines.forEach((text, i) => {
        this.add(item.item_id, FLEET_MANAGER_KEY, { id: `${item.item_id}:${i}`, at, text: fleetFirstLine(text, 240), level: "" });
      });
      touched.add(FLEET_MANAGER_KEY);
    }
    this.itemSig.set(item.item_id, item.body || "");
    return touched;
  }

  // fileNotice files a notice under the run or worker it names, else the manager.
  fileNotice(item: GrimmThreadItem): Set<string> {
    const touched = this.drop(item.item_id);
    const d = item.data || {};
    const worker = typeof d.worker === "string" ? d.worker : "";
    const key = typeof d.runId === "string" && d.runId ? "r:" + d.runId : worker ? fleetWorkerKey(worker) : FLEET_MANAGER_KEY;
    this.add(item.item_id, key, { id: `${item.item_id}:0`, at: item.at || "", text: fleetFirstLine(item.body, 240) || "Notice", level: d.level === "error" ? "error" : "" });
    touched.add(key);
    this.itemSig.set(item.item_id, item.body || "");
    return touched;
  }
}

// ---------- quota strip ----------

export interface FleetQuota {
  label: string;
  pct: number | null;
  next: boolean;
  provider: string;
}

// fleetQuota: the top eligible plans, the one the balancer picks next first.
export function fleetQuota(cands: readonly GrimmQuotaCandidate[], limit = 3): { top: FleetQuota[]; more: number } {
  const elig = cands.filter((c) => c.eligible);
  const top = elig.slice(0, limit).map((c, i) => ({
    label: `${PROVIDER[c.provider] || c.provider} · ${shortModelName(c.model, "").replace(/-(medium|high|low|max|minimal)$/i, "")}`,
    pct: c.remaining_pct == null ? null : +c.remaining_pct,
    next: i === 0,
    provider: c.provider,
  }));
  return { top, more: Math.max(0, cands.length - top.length) };
}
