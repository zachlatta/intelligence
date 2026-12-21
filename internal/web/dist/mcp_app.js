(() => {
  // internal/web/ts/mcp_app.ts
  var APP_PROTOCOL = "2026-01-26";
  var UUID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;
  var FINISHED_RUN = new Set(["succeeded", "failed", "canceled"]);
  var POLL_STEPS = [[2 * 60000, 3000], [15 * 60000, 1e4], [60 * 60000, 30000]];
  var EMBED_READY_TIMEOUT_MS = 5000;
  var state = {
    args: {},
    toolError: "",
    target: null,
    details: null,
    prefill: null,
    status: null,
    readError: "",
    checkedAt: null,
    polling: false,
    unfamiliar: []
  };
  var host = window.parent;
  var nextID = 1;
  var pending = new Map;
  var pollTimer;
  var pollStarted = 0;
  var tornDown = false;
  var lastHeight = -1;
  var lastRender = "";
  var expanded = new Set;
  var footEl = null;
  var chatFor = "";
  var embedFor = "";
  var embedFrame = null;
  var embedState = "idle";
  var embedTimer;
  var currentTheme = "";
  var initialized = false;
  var CARD_TOOLS = ["propose_mutation", "workflow_prefill", "show_agent_token", "show_proposal", "show_schedule", "show_signoff"];
  var toolPrefix = "";
  function prefixOf(name) {
    for (const t of CARD_TOOLS) {
      if (name.endsWith(t) && /^[A-Za-z0-9_.:\/-]*$/.test(name.slice(0, -t.length)))
        return name.slice(0, -t.length);
    }
    return "";
  }
  function safeOrigin(raw) {
    try {
      const u = new URL(raw);
      return u.protocol === "https:" || u.protocol === "http:" ? u.origin : "";
    } catch {
      return "";
    }
  }
  var EMBED_ORIGIN = safeOrigin(document.getElementById("app")?.dataset.embedOrigin ?? "");
  function isObj(v) {
    return typeof v === "object" && v !== null && !Array.isArray(v);
  }
  function str(v) {
    if (v === null || v === undefined)
      return "";
    return typeof v === "string" ? v : String(v);
  }
  function post(msg) {
    host.postMessage(msg, "*");
  }
  function request(method, params) {
    const id = nextID++;
    return new Promise((resolve, reject) => {
      pending.set(id, { resolve, reject });
      post({ jsonrpc: "2.0", id, method, params });
    });
  }
  function notify(method, params) {
    post({ jsonrpc: "2.0", method, params });
  }
  window.addEventListener("message", (ev) => {
    if (embedFrame && EMBED_ORIGIN && ev.source === embedFrame.contentWindow) {
      if (ev.origin === EMBED_ORIGIN) {
        onEmbedMessage(ev.data);
        return;
      }
      if (ev.origin === "null" && (window.origin === "null" || isObj(ev.data) && ev.data.type === "intelligence:embed-unavailable")) {
        onEmbedMessage(ev.data);
        return;
      }
      return;
    }
    if (ev.source !== host)
      return;
    const msg = ev.data;
    if (!isObj(msg) || msg.jsonrpc !== "2.0")
      return;
    const id = msg.id;
    const method = typeof msg.method === "string" ? msg.method : "";
    if (!method && typeof id === "number") {
      const p = pending.get(id);
      if (!p)
        return;
      pending.delete(id);
      if (isObj(msg.error))
        p.reject(new Error(str(msg.error.message) || "host error"));
      else
        p.resolve(msg.result === undefined ? null : msg.result);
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
        if (id !== undefined)
          post({ jsonrpc: "2.0", id, result: {} });
        return;
    }
    if (id !== undefined && method)
      post({ jsonrpc: "2.0", id, error: { code: -32601, message: "method not found" } });
  });
  function applyHostContext(ctx) {
    const root = document.documentElement;
    const info = isObj(ctx.toolInfo) ? ctx.toolInfo : {};
    const tool = isObj(info.tool) ? info.tool : {};
    if (typeof tool.name === "string")
      toolPrefix = prefixOf(tool.name);
    if (ctx.theme === "dark" || ctx.theme === "light") {
      currentTheme = ctx.theme;
      root.dataset.theme = ctx.theme;
      root.style.colorScheme = ctx.theme;
      if (embedFrame?.contentWindow && EMBED_ORIGIN) {
        embedFrame.contentWindow.postMessage({ type: "intelligence:embed-theme", theme: currentTheme }, window.origin === "null" ? "*" : EMBED_ORIGIN);
      }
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
  function onToolResult(result) {
    state.target = null;
    state.toolError = "";
    state.unfamiliar = [];
    if (result.isError === true) {
      const content = Array.isArray(result.content) ? result.content : [];
      const text = content.map((c) => isObj(c) && c.type === "text" ? str(c.text) : "").join(`
`).trim();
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
      loadDetails().then(() => schedulePoll());
    }
  }
  function uuidOr(v) {
    const s = str(v);
    return UUID_RE.test(s) ? s : "";
  }
  function safeURL(raw) {
    try {
      const u = new URL(raw);
      return u.protocol === "https:" || u.protocol === "http:" ? u.href : "";
    } catch {
      return "";
    }
  }
  function safeEmbedURL(raw, id, panel = "workflow-proposals") {
    if (!raw || !EMBED_ORIGIN)
      return "";
    try {
      const u = new URL(raw);
      if (u.protocol !== "https:" && u.protocol !== "http:")
        return "";
      if (u.origin !== EMBED_ORIGIN)
        return "";
      if (u.pathname !== `/embed/${panel}/` + id)
        return "";
      if (!u.searchParams.get("token"))
        return "";
      return u.href;
    } catch {
      return "";
    }
  }
  async function query(sql) {
    const res = await request("tools/call", { name: toolPrefix + "query", arguments: { query: sql, limit: 5 } });
    if (!isObj(res))
      throw new Error("no result");
    if (res.isError === true) {
      const content = Array.isArray(res.content) ? res.content : [];
      throw new Error(content.map((c) => isObj(c) ? str(c.text) : "").join(" ").trim() || "query failed");
    }
    const sc = isObj(res.structuredContent) ? res.structuredContent : {};
    const cols = Array.isArray(sc.columns) ? sc.columns.map((c) => isObj(c) ? str(c.name) : "") : [];
    const rows = Array.isArray(sc.rows) ? sc.rows : [];
    return rows.map((r) => {
      const row = {};
      if (Array.isArray(r))
        cols.forEach((name, i) => row[name] = r[i] ?? null);
      return row;
    });
  }
  var PROPOSAL_DETAILS_SQL = `SELECT /* mcp-app:proposal-details */ p.id, p.operation, p.summary, p.input, p.host, p.repo,
       p.proposer, p.expires_at, p.effective_status, p.reject_reason, p.decided_at, p.started_run_id,
       r.status AS run_status,
       p.bot_id, p.bot_slug, p.bot_name,
       coalesce(nullif(p.bot_name, ''), p.proposed_state->>'name', p.before_state->>'name', w.name) AS workflow_name,
       p.proposed_state->'definition'->>'host' AS workflow_host,
       CASE WHEN p.before_state IS NULL THEN NULL
            WHEN p.operation LIKE 'bot_%' THEN p.before_state - 'updatedAt'
            ELSE jsonb_build_object('name', p.before_state->'name',
              'description', p.before_state->'description', 'definition', p.before_state->'definition') END AS before_doc,
       CASE WHEN p.proposed_state IS NULL THEN NULL
            WHEN p.operation LIKE 'bot_%' THEN p.proposed_state - 'updatedAt'
            ELSE jsonb_build_object('name', p.proposed_state->'name',
              'description', p.proposed_state->'description', 'definition', p.proposed_state->'definition') END AS proposed_doc
FROM workflow_proposal_status p
LEFT JOIN workflows w ON w.id = p.workflow_id
LEFT JOIN workflow_runs r ON r.id = p.started_run_id
WHERE p.id = '$ID' LIMIT 1`;
  var PROPOSAL_STATUS_SQL = `SELECT /* mcp-app:proposal-status */ p.id, p.operation, p.effective_status, p.reject_reason,
       p.decided_at, p.started_run_id, r.status AS run_status
FROM workflow_proposal_status p
LEFT JOIN workflow_runs r ON r.id = p.started_run_id
WHERE p.id = '$ID' LIMIT 1`;
  var RUN_SQL = `SELECT /* mcp-app:run */ r.id, coalesce(nullif(r.task_summary, ''), r.title) AS title, r.host,
       r.requested_repo, w.name AS workflow_name, v.definition->'steps'->r.step->>'title' AS step_title,
       r.requested_at, r.status, r.note, r.error, r.answer_expected
FROM workflow_runs r
LEFT JOIN workflows w ON w.id = r.workflow_id
LEFT JOIN workflow_versions v ON v.workflow_id = r.workflow_id AND v.version = r.version
WHERE r.id = '$ID' LIMIT 1`;
  var SIGNOFF_SQL = `SELECT /* mcp-app:signoff */ r.id, coalesce(nullif(r.task_summary, ''), r.title) AS title, r.host,
       coalesce(nullif(r.repo, ''), r.requested_repo) AS repo, r.runtime, w.name AS workflow_name, r.step,
       v.definition->'steps'->r.step->>'title' AS step_title, v.definition->'steps'->r.step->>'kind' AS step_kind,
       coalesce((v.definition->'steps'->r.step->>'requireHumanSignoff')::boolean, false) AS require_human,
       r.status, r.error,
       (SELECT e.id FROM workflow_run_events e WHERE e.run_id = r.id AND e.kind = 'ask' AND e.step = r.step
          AND e.id > (SELECT coalesce(max(x.id), 0) FROM workflow_run_events x WHERE x.run_id = r.id AND x.to_step = r.step)
        ORDER BY e.id DESC LIMIT 1) AS ask_event_id,
       a.text AS ask_text, a.at AS asked_at,
       (SELECT count(*) FROM workflow_run_secrets s WHERE s.run_id = r.id AND s.ask_event_id = a.id AND s.status = 'pending') AS secrets_pending,
       (SELECT jsonb_build_object('decision', sr.decision, 'reasons', sr.reasons, 'files', coalesce(jsonb_array_length(sr.files), 0))
          FROM signoff_reviews sr WHERE sr.run_id = r.id AND sr.step = a.step AND sr.created_at <= a.at
         ORDER BY sr.id DESC LIMIT 1) AS review
FROM workflow_runs r
LEFT JOIN workflows w ON w.id = r.workflow_id
LEFT JOIN workflow_versions v ON v.workflow_id = r.workflow_id AND v.version = r.version
LEFT JOIN workflow_run_events a ON a.id = $ASK AND a.run_id = r.id AND a.kind = 'ask'
WHERE r.id = '$ID' LIMIT 1`;
  var PREFILL_SQL = `SELECT /* mcp-app:prefill */ id, target_kind, recommendation, note, summary, input, reply_text,
       repo, host, status, active, created_by
FROM workflow_prefills WHERE id = '$ID' LIMIT 1`;
  var PROPOSAL_PREFILL_SQL = `SELECT /* mcp-app:proposal-prefill */ id, target_kind, recommendation, note, summary, input,
       reply_text, repo, host, status, active, created_by
FROM workflow_prefills WHERE proposal_id = '$ID' AND target_kind = 'proposal' AND active
ORDER BY created_at DESC, id LIMIT 1`;
  var SCHEDULE_SQL = `SELECT /* mcp-app:schedule */ s.id, s.name, s.status, s.approved_at, w.name AS workflow_name,
       s.cron, s.timezone, s.every_seconds, s.run_at, s.host, s.repo, s.input, s.overlap, s.max_runs,
       s.expires_at, s.next_fire_at, s.created_by, s.updated_by, s.source, s.end_reason
FROM workflow_schedules s
LEFT JOIN workflows w ON w.id = s.workflow_id
WHERE s.id = '$ID' LIMIT 1`;
  var AGENT_TOKEN_SQL = `SELECT /* mcp-app:agent-token */ to_jsonb(t) AS request,
       (SELECT w.name FROM workflows w WHERE t.requested_scope = 'workflow' AND w.id::text = t.requested_scope_value) AS requested_workflow_name,
       (SELECT coalesce(nullif(r.task_summary, ''), r.title) FROM workflow_runs r
         WHERE t.requested_scope = 'run' AND r.id::text = t.requested_scope_value) AS requested_run_title,
       (SELECT w.name FROM workflows w WHERE t.scope = 'workflow' AND w.id::text = t.scope_value) AS workflow_name,
       (SELECT coalesce(nullif(r.task_summary, ''), r.title) FROM workflow_runs r
         WHERE t.scope = 'run' AND r.id::text = t.scope_value) AS run_title,
       (SELECT coalesce(jsonb_agg(jsonb_build_object('id', w.workflow_id, 'name', w.workflow_name, 'deleted', w.workflow_deleted,
               'requested', w.requested, 'granted', w.granted, 'project', w.project, 'host', w.workflow_host,
               'runtime', w.workflow_runtime) ORDER BY lower(w.workflow_name), w.workflow_id), '[]'::jsonb)
         FROM agent_approval_token_workflows w WHERE w.token_id = t.id) AS workflows
FROM agent_approval_token_status t
WHERE t.id = '$ID' LIMIT 1`;
  var AGENT_TOKEN_FIELDS = new Set([
    "account_id",
    "actions",
    "active",
    "claimed_at",
    "created_at",
    "decided_at",
    "decided_by",
    "decided_via",
    "decision_note",
    "effective_status",
    "expires_at",
    "id",
    "last_used_at",
    "reason",
    "request_expires_at",
    "launch_repos",
    "requested_actions",
    "requested_agent_id",
    "requested_host",
    "requested_launch_repos",
    "requested_scope",
    "requested_scope_value",
    "requested_ttl_seconds",
    "requested_workflow_ids",
    "revoke_reason",
    "revoked_at",
    "revoked_by",
    "scope",
    "scope_value",
    "status",
    "token_prefix",
    "ttl_seconds",
    "use_count",
    "workflow_ids",
    "bot_id",
    "bot_name",
    "bot_slug"
  ]);
  var AGENT_TOKEN_SCOPES = new Set(["all", "repo", "workflow", "workflows", "run"]);
  var AGENT_TOKEN_ACTIONS = {
    approve: "Approve a waiting run’s sign-off step",
    deny: "Deny what a waiting run asked (an ask or a sign-off)",
    input: "Reply to a run’s ask, or send a live run more input",
    launch: "Launch a run of a selected workflow (Factory Task included) with its input, in its project",
    create: "Create a new workflow or non-primary bot (never starts a run, turns on a trigger or changes a default)",
    "proposal-approve": "Riskier: approve pending run proposals in scope on your behalf (never its own or edited proposals)",
    "proposal-reject": "Reject pending proposals in scope with a recorded reason",
    "proposal-edit": "Edit a pending proposal’s summary, input, repo, or proposed state as a new revision (resets any prior approval)",
    "proposal-withdraw": "Withdraw any pending proposal in scope (not only its own) with a recorded reason",
    "proposal-approve-privileged": "High risk: also approve proposals that create or change workflows, bots, schedules, secrets, or tokens",
    bot_edit: "Edit any bot’s model/model group, runtime, primary flag, PDW capabilities, role, status, notify policy, files and routines (requires scope all)",
    bot_delete: "Archive/delete any bot (requires scope all)"
  };
  var AGENT_TOKEN_RUN_ACTIONS = ["approve", "deny", "input"];
  var AGENT_TOKEN_ENDED = new Set(["denied", "request_expired", "expired", "revoked"]);
  function emptyValue(v) {
    if (v === null || v === undefined || v === false || v === 0 || v === "")
      return true;
    if (Array.isArray(v))
      return v.length === 0;
    return isObj(v) && Object.keys(v).length === 0;
  }
  function strings(v) {
    return Array.isArray(v) ? v.map((x) => str(x)) : [];
  }
  function agentTokenRow(row) {
    let req = row.request;
    if (typeof req === "string") {
      try {
        req = JSON.parse(req);
      } catch {
        req = null;
      }
    }
    if (!isObj(req))
      return [{}, ["an unreadable request"]];
    const unknown = [];
    for (const [k, v] of Object.entries(req)) {
      if (!AGENT_TOKEN_FIELDS.has(k) && !emptyValue(v))
        unknown.push(k);
    }
    for (const k of ["requested_scope", "scope"]) {
      const v = str(req[k]);
      if (v && !AGENT_TOKEN_SCOPES.has(v))
        unknown.push("scope " + v);
    }
    for (const a of [...strings(req.requested_actions), ...strings(req.actions)]) {
      if (!(a in AGENT_TOKEN_ACTIONS) && !unknown.includes("action " + a))
        unknown.push("action " + a);
    }
    const out = { ...req };
    for (const k of ["requested_workflow_name", "requested_run_title", "workflow_name", "run_title"])
      out[k] = row[k] ?? null;
    let wfs = row.workflows;
    if (typeof wfs === "string") {
      try {
        wfs = JSON.parse(wfs);
      } catch {
        wfs = null;
      }
    }
    out.workflows = Array.isArray(wfs) ? wfs : [];
    return [out, unknown.sort()];
  }
  function projectReach(w) {
    let p = w.project;
    if (typeof p === "string") {
      try {
        p = JSON.parse(p);
      } catch {
        p = null;
      }
    }
    if (!isObj(p))
      return ["unknown project", false];
    switch (str(p.mode)) {
      case "fixed":
        return ["fixed: " + str(p.directory), false];
      case "map": {
        const dirs = [];
        for (const r of Array.isArray(p.routes) ? p.routes : []) {
          if (!isObj(r))
            continue;
          const d = str(r.directory) + (str(r.slug) ? " (" + str(r.slug) + ")" : "");
          if (!dirs.includes(d))
            dirs.push(d);
        }
        return ["routes: " + dirs.join(", "), false];
      }
      case "match":
        if (str(w.runtime) === "container" || !str(w.host))
          return ["match: any repository the agent names (or the one its finder picks)", true];
        return ["match: any repository host " + str(w.host) + " reports that the agent names (or the one its finder picks)", true];
    }
    return ["project mode " + str(p.mode), false];
  }
  function agentTokenWorkflows(d, granted, launch, repos) {
    const lines = [];
    const open = [];
    for (const w of Array.isArray(d.workflows) ? d.workflows : []) {
      if (!isObj(w) || w[granted ? "granted" : "requested"] !== true)
        continue;
      const [reach, any] = projectReach(w);
      const name = str(w.name) || "(no name)";
      lines.push(name + (w.deleted === true ? " (deleted)" : "") + " (" + str(w.id) + `)
  ` + reach + (launch && any && !repos.length ? " · any repository" : ""));
      if (launch && any && !repos.length)
        open.push(name);
    }
    return { text: lines.join(`
`), open };
  }
  function agentTokenLaunchText(actions, repos) {
    if (!actions.includes("launch"))
      return "";
    if (!repos.length)
      return "Each workflow’s project, as listed";
    const run = actions.filter((a) => AGENT_TOKEN_RUN_ACTIONS.includes(a));
    return "Only " + repos.join(", ") + " (this restricts launches only" + (run.length ? ": " + run.join(", ") + " cover those workflows’ runs in any repository" : "") + ")";
  }
  function agentTokenGrantFields(parent, d, scope, actions, repos, granted) {
    const launch = actions.includes("launch");
    if (scope !== "workflows" && !launch)
      return;
    const { text, open } = agentTokenWorkflows(d, granted, launch, repos);
    block(parent, granted ? "Granted workflows" : "Workflows", text, "prose");
    field(parent, "Launch in", agentTokenLaunchText(actions, repos));
    if (open.length) {
      const warn = el("p", "error", "With no launch repositories set, the agent may launch " + open.join(", ") + " in any repository the host reports, of its own choosing.");
      warn.dataset.openLaunch = "";
      parent.append(warn);
    }
  }
  function ttlText(secs) {
    if (!Number.isFinite(secs) || secs <= 0)
      return "";
    const plural = (n, unit) => n + " " + unit + (n === 1 ? "" : "s");
    if (secs % 86400 === 0)
      return plural(secs / 86400, "day");
    if (secs % 3600 === 0)
      return plural(secs / 3600, "hour");
    if (secs % 60 === 0)
      return plural(secs / 60, "minute");
    return plural(secs, "second");
  }
  function agentTokenScopeText(scope, value, name) {
    switch (scope) {
      case "all":
        return "Every run in this account";
      case "repo":
        return "One repository: " + value;
      case "workflow":
        return "One workflow: " + (name ? name + " (" + value + ")" : value);
      case "workflows":
        return "Selected workflows (listed below)";
      case "run":
        return "One run: " + (name ? name + " (" + value + ")" : value);
    }
    return scope + (value ? ": " + value : "");
  }
  function agentTokenActionsText(actions) {
    return actions.map((a) => a + ": " + (AGENT_TOKEN_ACTIONS[a] ?? "a permission this card does not know")).join(`
`);
  }
  function when(v) {
    const raw = str(v);
    if (!raw)
      return "";
    const d = new Date(raw);
    return Number.isNaN(d.getTime()) ? raw : d.toLocaleString();
  }
  function sql(template, id) {
    if (!UUID_RE.test(id))
      throw new Error("not a UUID: " + id);
    return template.replace("$ID", id);
  }
  function proposalSQL(id, full) {
    return sql(full ? PROPOSAL_DETAILS_SQL : PROPOSAL_STATUS_SQL, id);
  }
  function runSQL(id) {
    return sql(RUN_SQL, id);
  }
  function targetSQL(t, full) {
    switch (t.kind) {
      case "proposal":
        return proposalSQL(t.id, full);
      case "schedule":
        return sql(SCHEDULE_SQL, t.id);
      case "ask":
        return runSQL(t.id);
      case "agent_token":
        return sql(AGENT_TOKEN_SQL, t.id);
      case "signoff": {
        if (!Number.isSafeInteger(t.ask) || t.ask < 0)
          throw new Error("not an ask id");
        return sql(SIGNOFF_SQL, t.id).replace("$ASK", String(t.ask));
      }
    }
  }
  function signoffWaits(t, s) {
    const st = str(s.status);
    return t.ask > 0 && str(s.ask_event_id) === String(t.ask) && (st === "waiting" || st === "parked_signoff");
  }
  function signoffKind(d) {
    if (str(d.runtime) === "container" || str(d.status) === "parked_signoff")
      return "parked";
    return d.require_human === true || str(d.require_human) === "true" ? "required" : "ordinary";
  }
  function readRow(t, row) {
    if (!row)
      return null;
    if (t.kind !== "agent_token")
      return row;
    const [flat, unknown] = agentTokenRow(row);
    state.unfamiliar = unknown;
    return flat;
  }
  function scheduleNeedsApproval(s) {
    const st = str(s.status);
    return st === "pending_approval" || st === "paused" && !s.approved_at;
  }
  var CRON_DAYS = {
    "*": "daily",
    "1-5": "weekdays",
    "0,6": "weekends",
    "6,0": "weekends",
    "0": "Sundays",
    "7": "Sundays",
    "1": "Mondays",
    "2": "Tuesdays",
    "3": "Wednesdays",
    "4": "Thursdays",
    "5": "Fridays",
    "6": "Saturdays"
  };
  function cadenceText(s) {
    if (str(s.run_at)) {
      const at = new Date(str(s.run_at));
      return "once at " + (Number.isNaN(at.getTime()) ? str(s.run_at) : at.toLocaleString());
    }
    if (s.every_seconds !== null && s.every_seconds !== undefined && str(s.every_seconds) !== "") {
      const secs = Number(s.every_seconds);
      const h = Math.floor(secs / 3600);
      const m = Math.floor(secs % 3600 / 60);
      const rest = secs % 60;
      return "every " + ((h ? h + "h" : "") + (m ? m + "m" : "") + (rest ? rest + "s" : "") || "0s");
    }
    const cron = str(s.cron);
    const f = cron.trim().split(/\s+/);
    if (f.length === 5 && f[2] === "*" && f[3] === "*") {
      const num = (x) => /^(0|[1-9][0-9]?)$/.test(x);
      const pad = (x) => x.padStart(2, "0");
      if (num(f[0]) && f[1] === "*" && f[4] === "*")
        return "hourly at :" + pad(f[0]);
      const days = CRON_DAYS[f[4]];
      if (num(f[0]) && num(f[1]) && days)
        return `${days} at ${pad(f[1])}:${pad(f[0])}`;
    }
    return cron ? "cron " + cron : "";
  }
  function schedulePlace(s) {
    const host = str(s.host);
    return host === "auto" ? "any host with room" : host || "the workflow's host";
  }
  function prefillSQL(t) {
    return t.prefillId ? sql(PREFILL_SQL, t.prefillId) : sql(PROPOSAL_PREFILL_SQL, t.id);
  }
  function wantsPrefill(t) {
    return t.prefillId !== "" || t.kind === "proposal";
  }
  async function loadDetails() {
    const t = state.target;
    if (!t)
      return;
    try {
      const rows = await query(targetSQL(t, true));
      state.details = readRow(t, rows[0]);
      state.status = state.details;
      if (wantsPrefill(t))
        state.prefill = (await query(prefillSQL(t)))[0] ?? null;
      state.readError = state.details ? "" : "Not found in this account.";
    } catch (e) {
      state.readError = "Could not read live status: " + (e instanceof Error ? e.message : String(e));
    }
    state.checkedAt = new Date;
    render();
  }
  async function refreshStatus() {
    const t = state.target;
    if (!t)
      return;
    if (!state.details)
      return loadDetails();
    try {
      const rows = await query(targetSQL(t, false));
      const row = readRow(t, rows[0]);
      if (row) {
        state.status = row;
        if (t.kind === "agent_token")
          state.details = row;
      }
      if (t.prefillId)
        state.prefill = (await query(prefillSQL(t)))[0] ?? state.prefill;
      else if (wantsPrefill(t))
        state.prefill = (await query(prefillSQL(t)))[0] ?? null;
      state.readError = "";
    } catch (e) {
      state.readError = "Could not read live status: " + (e instanceof Error ? e.message : String(e));
    }
    state.checkedAt = new Date;
    render();
  }
  function settled() {
    const t = state.target;
    const s = state.status;
    if (!t || !s)
      return false;
    if (t.kind === "schedule")
      return !scheduleNeedsApproval(s);
    if (t.kind === "agent_token")
      return AGENT_TOKEN_ENDED.has(str(s.effective_status));
    if (t.kind === "signoff")
      return !signoffWaits(t, s);
    if (t.kind === "proposal") {
      if (s.effective_status === "pending")
        return false;
      return !s.started_run_id || FINISHED_RUN.has(str(s.run_status));
    }
    return FINISHED_RUN.has(str(s.status));
  }
  function schedulePoll() {
    clearTimeout(pollTimer);
    state.polling = false;
    if (tornDown || !state.target || settled()) {
      render();
      return;
    }
    const elapsed = Date.now() - pollStarted;
    const step = POLL_STEPS.find(([until]) => elapsed < until);
    if (!step) {
      render();
      return;
    }
    state.polling = true;
    render();
    pollTimer = setTimeout(() => {
      if (document.hidden)
        return schedulePoll();
      refreshStatus().then(() => schedulePoll());
    }, step[1]);
  }
  function teardown() {
    tornDown = true;
    clearTimeout(pollTimer);
    clearTimeout(embedTimer);
    state.polling = false;
  }
  function clearEmbed(slot, nextState) {
    clearTimeout(embedTimer);
    embedFrame = null;
    embedState = nextState;
    if (slot)
      slot.replaceChildren();
  }
  function onEmbedMessage(raw) {
    if (!isObj(raw))
      return;
    const type = typeof raw.type === "string" ? raw.type : "";
    switch (type) {
      case "intelligence:embed-ready":
        clearTimeout(embedTimer);
        embedState = "ready";
        if (embedFrame)
          embedFrame.classList.remove("pending");
        if (currentTheme && embedFrame?.contentWindow && EMBED_ORIGIN) {
          embedFrame.contentWindow.postMessage({ type: "intelligence:embed-theme", theme: currentTheme }, window.origin === "null" ? "*" : EMBED_ORIGIN);
        }
        if (footEl)
          footEl.textContent = footText();
        reportSize();
        return;
      case "intelligence:embed-height":
        if (embedFrame && typeof raw.height === "number" && Number.isFinite(raw.height) && raw.height > 0) {
          embedFrame.style.height = Math.min(1200, Math.max(40, Math.ceil(raw.height))) + "px";
          reportSize();
        }
        return;
      case "intelligence:embed-decided":
        pollStarted = Date.now();
        refreshStatus().then(() => schedulePoll());
        return;
      case "intelligence:embed-unavailable":
        clearEmbed(document.querySelector(".embed-slot"), "unavailable");
        if (footEl)
          footEl.textContent = footText();
        reportSize();
        return;
    }
  }
  function syncEmbed(slot, t) {
    const framed = t?.kind === "proposal" || t?.kind === "schedule" && !(state.status && !scheduleNeedsApproval(state.status)) || t?.kind === "agent_token" && str(state.status?.effective_status) === "pending" && state.unfamiliar.length === 0 || t?.kind === "signoff" && !!state.status && signoffWaits(t, state.status) && str(state.status.secrets_pending) === "0";
    const wantURL = t && framed && EMBED_ORIGIN && safeOrigin(t.url) === EMBED_ORIGIN ? t.embedUrl : "";
    if (!wantURL) {
      if (embedFor) {
        embedFor = "";
        clearEmbed(slot, "idle");
      }
      return;
    }
    if (wantURL === embedFor)
      return;
    embedFor = wantURL;
    clearEmbed(slot, "loading");
    const u = new URL(wantURL);
    if (currentTheme)
      u.searchParams.set("theme", currentTheme);
    const frame = document.createElement("iframe");
    frame.className = "embed-frame pending";
    frame.title = t?.kind === "schedule" ? "Intelligence schedule approval" : t?.kind === "agent_token" ? "Intelligence agent token decision" : t?.kind === "signoff" ? "Intelligence sign-off" : "Intelligence proposal approval";
    frame.src = u.toString();
    embedFrame = frame;
    slot.replaceChildren(frame);
    embedTimer = setTimeout(() => {
      if (embedState === "loading") {
        clearEmbed(slot, "unavailable");
        if (footEl)
          footEl.textContent = footText();
        reportSize();
      }
    }, EMBED_READY_TIMEOUT_MS);
  }
  function statusLabel() {
    const t = state.target;
    const s = state.status;
    if (!t || !s)
      return ["Loading", "muted"];
    const run = (st) => {
      switch (st) {
        case "waiting":
          return ["Waiting on you", "warn"];
        case "parked_signoff":
          return ["Waiting on your sign-off", "warn"];
        case "queued":
          return ["Queued", "info"];
        case "finding_project":
          return ["Finding the project", "info"];
        case "starting":
          return ["Starting", "info"];
        case "running":
          return ["Running", "info"];
        case "succeeded":
          return ["Succeeded", "ok"];
        case "failed":
          return ["Failed", "bad"];
        case "canceled":
          return ["Canceled", "muted"];
      }
      return [st || "Unknown", "muted"];
    };
    if (t.kind === "ask") {
      const [label, tone] = run(str(s.status));
      return str(s.status) === "waiting" || str(s.status) === "parked_signoff" ? [label, tone] : ["Answered · " + label, tone];
    }
    if (t.kind === "signoff") {
      if (signoffWaits(t, s))
        return [str(s.secrets_pending) !== "0" ? "Waiting on you · it also asks for secrets" : "Waiting on your sign-off", "warn"];
      const st = str(s.status);
      if ((st === "waiting" || st === "parked_signoff") && str(s.ask_event_id))
        return ["It asked again · show it again", "info"];
      if (FINISHED_RUN.has(st))
        return ["Answered · " + run(st)[0], run(st)[1]];
      return ["Answered · " + run(st)[0].toLowerCase(), "ok"];
    }
    if (t.kind === "agent_token") {
      switch (str(s.effective_status)) {
        case "pending":
          return ["Waiting for your decision", "warn"];
        case "request_expired":
          return ["Ended undecided", "muted"];
        case "denied":
          return ["Denied", "bad"];
        case "approved":
          return ["Approved · waiting for the agent to claim it", "ok"];
        case "active":
          return ["Approved · Active", "ok"];
        case "expired":
          return ["Approved · Expired", "muted"];
        case "revoked":
          return ["Approved · Revoked", "muted"];
      }
      return [str(s.effective_status) || "Unknown", "muted"];
    }
    if (t.kind === "schedule") {
      switch (str(s.status)) {
        case "pending_approval":
          return ["Waiting for your approval", "warn"];
        case "paused":
          return s.approved_at ? ["Approved · paused", "info"] : ["Staged · waiting for your approval", "warn"];
        case "active":
          return [s.approved_at ? "Approved · active" : "Active", "ok"];
        case "ended":
          return ["Ended", "muted"];
      }
      return [str(s.status) || "Unknown", "muted"];
    }
    switch (str(s.effective_status)) {
      case "pending":
        return ["Waiting for your review", "warn"];
      case "applied":
        if (s.started_run_id)
          return ["Approved · run " + run(str(s.run_status))[0].toLowerCase(), "ok"];
        return ["Approved", "ok"];
      case "rejected":
        return ["Rejected", "bad"];
      case "withdrawn":
        return ["Withdrawn", "muted"];
      case "expired":
        return ["Expired", "muted"];
      case "stale":
        return [str(s.operation).startsWith("bot_") ? "Stale: the bot changed" : "Stale: the workflow changed", "muted"];
      case "undone":
        return ["Undone", "muted"];
    }
    return [str(s.effective_status) || "Unknown", "muted"];
  }
  var OPERATION = {
    run: "Run proposal",
    create: "New workflow proposal",
    update: "Workflow change proposal",
    delete: "Workflow deletion proposal",
    bot_create: "New bot proposal",
    bot_update: "Bot change proposal",
    bot_delete: "Bot deletion proposal"
  };
  function el(tag, cls, text) {
    const node = document.createElement(tag);
    if (cls)
      node.className = cls;
    if (text !== undefined)
      node.textContent = text;
    return node;
  }
  function field(parent, label, value) {
    if (!value)
      return;
    const row = el("div", "field");
    row.append(el("span", "label", label), el("span", "value", value));
    parent.append(row);
  }
  function block(parent, label, text, cls = "") {
    if (!text)
      return;
    const wrap = el("section", "block");
    wrap.append(el("div", "label", label));
    const open = expanded.has(label);
    const pre = el("pre", "text " + (open ? "" : "clamped ") + cls, text);
    wrap.append(pre);
    if (text.split(`
`).length > 10 || text.length > 900) {
      const toggle = el("button", "link", open ? "Show less" : "Show all");
      toggle.type = "button";
      toggle.addEventListener("click", () => {
        const clamped = pre.classList.toggle("clamped");
        if (clamped)
          expanded.delete(label);
        else
          expanded.add(label);
        toggle.textContent = clamped ? "Show all" : "Show less";
        reportSize();
      });
      wrap.append(toggle);
    } else {
      pre.classList.remove("clamped");
    }
    parent.append(wrap);
  }
  function pretty(v) {
    if (v === null || v === undefined)
      return "";
    if (typeof v === "string") {
      try {
        return JSON.stringify(JSON.parse(v), null, 2);
      } catch {
        return v;
      }
    }
    return JSON.stringify(v, null, 2);
  }
  function lineDiff(before, after) {
    const a = before.split(`
`);
    const b = after.split(`
`);
    if (a.length * b.length > 400000)
      return "(too large to diff here: open it in Intelligence)";
    const n = a.length;
    const m = b.length;
    const lcs = new Int32Array((n + 1) * (m + 1));
    const at = (i, j) => lcs[i * (m + 1) + j] ?? 0;
    const line = (xs, k) => xs[k] ?? "";
    for (let i = n - 1;i >= 0; i--) {
      for (let j = m - 1;j >= 0; j--) {
        lcs[i * (m + 1) + j] = line(a, i) === line(b, j) ? at(i + 1, j + 1) + 1 : Math.max(at(i + 1, j), at(i, j + 1));
      }
    }
    const ops = [];
    let i = 0;
    let j = 0;
    while (i < n || j < m) {
      if (i < n && j < m && line(a, i) === line(b, j)) {
        ops.push([" ", line(a, i++)]);
        j++;
      } else if (i < n && (j === m || at(i + 1, j) >= at(i, j + 1)))
        ops.push(["-", line(a, i++)]);
      else
        ops.push(["+", line(b, j++)]);
    }
    const keep = ops.map((op, k) => ops.slice(Math.max(0, k - 2), k + 3).some(([c]) => c !== " "));
    const out = [];
    let skipped = false;
    ops.forEach(([c, line], k) => {
      if (keep[k]) {
        out.push(c + " " + line);
        skipped = false;
      } else if (!skipped) {
        out.push("  …");
        skipped = true;
      }
    });
    return ops.some(([c]) => c !== " ") ? out.join(`
`) : "(no change to the definition)";
  }
  function footText() {
    const checked = state.checkedAt ? "Checked " + state.checkedAt.toLocaleTimeString() + (state.polling ? " · updating live" : "") + ". " : "";
    if (state.target?.kind === "ask") {
      return checked + "Only you can answer, in Intelligence; this card cannot reply for you.";
    }
    if (state.target?.kind === "signoff") {
      const t = state.target;
      if (state.status && !signoffWaits(t, state.status))
        return checked + "This card was for one ask; it no longer waits on it. See where the run is in Intelligence.";
      if (state.status && str(state.status.secrets_pending) !== "0")
        return checked + "It also asks for secrets: answer it on its page in Intelligence.";
      if (embedState === "ready")
        return checked + "Only you can sign off or reply, with your Intelligence password in the panel below; this chat and the agent cannot.";
      return checked + "Sign off in Intelligence; this card cannot sign off.";
    }
    if (state.target?.kind === "agent_token") {
      if (state.unfamiliar.length)
        return checked + "Decide it in Intelligence: this card cannot show all it asks for.";
      if (state.status && str(state.status.effective_status) !== "pending")
        return checked + "Revoke it or see what the agent did with it in Intelligence.";
      if (embedState === "ready")
        return checked + "Only you can decide, in the panel below: everything the agent asked is checked; uncheck any you do not grant.";
      return checked + "Decide it in Intelligence; this card cannot decide anything.";
    }
    if (state.target?.kind === "schedule") {
      if (state.status && !scheduleNeedsApproval(state.status))
        return checked + "Pause, change or delete it in Intelligence.";
      if (embedState === "ready")
        return checked + "Inline approval below uses a presigned, schedule-scoped link that approves only the version it shows.";
      return checked + "Approve it in Intelligence; this card cannot approve anything.";
    }
    if (embedState === "ready") {
      return checked + "Inline approvals below use a presigned, proposal-scoped link.";
    }
    return checked + "Approve or reject in Intelligence; this card cannot approve anything.";
  }
  function render() {
    const app = document.getElementById("app");
    if (!app)
      return;
    const sig = JSON.stringify([state.args, state.toolError, state.target, state.details, state.prefill, state.status, state.readError, state.polling, state.unfamiliar]);
    if (sig === lastRender && footEl) {
      footEl.textContent = footText();
      return;
    }
    lastRender = sig;
    let shell = app.querySelector("article.card");
    let body = app.querySelector(".card-body");
    let embedSlot = app.querySelector(".embed-slot");
    let chatSlot = app.querySelector(".chat-slot");
    if (!shell || !body || !embedSlot || !chatSlot) {
      shell = el("article", "card");
      body = el("div", "card-body");
      embedSlot = el("div", "embed-slot");
      chatSlot = el("div", "chat-slot");
      shell.append(body, embedSlot, chatSlot);
      app.replaceChildren(shell);
    }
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
    const kind = t?.kind === "signoff" ? { ordinary: "Sign-off", required: "Required sign-off", parked: "Sign-off · parked run" }[signoffKind(d)] ?? "Sign-off" : t?.kind === "ask" ? "Question from a run" : t?.kind === "schedule" ? "Workflow schedule" : t?.kind === "agent_token" ? "Agent token request" : OPERATION[op] ?? (t ? "Proposal" : "Intelligence review");
    const head = el("header", "head");
    const [label, tone] = statusLabel();
    head.append(el("span", "kind", kind), pill(t ? label : "Waiting for the result", t ? tone : "muted"));
    card.append(head);
    const title = t?.kind === "schedule" ? str(d.name) : t?.kind === "agent_token" ? state.details ? "An agent asks for an approval token" : "" : str(d.workflow_name) || str(d.title);
    if (title)
      card.append(el("h1", "title", title));
    const meta = el("div", "meta");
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
      if (str(d.effective_status) === "pending")
        field(meta, "Request ends", when(d.request_expires_at));
    } else if (t?.kind === "schedule") {
      field(meta, "Workflow", str(d.workflow_name));
      const when = cadenceText(d);
      field(meta, "When", when && str(d.timezone) ? when + " (" + str(d.timezone) + ")" : when);
      if (state.details)
        field(meta, "Runs on", schedulePlace(d));
      field(meta, "Repo", str(d.repo));
      const limits = [str(d.max_runs) ? "at most " + str(d.max_runs) + " runs" : "", str(d.expires_at) ? "until " + new Date(str(d.expires_at)).toLocaleString() : ""];
      field(meta, "Limit", limits.filter(Boolean).join(" · "));
      const by = str(d.updated_by) && str(d.updated_by) !== str(d.created_by) ? str(d.created_by) + " · changed by " + str(d.updated_by) : str(d.created_by);
      field(meta, "From", by);
    } else {
      if (op.startsWith("bot_")) {
        field(meta, "Bot", str(d.bot_slug) || str(args.botSlug) || str(args.botId));
      }
      field(meta, "Host", str(d.host) || str(args.host) || str(d.workflow_host));
      field(meta, "Repo", str(d.repo) || str(args.repo));
    }
    if (t)
      field(meta, t.kind === "ask" || t.kind === "signoff" ? "Run" : t.kind === "schedule" ? "Schedule" : t.kind === "agent_token" ? "Request" : "Proposal", t.id.slice(0, 8));
    if (meta.childElementCount)
      card.append(meta);
    const s = state.status ?? {};
    if (t?.kind === "signoff") {
      const waits = !!state.status && signoffWaits(t, state.status);
      block(card, waits ? "The run asks" : "The run asked", str(s.ask_text) || str(d.ask_text), "prose");
      let review = s.review ?? d.review;
      if (typeof review === "string") {
        try {
          review = JSON.parse(review);
        } catch {
          review = null;
        }
      }
      if (isObj(review)) {
        block(card, "Why it needs you", strings(review.reasons).join(`
`), "prose");
        if (Number(review.files) > 0)
          field(card, "Changed", review.files + " file" + (Number(review.files) === 1 ? "" : "s") + " (listed in the panel and in Intelligence)");
      }
      if (signoffKind(d) !== "ordinary")
        field(card, "Approval", "Only Approve sign-off moves the run past this step; a reply never does");
      if (waits && str(s.secrets_pending) !== "0") {
        card.append(el("p", "error", "It also asks for secrets, so it is answered on its page in Intelligence: an answer here would dismiss them."));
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
      if (str(s.status) === "ended" && str(s.end_reason))
        block(card, "Ended because", str(s.end_reason), "prose");
    } else {
      block(card, "Summary", str(d.summary) || str(args.summary), "prose");
      if (op === "run")
        block(card, "Task brief", str(d.input) || str(args.input));
      if ((op === "update" || op === "bot_update") && d.before_doc && d.proposed_doc) {
        block(card, "Change", lineDiff(pretty(d.before_doc), pretty(d.proposed_doc)), "diff");
      } else if (op === "create") {
        block(card, "New workflow", pretty(d.proposed_doc));
      } else if (op === "bot_create") {
        block(card, "New bot", pretty(d.proposed_doc));
      } else if (op === "bot_delete" && d.before_doc) {
        block(card, "Bot to archive", pretty(d.before_doc));
      }
    }
    if (str(s.reject_reason))
      block(card, "Rejected because", str(s.reject_reason), "prose");
    if (str(s.error))
      block(card, "Error", str(s.error));
    renderPrefill(card);
    if (state.readError)
      card.append(el("p", "error", state.readError));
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
        refreshStatus().then(() => schedulePoll());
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
      chatSlot.replaceChildren(...t ? [chatBox(t)] : []);
    }
    reportSize();
  }
  function renderPrefill(card) {
    const p = state.prefill;
    const args = state.args;
    const own = state.target?.prefillId ?? "";
    if (!state.target || !own && !p)
      return;
    const rec = str(p?.recommendation) || (own ? str(args.recommend) : "");
    const box = el("section", "prefill");
    const head = el("div", "prefill-head");
    head.append(el("span", "label", "Suggestion for you"));
    if (rec)
      head.append(pill("Recommends " + rec.replace("_", " "), rec === "deny" ? "bad" : rec === "approve" ? "ok" : "info"));
    if (p && p.active === false)
      head.append(pill(str(p.status) === "dismissed" ? "Dismissed" : "No longer waiting", "muted"));
    box.append(head);
    const fromArgs = (k) => own ? str(args[k]) : "";
    const note = str(p?.note) || fromArgs("note");
    if (note)
      box.append(el("p", "note", note));
    if (state.target.kind === "ask") {
      block(box, "Drafted reply", str(p?.reply_text) || str(p?.input) || fromArgs("input"));
    } else {
      field(box, "Summary", str(p?.summary) || fromArgs("summary"));
      field(box, "Host", str(p?.host) || fromArgs("host"));
      field(box, "Repo", str(p?.repo) || fromArgs("repo"));
      block(box, "Suggested brief", str(p?.input) || fromArgs("input"));
    }
    card.append(box);
  }
  function chatBox(t) {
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
      if (!text)
        return;
      const about = t.kind === "signoff" ? "Intelligence run " + t.id + " (its sign-off)" : t.kind === "ask" ? "Intelligence run " + t.id + " (its waiting ask)" : t.kind === "schedule" ? "Intelligence workflow schedule " + t.id : t.kind === "agent_token" ? "Intelligence agent token request " + t.id : "Intelligence proposal " + t.id;
      request("ui/message", { role: "user", content: [{ type: "text", text: text + `

(About ` + about + ".)" }] }).then(() => {
        note.textContent = "Sent to the chat.";
        input.value = "";
      }).catch((e) => {
        note.textContent = "The host did not send it: " + (e instanceof Error ? e.message : String(e));
      }).finally(() => reportSize());
    });
    const note = el("span", "chat-note");
    note.setAttribute("role", "status");
    box.append(input, send, note);
    return box;
  }
  function openLink(url) {
    if (!url)
      return;
    request("ui/open-link", { url }).catch((e) => {
      state.readError = "The host did not open the link (" + (e instanceof Error ? e.message : String(e)) + "): " + url;
      render();
    });
  }
  function pill(text, tone) {
    const p = el("span", "pill " + tone, text);
    p.dataset.tone = tone;
    return p;
  }
  function reportSize() {
    if (!initialized)
      return;
    const height = Math.ceil(document.documentElement.getBoundingClientRect().height);
    if (height === lastHeight)
      return;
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
    appCapabilities: { availableDisplayModes: ["inline"] }
  }).catch(() => null).then((res) => {
    initialized = true;
    notify("ui/notifications/initialized", {});
    if (isObj(res) && isObj(res.hostContext))
      applyHostContext(res.hostContext);
    reportSize();
  });
})();
