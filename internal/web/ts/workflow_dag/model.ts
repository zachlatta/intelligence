// The workflow graph's model: rows of workflow_graph_nodes and workflow_graph_edges (read through
// /api/sql) become nodes, edges and a layered left-to-right layout. No DOM here, so it is tested
// on its own and shared by /workflows and Grimm.

export type DagState =
  | "running"
  | "starting"
  | "queued"
  | "ask"
  | "signoff"
  | "secret"
  | "stalled"
  | "waiting_dependency"
  | "dependency_blocked"
  | "proposal"
  | "done"
  | "failed";

export interface DagSession {
  session_id: string;
  title: string;
  mode: string;
  link_status: string;
  session_status: string;
}

export interface DagNode {
  key: string; // kind:id
  kind: "run" | "proposal";
  id: string;
  status: string;
  state: DagState;
  title: string;
  summary: string;
  workflowName: string;
  host: string;
  repo: string;
  step: number;
  stepCount: number;
  stepTitle: string;
  askKind: string;
  queueReason: string;
  queuePosition: number;
  activity: string;
  note: string;
  error: string;
  createdAt: string;
  updatedAt: string;
  sessions: DagSession[];
  /** An upstream that has finished (or was decided): drawn small and settled, never polled for. */
  ghost: boolean;
}

export interface DagEdge {
  from: string; // node key
  to: string;
  condition: string; // on_success | on_any_finish
  state: string; // waiting | satisfied | blocked | overridden
}

export interface DagGraph {
  nodes: Map<string, DagNode>;
  edges: DagEdge[];
  up: Map<string, string[]>; // node -> its upstream keys
  down: Map<string, string[]>; // node -> its downstream keys
}

export interface SQLResult {
  columns?: { name: string }[];
  rows?: unknown[][];
}

/** rowsOf turns an /api/sql result into objects keyed by column name. */
export function rowsOf(res: SQLResult | null | undefined): Record<string, unknown>[] {
  const cols = (res?.columns || []).map((c) => c.name);
  return (res?.rows || []).map((row) => {
    const o: Record<string, unknown> = {};
    cols.forEach((c, i) => { o[c] = row[i]; });
    return o;
  });
}

export const NODES_SQL = "SELECT kind, id::text AS id, status, state, title, summary, workflow_name, host, repo, step, step_count, step_title, ask_kind, queue_reason, queue_position, current_activity, note, error, created_at, updated_at, grimm_sessions FROM workflow_graph_nodes ORDER BY created_at, id";
export const EDGES_SQL = "SELECT from_kind, from_id::text AS from_id, to_kind, to_id::text AS to_id, condition, state, from_status, from_title, from_workflow_name, from_host FROM workflow_graph_edges ORDER BY to_id, from_id";

const str = (v: unknown): string => (v === null || v === undefined ? "" : String(v));
const num = (v: unknown, d = 0): number => {
  const n = typeof v === "number" ? v : Number(v);
  return Number.isFinite(n) ? n : d;
};

const LIVE_STATES = new Set<DagState>([
  "running", "starting", "queued", "ask", "signoff", "secret", "stalled", "waiting_dependency", "dependency_blocked", "proposal",
]);

function sessionsOf(v: unknown): DagSession[] {
  let list = v;
  if (typeof list === "string") {
    try { list = JSON.parse(list); } catch { list = []; }
  }
  if (!Array.isArray(list)) return [];
  return list.filter((s): s is Record<string, unknown> => !!s && typeof s === "object").map((s) => ({
    session_id: str(s.session_id),
    title: str(s.title),
    mode: str(s.mode),
    link_status: str(s.link_status),
    session_status: str(s.session_status),
  })).filter((s) => s.session_id);
}

/** ghostState is how a settled upstream reads: done when it succeeded, failed when it did not. */
function ghostState(kind: string, status: string): DagState {
  if (kind === "run") return status === "succeeded" ? "done" : status === "failed" || status === "canceled" ? "failed" : "running";
  if (status === "applied") return "done";
  if (status === "pending") return "proposal";
  return "failed";
}

