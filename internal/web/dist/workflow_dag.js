(() => {
  // internal/web/ts/lib/offline_clear.ts
  var SHELL_CACHE = "intelligence-shell-v1";
  var CACHE_PREFIX = "bots-next:cache:";
  var SIGNOUT_SENTINEL = "bots-next:signout-signal";
  var CHANNEL_NAME = "intelligence-offline";
  var LOCAL_EVENT = "intelligence:offline-cleared";
  function notifyCleared() {
    try {
      window.dispatchEvent(new CustomEvent(LOCAL_EVENT));
    } catch {}
    try {
      if (typeof BroadcastChannel !== "undefined") {
        const ch = new BroadcastChannel(CHANNEL_NAME);
        ch.postMessage({ type: "cleared" });
        ch.close();
      }
    } catch {}
    try {
      localStorage.setItem(SIGNOUT_SENTINEL, String(Date.now()));
      localStorage.removeItem(SIGNOUT_SENTINEL);
    } catch {}
  }
  async function clearOfflineData() {
    notifyCleared();
    try {
      const keys = Object.keys(localStorage).filter((k) => k.startsWith(CACHE_PREFIX));
      for (const k of keys)
        localStorage.removeItem(k);
    } catch {}
    if (typeof caches !== "undefined") {
      await caches.delete(SHELL_CACHE).catch(() => {});
    }
  }

  // internal/web/ts/api/client.ts
  class NetworkError extends Error {
    constructor(message = "No connection.", options) {
      super(message, options);
      this.name = "NetworkError";
    }
  }

  class APIError extends Error {
    status;
    statusText;
    body;
    isAppJSON;
    constructor(message, status, statusText, body, isAppJSON = true) {
      super(message);
      this.name = "APIError";
      this.status = status;
      this.statusText = statusText;
      this.body = body;
      this.isAppJSON = isAppJSON;
    }
  }
  async function fetchJSON(method, path, body, opts = {}) {
    const headers = {};
    const init = { method, headers };
    if (body !== undefined) {
      headers["Content-Type"] = "application/json";
      init.body = JSON.stringify(body);
    }
    if (opts.keepalive !== undefined)
      init.keepalive = opts.keepalive;
    if (opts.credentials !== undefined)
      init.credentials = opts.credentials;
    if (opts.signal !== undefined)
      init.signal = opts.signal;
    let r;
    try {
      r = await fetch(path, init);
    } catch (err) {
      if (err instanceof Error && (err.name === "TimeoutError" || err.name === "AbortError"))
        throw err;
      throw new NetworkError("No connection.", { cause: err });
    }
    if (r.status === 401) {
      clearOfflineData();
      if (opts.redirectOnUnauthorized) {
        if (location.pathname !== "/login") {
          location.href = "/login?next=" + encodeURIComponent(location.pathname);
        }
        throw new APIError("signed out", 401, r.statusText ?? "", null, true);
      }
    }
    let rawText = "";
    let parsed = undefined;
    let parsedJSON = false;
    if (r.status !== 204) {
      if (typeof r.text === "function") {
        rawText = await r.text();
        if (rawText) {
          try {
            parsed = JSON.parse(rawText);
            parsedJSON = Boolean(parsed && typeof parsed === "object");
          } catch {
            parsed = { error: rawText };
          }
        }
      } else if (typeof r.json === "function") {
        try {
          parsed = await r.json();
          parsedJSON = Boolean(parsed && typeof parsed === "object");
        } catch {
          parsed = undefined;
        }
      }
    }
    if (!r.ok) {
      const ct = typeof r.headers?.get === "function" ? r.headers.get("Content-Type") ?? "" : "";
      const isAppJSON = parsedJSON && (ct === "" || ct.includes("application/json"));
      const obj = parsed && typeof parsed === "object" ? parsed : null;
      const msg = obj && typeof obj.error === "string" && obj.error || obj && typeof obj.message === "string" && obj.message || rawText || `${r.status} ${r.statusText ?? ""}`.trim();
      throw new APIError(msg, r.status, r.statusText ?? "", parsed ?? rawText, isAppJSON);
    }
    return parsed === undefined ? {} : parsed;
  }
  async function querySQL(query, opts = {}) {
    const req = opts.limit !== undefined ? { query, limit: opts.limit } : { query };
    return fetchJSON("POST", "/api/sql", req, {
      signal: opts.signal,
      redirectOnUnauthorized: opts.redirectOnUnauthorized
    });
  }
  async function querySQLRows(query, opts = {}) {
    const res = await querySQL(query, opts);
    return res.rows || [];
  }

  // internal/web/ts/api/sse.ts
  function openSSEStream(url, opts) {
    const es = new EventSource(url);
    if (opts.onOpen) {
      es.onopen = () => {
        opts.onOpen?.();
      };
    }
    if (opts.onError) {
      es.onerror = (ev) => {
        opts.onError?.(ev);
      };
    }
    for (const eventName of opts.events) {
      es.addEventListener(eventName, (ev) => {
        const me = ev;
        const lastEventId = me?.lastEventId || "";
        const handler = opts.on?.[eventName];
        if (!opts.onEvent && !handler)
          return;
        const data = JSON.parse(me.data);
        if (opts.onEvent) {
          opts.onEvent({ type: eventName, data, lastEventId });
        }
        if (handler) {
          handler(data, lastEventId);
        }
      });
    }
    return {
      get raw() {
        return es;
      },
      get readyState() {
        return es.readyState;
      },
      close() {
        es.close();
      }
    };
  }

  // internal/web/ts/workflow_dag/model.ts
  function rowsOf(res) {
    const cols = (res?.columns || []).map((c) => c.name);
    return (res?.rows || []).map((row) => {
      const o = {};
      cols.forEach((c, i) => {
        o[c] = row[i];
      });
      return o;
    });
  }
  var NODES_SQL = "SELECT kind, id::text AS id, status, state, title, summary, workflow_name, host, repo, step, step_count, step_title, ask_kind, queue_reason, queue_position, current_activity, note, error, created_at, updated_at FROM workflow_graph_nodes ORDER BY created_at, id";
  var EDGES_SQL = "SELECT from_kind, from_id::text AS from_id, to_kind, to_id::text AS to_id, condition, state, from_status, from_title, from_workflow_name, from_host FROM workflow_graph_edges ORDER BY to_id, from_id";
  var str = (v) => v === null || v === undefined ? "" : String(v);
  var num = (v, d = 0) => {
    const n = typeof v === "number" ? v : Number(v);
    return Number.isFinite(n) ? n : d;
  };
  var LIVE_STATES = new Set([
    "running",
    "starting",
    "queued",
    "ask",
    "signoff",
    "secret",
    "waiting_bot",
    "stalled",
    "waiting_dependency",
    "dependency_blocked",
    "proposal"
  ]);
  function ghostState(kind, status) {
    if (kind === "run")
      return status === "succeeded" ? "done" : status === "failed" || status === "canceled" ? "failed" : "running";
    if (status === "applied")
      return "done";
    if (status === "pending")
      return "proposal";
    return "failed";
  }
  function buildGraph(nodeRows, edgeRows) {
    const nodes = new Map;
    for (const r of nodeRows) {
      const kind = str(r.kind) === "proposal" ? "proposal" : "run";
      const id = str(r.id);
      if (!id)
        continue;
      const st = str(r.state);
      const key = `${kind}:${id}`;
      const summary = str(r.summary).trim();
      nodes.set(key, {
        key,
        kind,
        id,
        status: str(r.status),
        state: LIVE_STATES.has(st) ? st : kind === "proposal" ? "proposal" : "running",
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
        ghost: false
      });
    }
    const edges = [];
    const seen = new Set;
    for (const r of edgeRows) {
      const to = `${str(r.to_kind) === "proposal" ? "proposal" : "run"}:${str(r.to_id)}`;
      const fromKind = str(r.from_kind) === "proposal" ? "proposal" : "run";
      const from = `${fromKind}:${str(r.from_id)}`;
      if (!nodes.has(to) || !str(r.from_id) || from === to)
        continue;
      const ek = `${from}>${to}`;
      if (seen.has(ek))
        continue;
      seen.add(ek);
      if (!nodes.has(from)) {
        const status = str(r.from_status);
        nodes.set(from, {
          key: from,
          kind: fromKind,
          id: str(r.from_id),
          status,
          state: ghostState(fromKind, status),
          title: str(r.from_title) || "Untitled",
          summary: "",
          workflowName: str(r.from_workflow_name),
          host: str(r.from_host),
          repo: "",
          step: -1,
          stepCount: 0,
          stepTitle: "",
          askKind: "",
          queueReason: "",
          queuePosition: 0,
          activity: "",
          note: "",
          error: "",
          createdAt: "",
          updatedAt: "",
          ghost: true
        });
      }
      edges.push({ from, to, condition: str(r.condition) || "on_success", state: str(r.state) || "waiting" });
    }
    const up = new Map;
    const down = new Map;
    for (const k of nodes.keys()) {
      up.set(k, []);
      down.set(k, []);
    }
    for (const e of edges) {
      up.get(e.to)?.push(e.from);
      down.get(e.from)?.push(e.to);
    }
    return { nodes, edges, up, down };
  }
  function reach(g, key, dir) {
    const adj = dir === "up" ? g.up : g.down;
    const out = new Set;
    const stack = [...adj.get(key) || []];
    while (stack.length) {
      const k = stack.pop();
      if (out.has(k) || k === key)
        continue;
      out.add(k);
      for (const n of adj.get(k) || [])
        stack.push(n);
    }
    return out;
  }
  function pathOf(g, key) {
    const s = new Set([key]);
    for (const k of reach(g, key, "up"))
      s.add(k);
    for (const k of reach(g, key, "down"))
      s.add(k);
    return s;
  }
  function components(g) {
    const seen = new Set;
    const out = [];
    for (const start of g.nodes.keys()) {
      if (seen.has(start))
        continue;
      const comp = [];
      const stack = [start];
      seen.add(start);
      while (stack.length) {
        const k = stack.pop();
        comp.push(k);
        for (const n of [...g.up.get(k) || [], ...g.down.get(k) || []]) {
          if (!seen.has(n)) {
            seen.add(n);
            stack.push(n);
          }
        }
      }
      out.push(comp);
    }
    return out;
  }
  var STATE_META = {
    ask: { label: "Needs you", tone: "warn", rank: 0, legend: "Needs you" },
    signoff: { label: "Needs you · sign-off", tone: "warn", rank: 0, legend: "Needs you" },
    secret: { label: "Needs you · secret", tone: "warn", rank: 0, legend: "Needs you" },
    waiting_bot: { label: "Waiting on bot", tone: "queue", rank: 6, legend: "Waiting on bot" },
    stalled: { label: "Stalled", tone: "error", rank: 1, legend: "Stalled" },
    dependency_blocked: { label: "Blocked on dependency", tone: "error", rank: 2, legend: "Blocked" },
    proposal: { label: "Pending approval", tone: "proposal", rank: 3, legend: "Proposal" },
    running: { label: "Running", tone: "run", rank: 4, legend: "Running" },
    starting: { label: "Starting", tone: "run", rank: 5, legend: "Running" },
    queued: { label: "Queued", tone: "queue", rank: 6, legend: "Queued" },
    waiting_dependency: { label: "Waiting on dependency", tone: "queue", rank: 7, legend: "Waiting on dep" },
    done: { label: "Done", tone: "done", rank: 8, legend: "Done" },
    failed: { label: "Did not finish", tone: "muted", rank: 9, legend: "Settled" }
  };
  function stateLabel(n) {
    if (n.ghost) {
      if (n.state === "done")
        return n.kind === "proposal" ? "Started" : "Succeeded";
      const s = n.status || "finished";
      return s.charAt(0).toUpperCase() + s.slice(1);
    }
    if (n.state === "starting" && n.status === "finding_project")
      return "Finding project";
    return STATE_META[n.state].label;
  }
  function stepText(n) {
    if (n.kind === "proposal")
      return n.stepCount ? `${n.stepCount} step${n.stepCount === 1 ? "" : "s"} · awaiting approval` : "Awaiting approval";
    if (n.ghost)
      return "";
    if (n.state === "queued")
      return n.queuePosition > 0 ? `${ordinal(n.queuePosition)} in line${n.host ? " on " + n.host : ""}` : "In the queue";
    if (n.state === "waiting_dependency")
      return "Holding for its dependencies";
    if (n.state === "dependency_blocked")
      return "A dependency did not succeed";
    if (n.state === "starting")
      return n.status === "finding_project" ? "Finding the project" : "Starting its orchestrator";
    if (n.stepCount > 0 && n.step >= 0) {
      const at = Math.min(n.step + 1, n.stepCount);
      return `Step ${at}/${n.stepCount}${n.stepTitle ? " · " + n.stepTitle : ""}`;
    }
    return "";
  }
  function ordinal(n) {
    const s = ["th", "st", "nd", "rd"];
    const v = n % 100;
    return n + (s[(v - 20) % 10] || s[v] || s[0] || "th");
  }
  function urgency(n) {
    return STATE_META[n.state].rank;
  }
  var NODE_W = 264;
  var NODE_H = 114;
  var GHOST_H = 66;
  var GAP_X = 64;
  var GAP_Y = 18;
  var GROUP_GAP = 46;
  var LABEL_H = 26;
  var byTime = (g) => (a, b) => {
    const na = g.nodes.get(a), nb = g.nodes.get(b);
    return (na?.createdAt || "").localeCompare(nb?.createdAt || "") || a.localeCompare(b);
  };
  function layers(g, keys) {
    const inComp = new Set(keys);
    const layer = new Map;
    const state = new Map;
    const visit = (k) => {
      const s = state.get(k);
      if (s === 2)
        return layer.get(k);
      if (s === 1)
        return -1;
      state.set(k, 1);
      let l = 0;
      for (const u of g.up.get(k) || []) {
        if (!inComp.has(u))
          continue;
        const lu = visit(u);
        if (lu >= 0)
          l = Math.max(l, lu + 1);
      }
      state.set(k, 2);
      layer.set(k, l);
      return l;
    };
    for (const k of [...keys].sort(byTime(g)))
      visit(k);
    return layer;
  }
  function orderLayers(g, layerOf) {
    const cols = [];
    const sorted = [...layerOf.keys()].sort(byTime(g));
    for (const k of sorted) {
      const l = layerOf.get(k);
      while (cols.length <= l)
        cols.push([]);
      cols[l].push(k);
    }
    const index = new Map;
    const reindex = () => {
      for (const col of cols)
        col.forEach((k, i) => index.set(k, i));
    };
    reindex();
    const bary = (k, adj) => {
      const ns = (adj.get(k) || []).filter((n) => index.has(n));
      if (!ns.length)
        return index.get(k);
      return ns.reduce((s, n) => s + index.get(n), 0) / ns.length;
    };
    for (let pass = 0;pass < 4; pass++) {
      const downSweep = pass % 2 === 0;
      const order = downSweep ? cols.map((_, i) => i).slice(1) : cols.map((_, i) => i).reverse().slice(1);
      for (const i of order) {
        const col = cols[i];
        const adj = downSweep ? g.up : g.down;
        const scores = new Map(col.map((k) => [k, bary(k, adj)]));
        col.sort((a, b) => scores.get(a) - scores.get(b) || index.get(a) - index.get(b));
        reindex();
      }
    }
    return cols;
  }
  function layout(g, opts) {
    const pos = new Map;
    const groups = [];
    const comps = components(g);
    const flows = comps.filter((c) => c.length > 1);
    const singles = comps.filter((c) => c.length === 1).map((c) => c[0]);
    const compUrgency = (c) => Math.min(...c.map((k) => {
      const n = g.nodes.get(k);
      return n && !n.ghost ? urgency(n) : 99;
    }));
    const compTime = (c) => c.map((k) => g.nodes.get(k)?.createdAt || "").filter(Boolean).sort()[0] || "";
    flows.sort((a, b) => compUrgency(a) - compUrgency(b) || compTime(a).localeCompare(compTime(b)));
    let y = 0;
    let width = 0;
    const heightOf = (k) => g.nodes.get(k)?.ghost ? GHOST_H : NODE_H;
    if (flows.length) {
      const top = y;
      y += LABEL_H;
      const flowKeys = [];
      for (const comp of flows) {
        const cols = orderLayers(g, layers(g, comp));
        const colHeights = cols.map((col) => col.reduce((s, k) => s + heightOf(k), 0) + GAP_Y * Math.max(0, col.length - 1));
        const h = Math.max(...colHeights);
        cols.forEach((col, li) => {
          let cy = y + (h - colHeights[li]) / 2;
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
        const na = g.nodes.get(a), nb = g.nodes.get(b);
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
  function edgePath(a, b) {
    const x1 = a.x + a.w, y1 = a.y + a.h / 2;
    const x2 = b.x, y2 = b.y + b.h / 2;
    if (x2 > x1 + 8) {
      const dx = Math.max(24, (x2 - x1) / 2);
      return `M${x1},${y1} C${x1 + dx},${y1} ${x2 - dx},${y2} ${x2},${y2}`;
    }
    const loop = Math.max(a.y + a.h, b.y + b.h) + 28;
    return `M${x1},${y1} C${x1 + 60},${y1} ${x1 + 60},${loop} ${(x1 + x2) / 2},${loop} S${x2 - 60},${y2} ${x2},${y2}`;
  }
  function nodeSummary(n) {
    return (n.summary || n.title || "Untitled").replace(/\s+/g, " ").trim();
  }
  function truncate(s, n) {
    const t = s.replace(/\s+/g, " ").trim();
    return t.length <= n ? t : t.slice(0, Math.max(1, n - 1)).trimEnd() + "…";
  }
  function wrapLines(s, maxChars, maxLines) {
    const clean = s.replace(/\s+/g, " ").trim();
    if (!clean || maxChars < 1 || maxLines < 1)
      return [];
    const words = clean.split(" ");
    const lines = [];
    let cur = "";
    let i = 0;
    while (i < words.length && lines.length < maxLines) {
      const word = words[i];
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
    if (cur)
      lines.push(cur);
    return lines;
  }

  // internal/web/ts/workflow_dag/view.ts
  var NEEDS_REPLY = new Set(["ask", "signoff", "secret"]);
  function targetOf(n) {
    return { key: n.key, kind: n.kind, id: n.id, hash: n.kind === "run" && NEEDS_REPLY.has(n.state) ? "#ask" : "" };
  }
  function targetOfHref(href) {
    let u;
    try {
      u = new URL(href, location.href);
    } catch {
      return null;
    }
    if (u.origin !== location.origin)
      return null;
    const m = /^\/workflow-(runs|proposals)\/([^/]+)\/?$/.exec(u.pathname);
    if (!m || !m[2])
      return null;
    const kind = m[1] === "runs" ? "run" : "proposal";
    const id = decodeURIComponent(m[2]);
    return { key: `${kind}:${id}`, kind, id, hash: u.hash };
  }
  var pageOf = (t) => `/workflow-${t.kind === "run" ? "runs" : "proposals"}/${encodeURIComponent(t.id)}`;
  var SVGNS = "http://www.w3.org/2000/svg";
  var escMap = { "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" };
  var esc = (s) => String(s ?? "").replace(/[&<>"']/g, (c) => escMap[c] ?? c);
  function svg(tag, attrs, text) {
    const el = document.createElementNS(SVGNS, tag);
    for (const [k, v] of Object.entries(attrs))
      el.setAttribute(k, String(v));
    if (text !== undefined)
      el.textContent = text;
    return el;
  }
  async function defaultFetchSQL(sql) {
    return querySQL(sql, { limit: 2000, redirectOnUnauthorized: true });
  }
  function nodeHref(n) {
    return n.kind === "proposal" ? `/workflow-proposals/${encodeURIComponent(n.id)}` : `/workflow-runs/${encodeURIComponent(n.id)}`;
  }
  function primaryAction(n) {
    if (n.kind === "proposal")
      return { label: n.ghost ? "Open proposal" : "Review proposal", href: nodeHref(n), primary: true };
    if (n.state === "signoff")
      return { label: "Review & sign off", href: nodeHref(n) + "#reply", primary: true };
    if (n.state === "secret")
      return { label: "Provide the secret", href: nodeHref(n) + "#reply", primary: true };
    if (n.state === "ask")
      return { label: "Read & reply", href: nodeHref(n) + "#reply", primary: true };
    return { label: "Open run", href: nodeHref(n), primary: true };
  }
  var TONE_LEGEND_ORDER = ["Needs you", "Stalled", "Blocked", "Proposal", "Running", "Queued", "Waiting on bot", "Waiting on dep"];
  function mountDag(container, opts = {}) {
    const fetchSQL = opts.fetchSQL || defaultFetchSQL;
    const uid = String(++mounts);
    let full = buildGraph([], []);
    let g = full;
    let lay = layout(g);
    let selectedKey = null;
    let hoverKey = null;
    let legendFocus = null;
    let t = { k: 1, x: 24, y: 24 };
    let userMoved = false;
    let loaded = false;
    let destroyed = false;
    let timer = null;
    let inflight = null;
    let again = false;
    let lastBounds = "";
    let streaming = false;
    let wakeTimer = null;
    let openT = null;
    let openNode = null;
    let frameEl = null;
    container.classList.add("dag");
    container.innerHTML = `
    <div class="dag-toolbar">
      <div class="dag-legend" role="group" aria-label="Filter by state"></div>
      <span class="dag-grow"></span>
      <span class="dag-live" role="status" aria-live="polite"><i aria-hidden="true"></i><span class="dag-live-text">Loading…</span></span>
      <div class="dag-zoom" role="group" aria-label="Zoom">
        <button type="button" class="dag-btn" data-dag-zoom="out" aria-label="Zoom out" title="Zoom out (−)">−</button>
        <button type="button" class="dag-btn" data-dag-zoom="in" aria-label="Zoom in" title="Zoom in (+)">+</button>
        <button type="button" class="dag-btn dag-btn-text" data-dag-zoom="fit" aria-label="Fit to view" title="Fit to view (0)">Fit</button>
        ${opts.expandable ? `<button type="button" class="dag-btn" data-dag-expand aria-pressed="false" aria-label="Expand the map" title="Expand">⤢</button>` : ""}
      </div>
    </div>
    <div class="dag-stage${opts.wheelPan ? " dag-touch-all" : ""}" tabindex="0" aria-label="Workflow graph: drag to pan, ${opts.wheelPan ? "scroll to pan, ⌘/Ctrl + scroll" : "⌘/Ctrl + scroll"} or pinch to zoom, Tab through nodes">
      <svg class="dag-svg" xmlns="${SVGNS}" role="img" aria-label="Dependency graph of unfinished workflows">
        <defs>
          <marker id="dag-arrow-${uid}" class="dag-arrow" viewBox="0 0 10 10" refX="9" refY="5" markerWidth="7" markerHeight="7" orient="auto-start-reverse"><path d="M0,0 L10,5 L0,10 z"/></marker>
        </defs>
        <g class="dag-viewport"><g class="dag-groups"></g><g class="dag-edges"></g><g class="dag-nodes"></g></g>
      </svg>
      <div class="dag-empty" hidden></div>
      <aside class="dag-detail" hidden aria-label="Selected workflow"></aside>
      <p class="dag-hint">${opts.livePanel ? "Click a card to open it live" : "Click a node to see what it waits on"}</p>
    </div>
    ${opts.livePanel ? `<aside class="dag-live-panel" hidden aria-label="Open workflow run"><div class="dag-lp-head"></div><div class="dag-lp-body"></div></aside>` : ""}`;
    const q = (sel) => container.querySelector(sel);
    const stage = q(".dag-stage");
    const viewport = q(".dag-viewport");
    const groupsLayer = q(".dag-groups");
    const edgesLayer = q(".dag-edges");
    const nodesLayer = q(".dag-nodes");
    const detail = q(".dag-detail");
    const empty = q(".dag-empty");
    const legend = q(".dag-legend");
    const liveText = q(".dag-live-text");
    const live = q(".dag-live");
    const lp = container.querySelector(".dag-live-panel");
    const lpHead = lp?.querySelector(".dag-lp-head") ?? null;
    const lpBody = lp?.querySelector(".dag-lp-body") ?? null;
    const nodeEls = new Map;
    const applyTransform = () => {
      viewport.setAttribute("transform", `translate(${t.x.toFixed(1)},${t.y.toFixed(1)}) scale(${t.k.toFixed(4)})`);
      stage.dataset.zoom = String(Math.round(t.k * 100));
    };
    const size = () => ({ w: stage.clientWidth || 800, h: stage.clientHeight || 420 });
    const smooth = () => {
      viewport.classList.add("dag-anim");
      setTimeout(() => viewport.classList.remove("dag-anim"), 320);
    };
    const fit = (animate = true) => {
      const { w, h } = size();
      const pad = 28;
      if (!lay.width || !lay.height) {
        t = { k: 1, x: pad, y: pad };
        applyTransform();
        return;
      }
      const k = Math.max(0.3, Math.min(1.1, (w - pad * 2) / lay.width, (h - pad * 2) / lay.height));
      t = { k, x: (w - lay.width * k) / 2, y: Math.max(pad, (h - lay.height * k) / 2) };
      if (animate)
        smooth();
      applyTransform();
    };
    const zoomAt = (f, cx, cy) => {
      const k = Math.max(0.2, Math.min(2.5, t.k * f));
      const r = k / t.k;
      t = { k, x: cx - (cx - t.x) * r, y: cy - (cy - t.y) * r };
      userMoved = true;
      applyTransform();
    };
    const zoomBy = (f) => {
      const { w, h } = size();
      smooth();
      zoomAt(f, w / 2, h / 2);
    };
    const applyHighlight = () => {
      const focus = hoverKey || selectedKey;
      let on = null;
      if (focus && g.nodes.has(focus))
        on = pathOf(g, focus);
      else if (legendFocus)
        on = new Set([...g.nodes.values()].filter((n) => !n.ghost && STATE_META[n.state].legend === legendFocus).map((n) => n.key));
      stage.classList.toggle("has-focus", !!on);
      for (const [k, el] of nodeEls) {
        el.classList.toggle("on-path", !!on && on.has(k));
        el.classList.toggle("is-focus", k === focus);
        el.classList.toggle("is-selected", k === selectedKey);
        el.setAttribute("aria-pressed", k === selectedKey ? "true" : "false");
      }
      for (const el of edgesLayer.querySelectorAll(".dag-edge")) {
        const a = el.dataset.from || "", b = el.dataset.to || "";
        el.classList.toggle("on-path", !!on && on.has(a) && on.has(b));
      }
      for (const b of legend.querySelectorAll("[data-dag-legend]")) {
        b.setAttribute("aria-pressed", b.dataset.dagLegend === legendFocus ? "true" : "false");
      }
    };
    const renderNode = (el, n) => {
      const p = lay.pos.get(n.key);
      if (!p)
        return;
      el.replaceChildren();
      const meta = STATE_META[n.state];
      el.setAttribute("class", `dag-node tone-${meta.tone} st-${n.state}${n.ghost ? " is-ghost" : ""}${n.kind === "proposal" ? " is-proposal" : ""}`);
      el.dataset.key = n.key;
      el.dataset.state = n.state;
      el.setAttribute("tabindex", "0");
      el.setAttribute("role", "button");
      const st = stepText(n);
      const labelText = nodeSummary(n);
      el.setAttribute("aria-label", `${stateLabel(n)}: ${labelText}${n.workflowName ? ", " + n.workflowName : ""}${n.host ? ", on " + n.host : ""}${st ? ", " + st : ""}`);
      el.setAttribute("style", `transform: translate(${p.x}px, ${p.y}px)`);
      const { w, h } = p;
      el.append(svg("rect", { class: "dag-card", x: 0, y: 0, width: w, height: h, rx: 10 }));
      el.append(svg("rect", { class: "dag-bar", x: 0, y: 10, width: 3.5, height: h - 20, rx: 1.75 }));
      el.append(svg("title", {}, `${stateLabel(n)} · ${labelText}`));
      const appendWrappedText = (cls, x, y, lineHeight, lines) => {
        const txt = svg("text", { class: cls, x, y });
        lines.forEach((line, idx) => {
          const attrs = { x };
          if (idx > 0)
            attrs.dy = lineHeight;
          txt.append(svg("tspan", attrs, line));
        });
        el.append(txt);
      };
      if (n.ghost) {
        el.append(svg("circle", { class: "dag-dot", cx: 16, cy: 19, r: 3.5 }));
        el.append(svg("text", { class: "dag-state", x: 26, y: 23 }, `${n.kind === "proposal" ? "Proposal" : "Upstream"} · ${stateLabel(n)}`));
        appendWrappedText("dag-title dag-title-sm", 14, 40, 15, wrapLines(labelText, 36, 2));
        return;
      }
      el.append(svg("circle", { class: "dag-dot", cx: 16, cy: 19, r: 4 }));
      el.append(svg("text", { class: "dag-state", x: 26, y: 23 }, stateLabel(n)));
      if (n.host) {
        const label = truncate(n.host, 16);
        const bw = Math.round(label.length * 6.3 + 14);
        const hb = svg("g", { class: "dag-host" });
        hb.append(svg("rect", { x: w - bw - 10, y: 10, width: bw, height: 18, rx: 9 }));
        hb.append(svg("text", { x: w - 10 - bw / 2, y: 23, "text-anchor": "middle" }, label));
        el.append(hb);
      }
      appendWrappedText("dag-title", 14, 44, 16, wrapLines(labelText, 34, 3));
      const sub = [n.workflowName, st].filter(Boolean).join(" · ");
      el.append(svg("text", { class: "dag-sub", x: 14, y: 94 }, truncate(sub, 42)));
      const segs = n.stepCount;
      if (segs > 0) {
        const bar = svg("g", { class: "dag-steps" });
        const bw = w - 28, gap = segs > 12 ? 1 : 3;
        const sw = (bw - gap * (segs - 1)) / segs;
        const at = n.kind === "run" && ["running", "ask", "signoff", "secret", "stalled"].includes(n.state) ? n.step : -1;
        for (let i = 0;i < segs; i++) {
          const cls = i < at ? "done" : i === at ? "now" : "todo";
          bar.append(svg("rect", { class: cls, x: 14 + i * (sw + gap), y: 102, width: Math.max(1, sw), height: 4, rx: 2 }));
        }
        el.append(bar);
      }
    };
    const render = () => {
      lay = layout(g, { maxWidth: Math.max(600, size().w / Math.max(0.5, t.k) - 60) });
      groupsLayer.replaceChildren();
      for (const gr of lay.groups) {
        const gg = svg("g", { class: "dag-group" });
        gg.append(svg("text", { class: "dag-group-label", x: 0, y: gr.y + 14 }, `${gr.label} · ${gr.keys.filter((k) => !g.nodes.get(k)?.ghost).length}`));
        groupsLayer.append(gg);
      }
      edgesLayer.replaceChildren();
      for (const e of g.edges) {
        const a = lay.pos.get(e.from), b = lay.pos.get(e.to);
        if (!a || !b)
          continue;
        const eg = svg("g", { class: `dag-edge e-${e.state} c-${e.condition}` });
        eg.dataset.from = e.from;
        eg.dataset.to = e.to;
        const d = edgePath(a, b);
        eg.append(svg("path", { class: "dag-edge-hit", d }));
        eg.append(svg("path", { class: "dag-edge-line", d, "marker-end": `url(#dag-arrow-${uid})` }));
        const from = g.nodes.get(e.from), to = g.nodes.get(e.to);
        eg.append(svg("title", {}, `${to?.title || ""} ${e.condition === "on_any_finish" ? "waits for" : "needs success of"} ${from?.title || ""} · ${e.state}`));
        if (e.condition === "on_any_finish" || e.state === "blocked" || e.state === "overridden") {
          const mx = (a.x + a.w + b.x) / 2, my = (a.y + a.h / 2 + b.y + b.h / 2) / 2;
          const label = e.state === "blocked" ? "blocked" : e.state === "overridden" ? "overridden" : "any finish";
          const lw = label.length * 5.6 + 12;
          const lg = svg("g", { class: "dag-edge-label" });
          lg.append(svg("rect", { x: mx - lw / 2, y: my - 8, width: lw, height: 16, rx: 8 }));
          lg.append(svg("text", { x: mx, y: my + 3.5, "text-anchor": "middle" }, label));
          eg.append(lg);
        }
        edgesLayer.append(eg);
      }
      for (const [k, el] of nodeEls) {
        if (!g.nodes.has(k)) {
          el.remove();
          nodeEls.delete(k);
        }
      }
      const ordered = [...g.nodes.values()].sort((a, b) => Number(a.ghost) - Number(b.ghost) || urgency(a) - urgency(b));
      for (const n of ordered) {
        let el = nodeEls.get(n.key);
        if (!el) {
          el = svg("g", {});
          nodeEls.set(n.key, el);
          nodesLayer.append(el);
          el.classList.add("dag-enter");
        }
        renderNode(el, n);
      }
      const counts = new Map;
      for (const n of g.nodes.values())
        if (!n.ghost)
          counts.set(STATE_META[n.state].legend, (counts.get(STATE_META[n.state].legend) || 0) + 1);
      if (legendFocus && !counts.has(legendFocus))
        legendFocus = null;
      legend.innerHTML = TONE_LEGEND_ORDER.filter((l) => counts.has(l)).map((l) => {
        const tone = Object.values(STATE_META).find((m) => m.legend === l)?.tone || "muted";
        return `<button type="button" class="dag-chip tone-${tone}" data-dag-legend="${esc(l)}" aria-pressed="false"><i aria-hidden="true"></i>${esc(l)} <b>${counts.get(l)}</b></button>`;
      }).join("");
      const none = g.nodes.size === 0;
      empty.hidden = !loaded || !none;
      if (none) {
        empty.innerHTML = `<p>${esc(opts.emptyText || "Nothing unfinished. New runs and proposals appear here as they start.")}</p>`;
      }
      stage.classList.toggle("is-empty", none);
      const bounds = `${lay.width}x${lay.height}`;
      if (!userMoved && bounds !== lastBounds)
        fit(lastBounds !== "");
      lastBounds = bounds;
      if (selectedKey && !g.nodes.has(selectedKey))
        selectedKey = null;
      renderDetail();
      renderPanel();
      applyHighlight();
      requestAnimationFrame(() => {
        for (const el of nodeEls.values())
          el.classList.remove("dag-enter");
      });
    };
    const relItem = (k, edgeState, cond) => {
      const n = g.nodes.get(k);
      if (!n)
        return "";
      const meta = STATE_META[n.state];
      return `<li><button type="button" class="dag-rel tone-${meta.tone}" data-dag-select="${esc(k)}"><i aria-hidden="true"></i><span class="dag-rel-title">${esc(truncate(nodeSummary(n), 80))}</span><span class="dag-rel-meta">${esc(stateLabel(n))}${edgeState ? ` · <span class="dag-edge-chip e-${esc(edgeState)}">${esc(edgeState)}</span>` : ""}${cond === "on_any_finish" ? " · any finish" : ""}</span></button></li>`;
    };
    const renderDetail = () => {
      const n = selectedKey && !opts.livePanel ? g.nodes.get(selectedKey) : undefined;
      stage.classList.toggle("has-detail", !!n);
      if (!n) {
        detail.hidden = true;
        detail.innerHTML = "";
        return;
      }
      const meta = STATE_META[n.state];
      const st = stepText(n);
      const ups = g.edges.filter((e) => e.to === n.key);
      const downs = g.edges.filter((e) => e.from === n.key);
      const actions = [...opts.actions ? opts.actions(n) : []];
      const prim = primaryAction(n);
      if (actions.some((a) => a.primary))
        prim.primary = false;
      actions.push(prim);
      if (n.kind === "run" && prim.href && prim.href.endsWith("#reply"))
        actions.push({ label: "Open run", href: nodeHref(n) });
      const fullSummary = n.summary.trim();
      const titleText = n.title.trim() || fullSummary || "Untitled";
      const showSeparateSummary = !!fullSummary && fullSummary !== titleText;
      const lines = [];
      if (n.state === "queued" && n.queueReason)
        lines.push(`<p class="dag-d-line"><b>Why queued</b> ${esc(n.queueReason)}</p>`);
      if (n.activity)
        lines.push(`<p class="dag-d-line"><b>${n.state === "running" || n.state === "starting" ? "Now" : "Last report"}</b> ${esc(truncate(n.activity, 220))}</p>`);
      if (["ask", "signoff", "secret"].includes(n.state) && n.note)
        lines.push(`<blockquote class="dag-d-note">${esc(truncate(n.note, 360))}</blockquote>`);
      if (n.kind === "proposal" && n.note && n.note.trim() !== titleText && n.note.trim() !== fullSummary)
        lines.push(`<blockquote class="dag-d-note">${esc(truncate(n.note, 280))}</blockquote>`);
      if (n.error)
        lines.push(`<p class="dag-d-line dag-d-error">${esc(truncate(n.error, 220))}</p>`);
      detail.innerHTML = `
      <div class="dag-d-head">
        <span class="dag-badge tone-${meta.tone}"><i aria-hidden="true"></i>${esc(stateLabel(n))}</span>
        <button type="button" class="dag-btn dag-d-close" data-dag-close aria-label="Close details" title="Close (Esc)">×</button>
      </div>
      <h3 class="dag-d-title"${fullSummary && !showSeparateSummary ? " data-dag-summary" : ""}>${esc(titleText)}</h3>
      ${showSeparateSummary ? `<p class="dag-d-summary" data-dag-summary>${esc(fullSummary)}</p>` : ""}
      <p class="dag-d-meta">${[n.workflowName && esc(n.workflowName), n.host && `<code>${esc(n.host)}</code>`, n.repo && `<code title="${esc(n.repo)}">${esc(n.repo.replace(/\/+$/, "").split("/").pop() || "")}</code>`, n.kind === "proposal" ? "proposal" : ""].filter(Boolean).join(" · ")}</p>
      ${st ? `<p class="dag-d-step">${esc(st)}</p>` : ""}
      ${lines.join("")}
      ${ups.length ? `<div class="dag-d-rel"><h4>Waits on ${ups.length}</h4><ul>${ups.map((e) => relItem(e.from, e.state, e.condition)).join("")}</ul></div>` : ""}
      ${downs.length ? `<div class="dag-d-rel"><h4>Holds up ${downs.length}</h4><ul>${downs.map((e) => relItem(e.to, "", e.condition)).join("")}</ul></div>` : ""}
      <div class="dag-d-actions">${actions.map((a, i) => a.href ? `<a class="btn sm${a.primary ? " primary" : ""}" href="${esc(a.href)}" data-dag-action="${i}">${esc(a.label)}</a>` : `<button type="button" class="btn sm${a.primary ? " primary" : ""}" data-dag-action="${i}">${esc(a.label)}</button>`).join("")}</div>`;
      detail.hidden = false;
      for (const b of detail.querySelectorAll("[data-dag-action]")) {
        const a = actions[Number(b.dataset.dagAction)];
        if (a && a.run)
          b.addEventListener("click", (ev) => {
            ev.preventDefault();
            a.run?.();
          });
      }
    };
    const select = (key, center = false) => {
      const n = key ? g.nodes.get(key) : undefined;
      if (opts.livePanel && n && !openTarget(targetOf(n)))
        return;
      selectedKey = n ? n.key : null;
      renderDetail();
      applyHighlight();
      if (selectedKey && center) {
        const p = lay.pos.get(selectedKey);
        if (p) {
          const { w, h } = size();
          const sx = p.x * t.k + t.x, sy = p.y * t.k + t.y;
          if (sx < 0 || sy < 0 || sx + p.w * t.k > w || sy + p.h * t.k > h) {
            t = { ...t, x: w / 2 - (p.x + p.w / 2) * t.k, y: h / 2 - (p.y + p.h / 2) * t.k };
            userMoved = true;
            smooth();
            applyTransform();
          }
        }
      }
    };
    const unsent = () => {
      try {
        const doc = frameEl?.contentDocument;
        if (!doc)
          return false;
        const prefill = doc.getElementById("ask-prefill")?.dataset.prefillText ?? null;
        return [...doc.querySelectorAll("textarea, input[data-secret-id]")].some((i) => !!i.value.trim() && i.value !== prefill);
      } catch {
        return false;
      }
    };
    const mayLeave = () => !unsent() || confirm("Discard what you wrote in the open run?");
    const openTarget = (tg, force = false) => {
      if (!lp || !lpBody)
        return false;
      if (force || !openT || openT.key !== tg.key) {
        if (!force && !mayLeave())
          return false;
        openT = tg;
        openNode = g.nodes.get(tg.key) ?? null;
        frameEl?.remove();
        const f = document.createElement("iframe");
        f.className = "dag-lp-frame";
        f.title = `${tg.kind === "run" ? "Run" : "Proposal"} (live)`;
        f.setAttribute("src", `${pageOf(tg)}?embed=1${tg.hash}`);
        f.addEventListener("load", () => onFrameLoad(f));
        lpBody.append(f);
        frameEl = f;
      }
      lp.hidden = false;
      container.classList.add("dag-has-live");
      document.documentElement.classList.add("dag-live-open");
      renderPanel();
      requestAnimationFrame(() => revealBesidePanel(tg.key));
      return true;
    };
    const closePanel = () => {
      if (!openT || !lp)
        return;
      if (!mayLeave())
        return;
      openT = null;
      openNode = null;
      frameEl?.remove();
      frameEl = null;
      lp.hidden = true;
      container.classList.remove("dag-has-live");
      document.documentElement.classList.remove("dag-live-open");
      selectedKey = null;
      renderDetail();
      applyHighlight();
      stage.focus();
    };
    const openHref = (href) => {
      const tg = targetOfHref(href);
      if (!tg)
        return false;
      const n = g.nodes.get(tg.key);
      if (!openTarget(n && !tg.hash ? targetOf(n) : tg))
        return false;
      selectedKey = n ? n.key : null;
      applyHighlight();
      return true;
    };
    const onFrameLoad = (f) => {
      if (f !== frameEl)
        return;
      let u = null;
      try {
        u = new URL(f.contentWindow?.location.href || "");
      } catch {
        return;
      }
      if (!u || u.protocol === "about:")
        return;
      if (u.searchParams.get("embed") === "1") {
        if (!openNode)
          renderPanel();
        return;
      }
      const tg = targetOfHref(u.href);
      if (tg) {
        const n = g.nodes.get(tg.key);
        openTarget(n ? targetOf(n) : tg, true);
        selectedKey = n ? n.key : null;
        applyHighlight();
      } else {
        location.href = u.href;
      }
    };
    const revealBesidePanel = (key) => {
      const p = lay.pos.get(key);
      if (!p || !lp || lp.hidden)
        return;
      const sr = stage.getBoundingClientRect(), pr = lp.getBoundingClientRect();
      if (!sr.width || !pr.width)
        return;
      const room = Math.min(sr.width, pr.left - sr.left);
      if (room < 220)
        return;
      const sx = p.x * t.k + t.x, ex = sx + p.w * t.k;
      if (sx >= 8 && ex <= room - 8)
        return;
      t = { ...t, x: t.x + (room / 2 - (sx + ex) / 2) };
      userMoved = true;
      smooth();
      applyTransform();
    };
    const renderPanel = () => {
      if (!lp || !lpHead || !openT)
        return;
      const n = g.nodes.get(openT.key) ?? null;
      if (n)
        openNode = n;
      const frameTitle = (() => {
        try {
          return (frameEl?.contentDocument?.title || "").replace(/ · Intelligence$/, "");
        } catch {
          return "";
        }
      })();
      const shown = n || openNode;
      const meta = shown ? STATE_META[shown.state] : null;
      const badge = n && meta ? `<span class="dag-badge tone-${meta.tone}"><i aria-hidden="true"></i>${esc(stateLabel(n))}</span>` : `<span class="dag-badge tone-muted"><i aria-hidden="true"></i>Off the map</span>`;
      const title = shown ? shown.title.trim() || shown.summary.trim() || "Untitled" : frameTitle || (openT.kind === "run" ? "Run" : "Proposal");
      const st = shown ? stepText(shown) : "";
      const ups = n ? g.edges.filter((e) => e.to === n.key) : [];
      const downs = n ? g.edges.filter((e) => e.from === n.key) : [];
      lpHead.innerHTML = `
      <div class="dag-lp-bar">
        ${badge}
        <span class="dag-grow"></span>
        <a class="btn sm" data-dag-lp-full href="${esc(pageOf(openT))}" target="_top" title="Open its full page">Open full page ↗</a>
        <button type="button" class="dag-btn dag-lp-close" data-dag-lp-close aria-label="Close the run" title="Close (Esc)">×</button>
      </div>
      <h3 class="dag-lp-title">${esc(title)}</h3>
      ${shown ? `<p class="dag-d-meta">${[shown.workflowName && esc(shown.workflowName), shown.host && `<code>${esc(shown.host)}</code>`, st && esc(st)].filter(Boolean).join(" · ")}</p>` : ""}
      ${ups.length || downs.length ? `<div class="dag-lp-rels">
        ${ups.length ? `<div class="dag-lp-rel dag-d-rel"><h4>Waits on ${ups.length}</h4><ul>${ups.map((e) => relItem(e.from, e.state, e.condition)).join("")}</ul></div>` : ""}
        ${downs.length ? `<div class="dag-lp-rel dag-d-rel"><h4>Holds up ${downs.length}</h4><ul>${downs.map((e) => relItem(e.to, "", e.condition)).join("")}</ul></div>` : ""}
      </div>` : ""}`;
      lp.setAttribute("aria-label", `${openT.kind === "run" ? "Run" : "Proposal"}: ${title}`);
    };
    const onMessage = (e) => {
      if (!frameEl || e.origin !== location.origin || e.source !== frameEl.contentWindow)
        return;
      const d = e.data;
      if (!d || typeof d !== "object")
        return;
      if (d.type === "intelligence:open" && typeof d.href === "string")
        openHref(d.href);
      else if (d.type === "intelligence:close")
        closePanel();
    };
    if (lp)
      window.addEventListener("message", onMessage);
    lp?.addEventListener("keydown", (e) => {
      if (e.key === "Escape") {
        e.preventDefault();
        closePanel();
      }
    });
    const project = () => {
      g = full;
    };
    const refresh = () => {
      if (inflight)
        return inflight;
      inflight = (async () => {
        try {
          const [nr, er] = await Promise.all([fetchSQL(NODES_SQL), fetchSQL(EDGES_SQL)]);
          if (destroyed)
            return;
          full = buildGraph(rowsOf(nr), rowsOf(er));
          loaded = true;
          project();
          render();
          live.classList.remove("is-error");
          liveText.textContent = `Live · ${new Date().toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", second: "2-digit" })}`;
          const nodes = [...full.nodes.values()].filter((n) => !n.ghost);
          opts.onUpdate?.({
            count: nodes.length,
            needsYou: nodes.filter((n) => STATE_META[n.state].legend === "Needs you").length,
            graph: full
          });
        } catch (e) {
          if (destroyed)
            return;
          live.classList.add("is-error");
          liveText.textContent = `Could not refresh: ${e instanceof Error ? e.message : String(e)}`;
        } finally {
          inflight = null;
          if (again && !destroyed) {
            again = false;
            refresh();
          }
        }
      })();
      return inflight;
    };
    const onWake = () => {
      if (destroyed || wakeTimer)
        return;
      wakeTimer = setTimeout(() => {
        wakeTimer = null;
        if (document.hidden) {
          staleWhileHidden = true;
          return;
        }
        if (inflight)
          again = true;
        else
          refresh();
      }, opts.wakeDelayMs ?? 150);
    };
    let staleWhileHidden = false;
    const onVisible = () => {
      if (!document.hidden && staleWhileHidden) {
        staleWhileHidden = false;
        refresh();
      }
    };
    document.addEventListener("visibilitychange", onVisible);
    const schedule = () => {
      if (destroyed)
        return;
      const base = typeof opts.pollMs === "function" ? opts.pollMs() : opts.pollMs ?? 5000;
      if (!base)
        return;
      const ms = streaming ? Math.max(base, opts.livePollMs ?? 30000) : base;
      timer = setTimeout(async () => {
        if (!document.hidden)
          await refresh();
        else
          staleWhileHidden = true;
        schedule();
      }, ms);
    };
    const keyOfTarget = (target) => {
      const el = target?.closest?.(".dag-node");
      return el?.dataset.key || null;
    };
    container.addEventListener("click", (e) => {
      const target = e.target;
      const zoom = target.closest("[data-dag-zoom]");
      if (zoom) {
        const z = zoom.dataset.dagZoom;
        if (z === "in")
          zoomBy(1.25);
        else if (z === "out")
          zoomBy(0.8);
        else {
          userMoved = false;
          fit();
        }
        return;
      }
      const exp = target.closest("[data-dag-expand]");
      if (exp) {
        const on = !container.classList.contains("dag-expanded");
        container.classList.toggle("dag-expanded", on);
        exp.setAttribute("aria-pressed", String(on));
        exp.textContent = on ? "⤡" : "⤢";
        document.documentElement.classList.toggle("dag-lock", on);
        userMoved = false;
        setTimeout(() => fit(), 30);
        return;
      }
      const lg = target.closest("[data-dag-legend]");
      if (lg) {
        legendFocus = legendFocus === lg.dataset.dagLegend ? null : lg.dataset.dagLegend || null;
        applyHighlight();
        return;
      }
      const rel = target.closest("[data-dag-select]");
      if (rel) {
        select(rel.dataset.dagSelect || null, true);
        return;
      }
      if (target.closest("[data-dag-close]")) {
        select(null);
        stage.focus();
        return;
      }
      if (target.closest("[data-dag-lp-close]")) {
        closePanel();
        return;
      }
      const k = keyOfTarget(target);
      if (k && !dragMoved)
        select(k === selectedKey && !opts.livePanel ? null : k);
    });
    nodesLayer.addEventListener("pointerover", (e) => {
      const k = keyOfTarget(e.target);
      if (k !== hoverKey && !pointers.size) {
        hoverKey = k;
        applyHighlight();
      }
    });
    nodesLayer.addEventListener("pointerout", (e) => {
      const to = keyOfTarget(e.relatedTarget);
      if (to !== hoverKey) {
        hoverKey = to;
        applyHighlight();
      }
    });
    nodesLayer.addEventListener("focusin", (e) => {
      hoverKey = keyOfTarget(e.target);
      applyHighlight();
    });
    nodesLayer.addEventListener("focusout", () => {
      hoverKey = null;
      applyHighlight();
    });
    stage.addEventListener("keydown", (e) => {
      const k = keyOfTarget(e.target);
      if (k && (e.key === "Enter" || e.key === " ")) {
        e.preventDefault();
        select(k === selectedKey && !opts.livePanel ? null : k, true);
        return;
      }
      if (e.key === "Escape" && openT) {
        e.preventDefault();
        e.stopPropagation();
        legendFocus = null;
        closePanel();
        return;
      }
      if (e.key === "Escape" && (selectedKey || legendFocus)) {
        e.preventDefault();
        e.stopPropagation();
        selectedKey = null;
        legendFocus = null;
        renderDetail();
        applyHighlight();
        return;
      }
      if (e.target.closest(".dag-detail"))
        return;
      const { w, h } = size();
      const pan = (dx, dy) => {
        t = { ...t, x: t.x + dx, y: t.y + dy };
        userMoved = true;
        smooth();
        applyTransform();
      };
      switch (e.key) {
        case "+":
        case "=":
          e.preventDefault();
          smooth();
          zoomAt(1.25, w / 2, h / 2);
          break;
        case "-":
        case "_":
          e.preventDefault();
          smooth();
          zoomAt(0.8, w / 2, h / 2);
          break;
        case "0":
          e.preventDefault();
          userMoved = false;
          fit();
          break;
        case "ArrowLeft":
          if (!k) {
            e.preventDefault();
            pan(60, 0);
          }
          break;
        case "ArrowRight":
          if (!k) {
            e.preventDefault();
            pan(-60, 0);
          }
          break;
        case "ArrowUp":
          if (!k) {
            e.preventDefault();
            pan(0, 60);
          }
          break;
        case "ArrowDown":
          if (!k) {
            e.preventDefault();
            pan(0, -60);
          }
          break;
      }
    });
    const pointers = new Map;
    let dragMoved = false;
    let pinch = null;
    let start = null;
    const local = (e) => {
      const r = stage.getBoundingClientRect();
      return { x: e.clientX - r.left, y: e.clientY - r.top };
    };
    const rebase = () => {
      const ps = [...pointers.values()];
      start = null;
      pinch = null;
      if (ps.length === 1) {
        const [p] = ps;
        start = { x: p.x, y: p.y, tx: t.x, ty: t.y };
      } else if (ps.length >= 2) {
        const [a, b] = ps;
        pinch = { d: Math.hypot(a.x - b.x, a.y - b.y) || 1, k: t.k };
      }
    };
    stage.addEventListener("pointerdown", (e) => {
      if (e.target.closest(".dag-detail, .dag-empty button"))
        return;
      if (e.button !== undefined && e.button !== 0)
        return;
      pointers.set(e.pointerId, local(e));
      if (pointers.size === 1)
        dragMoved = false;
      rebase();
    });
    stage.addEventListener("pointermove", (e) => {
      if (!pointers.has(e.pointerId))
        return;
      pointers.set(e.pointerId, local(e));
      if (pointers.size >= 2 && pinch) {
        const [a, b] = [...pointers.values()];
        const d = Math.hypot(a.x - b.x, a.y - b.y) || 1;
        zoomAt(pinch.k * d / pinch.d / t.k, (a.x + b.x) / 2, (a.y + b.y) / 2);
        dragMoved = true;
        return;
      }
      if (!start)
        return;
      const p = local(e);
      const dx = p.x - start.x, dy = p.y - start.y;
      if (!dragMoved && Math.hypot(dx, dy) < 4)
        return;
      if (!dragMoved) {
        dragMoved = true;
        stage.classList.add("is-panning");
        try {
          stage.setPointerCapture(e.pointerId);
        } catch {}
      }
      t = { ...t, x: start.tx + dx, y: start.ty + dy };
      userMoved = true;
      applyTransform();
    });
    const end = (e) => {
      if (!pointers.has(e.pointerId))
        return;
      pointers.delete(e.pointerId);
      rebase();
      if (!pointers.size) {
        const wasDrag = dragMoved;
        stage.classList.remove("is-panning");
        if (!wasDrag && e.type === "pointerup" && !keyOfTarget(e.target) && !e.target.closest?.(".dag-detail, .dag-empty")) {
          if (openT) {
            if (legendFocus) {
              legendFocus = null;
              applyHighlight();
            }
          } else if (selectedKey || legendFocus) {
            selectedKey = null;
            legendFocus = null;
            renderDetail();
            applyHighlight();
          }
        }
        setTimeout(() => {
          dragMoved = false;
        }, 0);
      }
    };
    stage.addEventListener("pointerup", end);
    stage.addEventListener("pointercancel", end);
    stage.addEventListener("wheel", (e) => {
      if (e.target.closest(".dag-detail"))
        return;
      const zoom = e.ctrlKey || e.metaKey;
      if (!zoom && !opts.wheelPan)
        return;
      e.preventDefault();
      const r = stage.getBoundingClientRect();
      if (zoom)
        zoomAt(Math.exp(-e.deltaY * 0.01), e.clientX - r.left, e.clientY - r.top);
      else {
        t = { ...t, x: t.x - e.deltaX, y: t.y - e.deltaY };
        userMoved = true;
        applyTransform();
      }
    }, { passive: false });
    let resizeObs = null;
    if (typeof ResizeObserver !== "undefined") {
      resizeObs = new ResizeObserver(() => {
        if (!userMoved && loaded)
          fit(false);
      });
      resizeObs.observe(stage);
    }
    const ctl = {
      refresh,
      select: (k) => select(k, true),
      selected: () => selectedKey,
      fit: (animate = true) => {
        userMoved = false;
        fit(animate);
      },
      zoomBy,
      transform: () => ({ ...t }),
      graph: () => g,
      opened: () => openT?.key ?? null,
      openHref,
      close: closePanel,
      destroy() {
        destroyed = true;
        if (timer)
          clearTimeout(timer);
        if (wakeTimer)
          clearTimeout(wakeTimer);
        wakeSource?.close();
        window.removeEventListener("message", onMessage);
        document.removeEventListener("visibilitychange", onVisible);
        resizeObs?.disconnect();
        document.documentElement.classList.remove("dag-lock", "dag-live-open");
      }
    };
    applyTransform();
    refresh().then(schedule);
    const wakeSource = opts.wake?.(onWake, (on) => {
      if (destroyed)
        return;
      const was = streaming;
      streaming = on;
      live.classList.toggle("is-streaming", on);
      live.title = on ? "Updates the moment anything changes" : "Reconnecting; checking every few seconds";
      if (on && !was)
        onWake();
      if (!on && was && timer) {
        clearTimeout(timer);
        schedule();
      }
    }) ?? null;
    return ctl;
  }
  var mounts = 0;

  // internal/web/ts/workflow_dag.ts
  var COLLAPSE_KEY = "workflow-map-collapsed";
  function autoMount() {
    for (const el of document.querySelectorAll("[data-workflow-dag]")) {
      if (el.dataset.dagMounted)
        continue;
      el.dataset.dagMounted = "1";
      const section = el.closest("section") || document.body;
      const count = section.querySelector("[data-dag-count]");
      const needs = section.querySelector("[data-dag-needs]");
      const toggle = section.querySelector("[data-dag-toggle]");
      let ctl = null;
      const start = () => {
        if (ctl)
          return;
        ctl = mountDag(el, {
          pollMs: Number(el.dataset.dagPoll || 5000),
          expandable: el.dataset.dagExpandable !== "false",
          livePanel: el.dataset.dagLivePanel !== undefined,
          wake: el.dataset.dagStream && typeof EventSource !== "undefined" ? mapStream(el.dataset.dagStream) : undefined,
          onUpdate: (u) => {
            if (count)
              count.textContent = String(u.count);
            if (needs) {
              needs.hidden = u.needsYou === 0;
              needs.textContent = `${u.needsYou} need${u.needsYou === 1 ? "s" : ""} you`;
            }
          }
        });
      };
      if (toggle) {
        const set = (collapsed) => {
          el.hidden = collapsed;
          toggle.setAttribute("aria-expanded", String(!collapsed));
          toggle.textContent = collapsed ? "Show map" : "Hide map";
          try {
            localStorage.setItem(COLLAPSE_KEY, collapsed ? "1" : "");
          } catch {}
          if (!collapsed) {
            start();
            setTimeout(() => ctl?.fit(false), 0);
          }
        };
        let collapsed = false;
        try {
          collapsed = localStorage.getItem(COLLAPSE_KEY) === "1";
        } catch {}
        toggle.addEventListener("click", () => set(!el.hidden));
        set(collapsed);
        if (collapsed) {
          fetchCount(count, needs);
        }
      } else {
        start();
      }
    }
  }
  function mapStream(url) {
    return (onWake, onLive) => {
      const s = openSSEStream(url, {
        events: ["ready", "changed"],
        on: {
          ready: () => onLive(true),
          changed: () => onWake()
        },
        onError: () => onLive(false)
      });
      return { close: () => s.close() };
    };
  }
  async function fetchCount(count, needs) {
    try {
      const rows = await querySQLRows("SELECT state FROM workflow_graph_nodes", { limit: 2000 });
      if (count)
        count.textContent = String(rows.length);
      const n = rows.filter((row) => STATE_META[String(row[0])]?.legend === "Needs you").length;
      if (needs) {
        needs.hidden = n === 0;
        needs.textContent = `${n} need${n === 1 ? "s" : ""} you`;
      }
    } catch {}
  }
  if (document.readyState === "loading")
    document.addEventListener("DOMContentLoaded", autoMount);
  else
    autoMount();
})();