/** buildGraph joins node and edge rows; an edge's finished upstream becomes a ghost node. */
export function buildGraph(nodeRows: Record<string, unknown>[], edgeRows: Record<string, unknown>[]): DagGraph {
  const nodes = new Map<string, DagNode>();
  for (const r of nodeRows) {
    const kind = str(r.kind) === "proposal" ? "proposal" : "run";
    const id = str(r.id);
    if (!id) continue;
    const st = str(r.state) as DagState;
    const key = `${kind}:${id}`;
    const summary = str(r.summary).trim();
    nodes.set(key, {
      key, kind, id,
      status: str(r.status),
      state: LIVE_STATES.has(st) ? st : (kind === "proposal" ? "proposal" : "running"),
      title: str(r.title) || summary || "Untitled",
      summary,
      workflowName: str(r.workflow_name),
      host: str(r.host),
      repo: str(r.repo),
      step: num(r.step, -1),
      stepCount: num(r.step_count),
      stepTitle: str(r.step_title),
      askKind: str(r.ask_kind),
      queueReason: str(r.queue_reason),
      queuePosition: num(r.queue_position),
      activity: str(r.current_activity),
      note: str(r.note),
      error: str(r.error),
      createdAt: str(r.created_at),
      updatedAt: str(r.updated_at),
      sessions: sessionsOf(r.grimm_sessions),
      ghost: false,
    });
  }
  const edges: DagEdge[] = [];
  const seen = new Set<string>();
  for (const r of edgeRows) {
    const to = `${str(r.to_kind) === "proposal" ? "proposal" : "run"}:${str(r.to_id)}`;
    const fromKind = str(r.from_kind) === "proposal" ? "proposal" : "run";
    const from = `${fromKind}:${str(r.from_id)}`;
    if (!nodes.has(to) || !str(r.from_id) || from === to) continue;
    const ek = `${from}>${to}`;
    if (seen.has(ek)) continue;
    seen.add(ek);
    if (!nodes.has(from)) {
      const status = str(r.from_status);
      nodes.set(from, {
        key: from, kind: fromKind, id: str(r.from_id), status,
        state: ghostState(fromKind, status),
        title: str(r.from_title) || "Untitled",
        summary: "",
        workflowName: str(r.from_workflow_name),
        host: str(r.from_host),
        repo: "", step: -1, stepCount: 0, stepTitle: "", askKind: "", queueReason: "", queuePosition: 0,
        activity: "", note: "", error: "", createdAt: "", updatedAt: "", sessions: [],
        ghost: true,
      });
    }
    edges.push({ from, to, condition: str(r.condition) || "on_success", state: str(r.state) || "waiting" });
  }
  const up = new Map<string, string[]>();
  const down = new Map<string, string[]>();
  for (const k of nodes.keys()) { up.set(k, []); down.set(k, []); }
  for (const e of edges) {
    up.get(e.to)?.push(e.from);
    down.get(e.from)?.push(e.to);
  }
  return { nodes, edges, up, down };
}

/** reach is every node upstream (dir "up") or downstream ("down") of key, not key itself. */
export function reach(g: DagGraph, key: string, dir: "up" | "down"): Set<string> {
  const adj = dir === "up" ? g.up : g.down;
  const out = new Set<string>();
  const stack = [...(adj.get(key) || [])];
  while (stack.length) {
    const k = stack.pop() as string;
    if (out.has(k) || k === key) continue;
    out.add(k);
    for (const n of adj.get(k) || []) stack.push(n);
  }
  return out;
}

/** pathOf is key with everything it waits on and everything waiting on it. */
export function pathOf(g: DagGraph, key: string): Set<string> {
  const s = new Set<string>([key]);
  for (const k of reach(g, key, "up")) s.add(k);
  for (const k of reach(g, key, "down")) s.add(k);
  return s;
}

/** components are the weakly connected groups of g, each a list of keys. */
export function components(g: DagGraph): string[][] {
  const seen = new Set<string>();
  const out: string[][] = [];
  for (const start of g.nodes.keys()) {
    if (seen.has(start)) continue;
    const comp: string[] = [];
    const stack = [start];
    seen.add(start);
    while (stack.length) {
      const k = stack.pop() as string;
      comp.push(k);
      for (const n of [...(g.up.get(k) || []), ...(g.down.get(k) || [])]) {
        if (!seen.has(n)) { seen.add(n); stack.push(n); }
      }
    }
    out.push(comp);
  }
  return out;
}

/** Display metadata for each state: a label, a tone for colour, and its urgency rank. */
export interface StateMeta { label: string; tone: "warn" | "run" | "queue" | "error" | "proposal" | "done" | "muted"; rank: number; legend: string }
export const STATE_META: Record<DagState, StateMeta> = {
  ask: { label: "Needs you", tone: "warn", rank: 0, legend: "Needs you" },
  signoff: { label: "Needs you · sign-off", tone: "warn", rank: 0, legend: "Needs you" },
  secret: { label: "Needs you · secret", tone: "warn", rank: 0, legend: "Needs you" },
  stalled: { label: "Stalled", tone: "error", rank: 1, legend: "Stalled" },
  dependency_blocked: { label: "Blocked on dependency", tone: "error", rank: 2, legend: "Blocked" },
  proposal: { label: "Pending approval", tone: "proposal", rank: 3, legend: "Proposal" },
  running: { label: "Running", tone: "run", rank: 4, legend: "Running" },
  starting: { label: "Starting", tone: "run", rank: 5, legend: "Running" },
  queued: { label: "Queued", tone: "queue", rank: 6, legend: "Queued" },
  waiting_dependency: { label: "Waiting on dependency", tone: "queue", rank: 7, legend: "Waiting on dep" },
  done: { label: "Done", tone: "done", rank: 8, legend: "Done" },
  failed: { label: "Did not finish", tone: "muted", rank: 9, legend: "Settled" },
};

/** stateLabel is a node's badge: its state, with how a settled upstream ended. */
export function stateLabel(n: DagNode): string {
  if (n.ghost) {
    if (n.state === "done") return n.kind === "proposal" ? "Started" : "Succeeded";
    const s = n.status || "finished";
    return s.charAt(0).toUpperCase() + s.slice(1);
  }
  if (n.state === "starting" && n.status === "finding_project") return "Finding project";
  return STATE_META[n.state].label;
}

/** stepText says where a run is: "Step 2/5 · Build it", or where it waits before its steps. */
export function stepText(n: DagNode): string {
  if (n.kind === "proposal") return n.stepCount ? `${n.stepCount} step${n.stepCount === 1 ? "" : "s"} · awaiting approval` : "Awaiting approval";
  if (n.ghost) return "";
  if (n.state === "queued") return n.queuePosition > 0 ? `${ordinal(n.queuePosition)} in line${n.host ? " on " + n.host : ""}` : "In the queue";
  if (n.state === "waiting_dependency") return "Holding for its dependencies";
  if (n.state === "dependency_blocked") return "A dependency did not succeed";
  if (n.state === "starting") return n.status === "finding_project" ? "Finding the project" : "Starting its orchestrator";
  if (n.stepCount > 0 && n.step >= 0) {
    const at = Math.min(n.step + 1, n.stepCount);
    return `Step ${at}/${n.stepCount}${n.stepTitle ? " · " + n.stepTitle : ""}`;
  }
  return "";
}

export function ordinal(n: number): string {
  const s = ["th", "st", "nd", "rd"];
  const v = n % 100;
  return n + (s[(v - 20) % 10] || s[v] || s[0] || "th");
}

/** urgency orders nodes: needs-you first, then stalled, blocked, proposals, running, queued. */
export function urgency(n: DagNode): number {
  return STATE_META[n.state].rank;
}

// ---------- layout ----------

export const NODE_W = 264;
export const NODE_H = 114;
export const GHOST_H = 66;
export const GAP_X = 64;
export const GAP_Y = 18;
export const GROUP_GAP = 46;
export const LABEL_H = 26;

export interface LayoutGroup { label: string; x: number; y: number; width: number; height: number; keys: string[] }
export interface Layout {
  pos: Map<string, { x: number; y: number; w: number; h: number; layer: number }>;
  groups: LayoutGroup[];
  width: number;
  height: number;
}

const byTime = (g: DagGraph) => (a: string, b: string): number => {
  const na = g.nodes.get(a), nb = g.nodes.get(b);
  return (na?.createdAt || "").localeCompare(nb?.createdAt || "") || a.localeCompare(b);
};

/**
 * layers gives each node of a component its column: the longest path from a source, so a
 * dependency is always left of what waits on it. An edge that closes a cycle (the engine rejects
 * them, but the view is read as found) is ignored for layering.
 */
export function layers(g: DagGraph, keys: string[]): Map<string, number> {
  const inComp = new Set(keys);
  const layer = new Map<string, number>();
  const state = new Map<string, 1 | 2>(); // 1 visiting, 2 done
  const visit = (k: string): number => {
    const s = state.get(k);
    if (s === 2) return layer.get(k) as number;
    if (s === 1) return -1; // a back edge
    state.set(k, 1);
    let l = 0;
    for (const u of g.up.get(k) || []) {
      if (!inComp.has(u)) continue;
      const lu = visit(u);
      if (lu >= 0) l = Math.max(l, lu + 1);
    }
    state.set(k, 2);
    layer.set(k, l);
    return l;
  };
  for (const k of [...keys].sort(byTime(g))) visit(k);
  return layer;
}

/** orderLayers sorts each column by the barycenter of its neighbours, to cut crossings. */
export function orderLayers(g: DagGraph, layerOf: Map<string, number>): string[][] {
  const cols: string[][] = [];
  const sorted = [...layerOf.keys()].sort(byTime(g));
  for (const k of sorted) {
    const l = layerOf.get(k) as number;
    while (cols.length <= l) cols.push([]);
    (cols[l] as string[]).push(k);
  }
  const index = new Map<string, number>();
  const reindex = (): void => { for (const col of cols) col.forEach((k, i) => index.set(k, i)); };
  reindex();
  const bary = (k: string, adj: Map<string, string[]>): number => {
    const ns = (adj.get(k) || []).filter((n) => index.has(n));
    if (!ns.length) return index.get(k) as number;
    return ns.reduce((s, n) => s + (index.get(n) as number), 0) / ns.length;
  };
  for (let pass = 0; pass < 4; pass++) {
    const downSweep = pass % 2 === 0;
    const order = downSweep ? cols.map((_, i) => i).slice(1) : cols.map((_, i) => i).reverse().slice(1);
    for (const i of order) {
      const col = cols[i] as string[];
      const adj = downSweep ? g.up : g.down;
      const scores = new Map(col.map((k) => [k, bary(k, adj)]));
      col.sort((a, b) => (scores.get(a) as number) - (scores.get(b) as number) || (index.get(a) as number) - (index.get(b) as number));
      reindex();
    }
  }
  return cols;
}

/**
 * layout places nodes: connected groups first (the most urgent first), each laid out in columns
 * left to right with every column centred, then the standalone nodes in a grid beneath.
 */
export function layout(g: DagGraph, opts?: { maxWidth?: number }): Layout {
  const pos: Layout["pos"] = new Map();
  const groups: LayoutGroup[] = [];
  const comps = components(g);
  const flows = comps.filter((c) => c.length > 1);
  const singles = comps.filter((c) => c.length === 1).map((c) => c[0] as string);
  const compUrgency = (c: string[]): number => Math.min(...c.map((k) => { const n = g.nodes.get(k); return n && !n.ghost ? urgency(n) : 99; }));
  const compTime = (c: string[]): string => c.map((k) => g.nodes.get(k)?.createdAt || "").filter(Boolean).sort()[0] || "";
  flows.sort((a, b) => compUrgency(a) - compUrgency(b) || compTime(a).localeCompare(compTime(b)));

  let y = 0;
  let width = 0;
  const heightOf = (k: string): number => (g.nodes.get(k)?.ghost ? GHOST_H : NODE_H);
  if (flows.length) {
    const top = y;
    y += LABEL_H;
    const flowKeys: string[] = [];
    for (const comp of flows) {
      const cols = orderLayers(g, layers(g, comp));
      const colHeights = cols.map((col) => col.reduce((s, k) => s + heightOf(k), 0) + GAP_Y * Math.max(0, col.length - 1));
      const h = Math.max(...colHeights);
      cols.forEach((col, li) => {
        let cy = y + (h - (colHeights[li] as number)) / 2;
        for (const k of col) {
          const nh = heightOf(k);
          pos.set(k, { x: li * (NODE_W + GAP_X), y: cy, w: NODE_W, h: nh, layer: li });
          cy += nh + GAP_Y;
          flowKeys.push(k);
        }
      });
      width = Math.max(width, cols.length * (NODE_W + GAP_X) - GAP_X);
      y += h + GROUP_GAP;
    }
    y -= GROUP_GAP;
    groups.push({ label: "Dependency chains", x: 0, y: top, width, height: y - top, keys: flowKeys });
    y += GROUP_GAP;
  }
  if (singles.length) {
    singles.sort((a, b) => {
      const na = g.nodes.get(a) as DagNode, nb = g.nodes.get(b) as DagNode;
      return urgency(na) - urgency(nb) || na.createdAt.localeCompare(nb.createdAt) || a.localeCompare(b);
    });
    const avail = Math.max(width, opts?.maxWidth || 0, 3 * (NODE_W + GAP_Y) - GAP_Y);
    const cols = Math.max(1, Math.min(singles.length, Math.floor((avail + GAP_Y) / (NODE_W + GAP_Y))));
    const top = y;
    y += LABEL_H;
    singles.forEach((k, i) => {
      const c = i % cols, r = Math.floor(i / cols);
      pos.set(k, { x: c * (NODE_W + GAP_Y), y: y + r * (NODE_H + GAP_Y), w: NODE_W, h: NODE_H, layer: 0 });
    });
    const rows = Math.ceil(singles.length / cols);
    const gw = cols * (NODE_W + GAP_Y) - GAP_Y;
    y += rows * (NODE_H + GAP_Y) - GAP_Y;
    groups.push({ label: flows.length ? "Independent" : "Unfinished workflows", x: 0, y: top, width: gw, height: y - top, keys: singles });
    width = Math.max(width, gw);
  }
  return { pos, groups, width, height: Math.max(0, y) };
}

/** edgePath is a smooth curve from the right of the upstream to the left of the downstream. */
export function edgePath(a: { x: number; y: number; w: number; h: number }, b: { x: number; y: number; w: number; h: number }): string {
  const x1 = a.x + a.w, y1 = a.y + a.h / 2;
  const x2 = b.x, y2 = b.y + b.h / 2;
  if (x2 > x1 + 8) {
    const dx = Math.max(24, (x2 - x1) / 2);
    return `M${x1},${y1} C${x1 + dx},${y1} ${x2 - dx},${y2} ${x2},${y2}`;
  }
  // A back or same-column edge loops around beneath.
  const loop = Math.max(a.y + a.h, b.y + b.h) + 28;
  return `M${x1},${y1} C${x1 + 60},${y1} ${x1 + 60},${loop} ${(x1 + x2) / 2},${loop} S${x2 - 60},${y2} ${x2},${y2}`;
}

/** filterToSessions keeps the groups that hold a node linked to the session, whole. */
export function filterToSession(g: DagGraph, session: string): DagGraph {
  const keep = new Set<string>();
  for (const comp of components(g)) {
    if (comp.some((k) => g.nodes.get(k)?.sessions.some((s) => s.session_id === session))) for (const k of comp) keep.add(k);
  }
  const nodes = new Map([...g.nodes].filter(([k]) => keep.has(k)));
  const edges = g.edges.filter((e) => keep.has(e.from) && keep.has(e.to));
  const up = new Map([...g.up].filter(([k]) => keep.has(k)));
  const down = new Map([...g.down].filter(([k]) => keep.has(k)));
  return { nodes, edges, up, down };
}

/** nodeSummary returns the node's human-readable summary, falling back to its title. */
export function nodeSummary(n: DagNode): string {
  return (n.summary || n.title || "Untitled").replace(/\s+/g, " ").trim();
}

/** truncate cuts s to n characters with an ellipsis. */
export function truncate(s: string, n: number): string {
  const t = s.replace(/\s+/g, " ").trim();
  return t.length <= n ? t : t.slice(0, Math.max(1, n - 1)).trimEnd() + "…";
}

/**
 * wrapLines splits s into at most maxLines lines of at most maxChars characters each,
 * breaking at word boundaries when possible and adding an ellipsis if text overflows.
 */
export function wrapLines(s: string, maxChars: number, maxLines: number): string[] {
  const clean = s.replace(/\s+/g, " ").trim();
  if (!clean || maxChars < 1 || maxLines < 1) return [];
  const words = clean.split(" ");
  const lines: string[] = [];
  let cur = "";
  let i = 0;

  while (i < words.length && lines.length < maxLines) {
    const word = words[i] as string;
    const isLast = lines.length === maxLines - 1;
    if (!cur) {
      if (word.length <= maxChars) {
        cur = word;
        i++;
      } else if (isLast) {
        lines.push(word.slice(0, Math.max(1, maxChars - 1)).trimEnd() + "…");
        return lines;
      } else {
        lines.push(word.slice(0, maxChars));
        words[i] = word.slice(maxChars);
      }
      continue;
    }
    const candidate = `${cur} ${word}`;
    if (candidate.length <= maxChars) {
      cur = candidate;
      i++;
      continue;
    }
    if (isLast) {
      const rest = [cur, ...words.slice(i)].join(" ");
      lines.push(truncate(rest, maxChars));
      return lines;
    }
    lines.push(cur);
    cur = "";
  }
  if (cur) lines.push(cur);
  return lines;
}
