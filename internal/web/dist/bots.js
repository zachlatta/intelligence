(() => {
  // internal/web/ts/api/client.ts
  class APIError extends Error {
    status;
    statusText;
    body;
    constructor(message, status, statusText, body) {
      super(message);
      this.name = "APIError";
      this.status = status;
      this.statusText = statusText;
      this.body = body;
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
    const r = await fetch(path, init);
    if (r.status === 401 && opts.redirectOnUnauthorized) {
      if (location.pathname !== "/login") {
        location.href = "/login?next=" + encodeURIComponent(location.pathname);
      }
      throw new APIError("signed out", 401, r.statusText ?? "", null);
    }
    let rawText = "";
    let parsed = undefined;
    if (r.status !== 204) {
      if (typeof r.text === "function") {
        rawText = await r.text();
        if (rawText) {
          try {
            parsed = JSON.parse(rawText);
          } catch {
            parsed = { error: rawText };
          }
        }
      } else if (typeof r.json === "function") {
        try {
          parsed = await r.json();
        } catch {
          parsed = undefined;
        }
      }
    }
    if (!r.ok) {
      const obj = parsed && typeof parsed === "object" ? parsed : null;
      const msg = obj && typeof obj.error === "string" && obj.error || obj && typeof obj.message === "string" && obj.message || rawText || `${r.status} ${r.statusText ?? ""}`.trim();
      throw new APIError(msg, r.status, r.statusText ?? "", parsed ?? rawText);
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

  // internal/web/ts/bots/logic.ts
  function slugify(name) {
    const s = name.normalize("NFKD").replace(/[̀-ͯ]/g, "").toLowerCase().replace(/[^a-z0-9]+/g, "-").replace(/^-+|-+$/g, "").slice(0, 48).replace(/-+$/g, "");
    return s || "bot";
  }
  function splitModel(v) {
    const t = v.trim();
    const i = t.indexOf("/");
    if (i <= 0)
      return { provider: "", model: t };
    return { provider: t.slice(0, i), model: t.slice(i + 1) };
  }
  function quietHours(v, browserTz) {
    if (!v.quietStart || !v.quietEnd)
      return {};
    return { start: v.quietStart, end: v.quietEnd, tz: v.quietTz.trim() || browserTz };
  }
  function botSpec(v, browserTz = "UTC") {
    const fg = splitModel(v.model);
    const bg = splitModel(v.bgModel);
    return {
      slug: (v.slug ?? "").trim() || slugify(v.name),
      name: v.name.trim(),
      emoji: v.emoji.trim(),
      role: v.role.trim(),
      primary: !!v.primary,
      template: v.template || "blank",
      modelGroup: v.modelGroup,
      bgModelGroup: v.bgModelGroup,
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
      quietHours: quietHours(v, browserTz),
      files: {}
    };
  }
  function botPatch(v, browserTz = "UTC") {
    const fg = splitModel(v.model);
    const bg = splitModel(v.bgModel);
    const patch = {
      name: v.name.trim(),
      emoji: v.emoji.trim(),
      role: v.role.trim(),
      modelGroup: v.modelGroup,
      bgModelGroup: v.bgModelGroup,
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
      quietHours: quietHours(v, browserTz)
    };
    if (v.primary !== undefined)
      patch.primary = !!v.primary;
    return patch;
  }
  function matchesRosterFilter(haystack, query) {
    const terms = query.trim().toLowerCase().split(/\s+/).filter(Boolean);
    if (!terms.length)
      return true;
    const hay = haystack.toLowerCase();
    return terms.every((t) => hay.includes(t));
  }
  function routineSpec(v, browserTz = "UTC") {
    const spec = {
      name: v.name.trim(),
      instructions: v.instructions,
      gateCommand: v.gateCommand.trim(),
      overlapPolicy: v.overlapPolicy || "skip",
      modelClass: v.modelClass || "background",
      isolatedSession: v.isolatedSession
    };
    const max = v.maxConsecutiveFailures.trim();
    if (max !== "")
      spec.maxConsecutiveFailures = Number(max);
    if (v.cadence === "every")
      spec.every = v.every.trim();
    else if (v.cadence === "at")
      spec.at = v.at ? new Date(v.at).toISOString() : "";
    else {
      spec.cron = v.cron.trim();
      spec.tz = v.tz.trim() || browserTz;
    }
    return spec;
  }
  function localInputValue(iso) {
    const d = new Date(iso);
    if (isNaN(d.getTime()))
      return "";
    const pad = (n) => String(n).padStart(2, "0");
    return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}T${pad(d.getHours())}:${pad(d.getMinutes())}`;
  }
  function sqlLiteral(s) {
    return "'" + s.replace(/\0/g, "").replace(/'/g, "''") + "'";
  }
  var ATTACHMENT_ID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;
  function attachmentDataQuery(ids) {
    const ok = [...new Set(ids.filter((id) => ATTACHMENT_ID.test(id)))];
    if (!ok.length)
      return "";
    return `SELECT id::text, media_type, encode(data, 'base64') FROM attachments WHERE id IN (${ok.map(sqlLiteral).join(", ")})`;
  }
  function fileQuery(botId, path) {
    return `SELECT path, content, sha256, revision, origin_class, updated_by, updated_at FROM bot_files WHERE bot_id = ${sqlLiteral(botId)}::uuid AND path = ${sqlLiteral(path)}`;
  }
  function revisionsQuery(botId, path) {
    return `SELECT revision, op, origin_class, actor, at, size_bytes, content FROM bot_file_revisions WHERE bot_id = ${sqlLiteral(botId)}::uuid AND path = ${sqlLiteral(path)} ORDER BY revision DESC LIMIT 50`;
  }
  function goalsQuery(botId) {
    return `SELECT id::text, bot_id::text, thread_id::text, title, objective, criteria, status, created_by,
round_count, max_rounds, stall_count, stall_limit, audit_done, tokens_used, elapsed_ms,
last_progress, blocked_reason, pause_reason, audit_summary, created_at, updated_at, completed_at
FROM bot_goals WHERE bot_id = ${sqlLiteral(botId)}::uuid
ORDER BY CASE status WHEN 'active' THEN 0 WHEN 'auditing' THEN 1 WHEN 'needs_input' THEN 2 WHEN 'queued' THEN 3 WHEN 'paused' THEN 4 ELSE 5 END,
CASE WHEN status = 'queued' THEN extract(epoch FROM created_at) ELSE -extract(epoch FROM updated_at) END
LIMIT 50`;
  }
  function goalEventsQuery(goalId) {
    return `SELECT id, round, kind, decision, made_progress, reason, summary, created_at
FROM bot_goal_events WHERE goal_id = ${sqlLiteral(goalId)}::uuid
ORDER BY id DESC LIMIT 30`;
  }
  var HIT_START = "\x02";
  var HIT_STOP = "\x03";
  function searchQuery(botId, q) {
    const query = sqlLiteral(q);
    const opts = sqlLiteral(`StartSel=${HIT_START}, StopSel=${HIT_STOP}, MaxWords=24, MinWords=8, MaxFragments=2`);
    return `SELECT path, ts_headline('english', content, websearch_to_tsquery('english', ${query}), ${opts}) FROM bot_files
WHERE bot_id = ${sqlLiteral(botId)}::uuid AND to_tsvector('english'::regconfig, path || ' ' || content) @@ websearch_to_tsquery('english', ${query})
ORDER BY ts_rank(to_tsvector('english'::regconfig, path || ' ' || content), websearch_to_tsquery('english', ${query})) DESC, path LIMIT 30`;
  }
  function highlightSegments(headline) {
    const out = [];
    let rest = headline;
    while (rest) {
      const a = rest.indexOf(HIT_START);
      if (a < 0) {
        out.push({ text: rest, hit: false });
        break;
      }
      if (a > 0)
        out.push({ text: rest.slice(0, a), hit: false });
      const b = rest.indexOf(HIT_STOP, a + 1);
      const end = b < 0 ? rest.length : b;
      out.push({ text: rest.slice(a + 1, end), hit: true });
      rest = b < 0 ? "" : rest.slice(b + 1);
    }
    return out.filter((s) => s.text !== "");
  }
  var SKILLS_DIR = "skills";
  function newFilePath(kind, name) {
    const n = name.trim().replace(/\.md$/i, "").replace(/[^A-Za-z0-9._-]+/g, "-").replace(/^[-.]+|-+$/g, "");
    if (!n)
      return "";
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
  function newFileContent(kind, name) {
    const title = name.trim().replace(/\.md$/i, "");
    if (kind === "skills")
      return `# ${title}

When to use this skill, and how.
`;
    return `# ${title}

`;
  }
  function cancelTarget(state, turns) {
    if (state.activeTurnId)
      return state.activeTurnId;
    const queued = turns.filter((t) => t.status === "queued");
    return queued.length ? queued[queued.length - 1]?.id ?? "" : "";
  }
  function stateText(s) {
    if (s.label === "Running")
      return s.agentStatus === "running" ? "Running · thinking…" : "Running";
    if (s.label === "Queued")
      return s.queuedTurns > 1 ? `Queued (${s.queuedTurns})` : "Queued";
    return s.label;
  }
  function headerStatus(s) {
    if (s.label === "Idle")
      return "";
    if (s.label === "Running")
      return "Working…";
    return stateText(s);
  }
  var WEEKDAYS = ["Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"];
  var MONTHS = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"];
  function inboxTime(then, now = new Date) {
    const ms = now.getTime() - then.getTime();
    if (ms < 60000)
      return "Just now";
    if (ms < 3600000)
      return `${Math.floor(ms / 60000)}m`;
    const today = new Date(now.getFullYear(), now.getMonth(), now.getDate());
    const daysAgo = (n) => new Date(today.getFullYear(), today.getMonth(), today.getDate() - n);
    if (then >= today)
      return `${Math.floor(ms / 3600000)}h`;
    if (then >= daysAgo(1))
      return "Yesterday";
    if (then >= daysAgo(6))
      return WEEKDAYS[then.getDay()] ?? "";
    const date = `${MONTHS[then.getMonth()] ?? ""} ${then.getDate()}`;
    return then.getFullYear() === now.getFullYear() ? date : `${date}, ${then.getFullYear()}`;
  }
  function toolSummary(tools) {
    const last = tools[tools.length - 1];
    if (!last)
      return "";
    if (tools.length === 1)
      return last.label;
    if (last.status === "running" || last.status === "")
      return `${last.label} · ${tools.length} steps`;
    return `Ran ${tools.length} steps · ${last.label}`;
  }

  class MessageLog {
    seen = new Set;
    constructor(ids = []) {
      for (const id of ids)
        this.seen.add(id);
    }
    add(id) {
      if (this.seen.has(id))
        return false;
      this.seen.add(id);
      return true;
    }
    get size() {
      return this.seen.size;
    }
  }
  function streamURL(botId, threadId, after) {
    const q = new URLSearchParams({ thread: threadId });
    if (after > 0)
      q.set("after_event_id", String(after));
    return `/api/bots/${encodeURIComponent(botId)}/stream?${q.toString()}`;
  }

  // internal/web/ts/bots/goals.ts
  var OPEN_STATUSES = new Set(["queued", "active", "auditing", "needs_input", "paused"]);
  function asString(v) {
    return v == null ? "" : String(v);
  }
  function asNumber(v) {
    const n = Number(v ?? 0);
    return Number.isFinite(n) ? n : 0;
  }
  function rowToGoal(row) {
    return {
      id: asString(row[0]),
      botId: asString(row[1]),
      threadId: asString(row[2]),
      title: asString(row[3]),
      objective: asString(row[4]),
      criteria: asString(row[5]),
      status: asString(row[6]),
      createdBy: asString(row[7]),
      roundCount: asNumber(row[8]),
      maxRounds: asNumber(row[9]),
      stallCount: asNumber(row[10]),
      stallLimit: asNumber(row[11]),
      auditDone: Boolean(row[12]),
      tokensUsed: asNumber(row[13]),
      elapsedMs: asNumber(row[14]),
      lastProgress: asString(row[15]),
      blockedReason: asString(row[16]),
      pauseReason: asString(row[17]),
      auditSummary: asString(row[18])
    };
  }
  function rowToGoalEvent(row) {
    return {
      id: asNumber(row[0]),
      round: asNumber(row[1]),
      kind: asString(row[2]),
      decision: asString(row[3]),
      madeProgress: Boolean(row[4]),
      reason: asString(row[5]),
      summary: asString(row[6])
    };
  }
  function formatDuration(ms) {
    if (!ms || ms < 1000)
      return "0s";
    const sec = Math.floor(ms / 1000);
    if (sec < 60)
      return `${sec}s`;
    const min = Math.floor(sec / 60);
    if (min < 60)
      return `${min}m`;
    return `${Math.floor(min / 60)}h${min % 60}m`;
  }
  function formatTokens(n) {
    if (!n || n < 1000)
      return String(n || 0);
    if (n < 1e6)
      return `${(n / 1000).toFixed(1)}k`;
    return `${(n / 1e6).toFixed(1)}M`;
  }
  function statusLabel(st) {
    switch (st) {
      case "active":
        return "Working";
      case "auditing":
        return "Auditing";
      case "needs_input":
        return "Needs input";
      case "queued":
        return "Queued";
      case "paused":
        return "Paused";
      case "completed":
        return "Completed";
      case "canceled":
        return "Canceled";
      default:
        return st;
    }
  }
  function creatorLabel(c) {
    switch (c) {
      case "owner":
        return "You";
      case "bot":
        return "Self-assigned";
      case "routine":
        return "Routine";
      case "delegate":
        return "Delegated";
      default:
        return c;
    }
  }
  function goalStats(g) {
    const parts = [`Round ${g.roundCount}/${g.maxRounds}`, formatDuration(g.elapsedMs)];
    if (g.tokensUsed > 0)
      parts.push(`${formatTokens(g.tokensUsed)} tok`);
    return parts.join(" · ");
  }
  function renderGoalStrip(root, state) {
    const strip = root.querySelector("#bot-goal-strip");
    const countEl = root.querySelector("[data-goals-count]");
    if (countEl) {
      if (state.openGoals > 0) {
        countEl.textContent = String(state.openGoals);
        countEl.hidden = false;
      } else {
        countEl.textContent = "";
        countEl.hidden = true;
      }
    }
    if (!strip)
      return;
    const g = state.activeGoal;
    if (!g) {
      strip.hidden = true;
      delete strip.dataset.goalId;
      delete strip.dataset.goalStatus;
      return;
    }
    strip.hidden = false;
    strip.dataset.goalId = g.id;
    strip.dataset.goalStatus = g.status;
    strip.classList.toggle("is-needs-input", g.status === "needs_input");
    const dot = strip.querySelector("[data-goal-strip-dot]");
    if (dot)
      dot.className = `goal-dot ${g.status}`;
    const st = strip.querySelector("[data-goal-strip-status]");
    if (st)
      st.textContent = statusLabel(g.status);
    const title = strip.querySelector("[data-goal-strip-title]");
    if (title)
      title.textContent = g.title;
    const meta = strip.querySelector("[data-goal-strip-meta]");
    if (meta) {
      meta.textContent = g.status === "needs_input" && g.blockedReason ? g.blockedReason : goalStats(g);
    }
    const btn = strip.querySelector("[data-goal-strip-action]");
    if (btn)
      btn.textContent = g.status === "needs_input" ? "Resume" : "Pause";
  }
  function buildGoalCard(g, open, slug) {
    const art = document.createElement("article");
    art.className = "goal-card";
    art.dataset.goalCard = g.id;
    const head = document.createElement("div");
    head.className = "goal-card-head";
    const h3 = document.createElement("h3");
    h3.className = "goal-card-title";
    const link = document.createElement("a");
    link.href = `/bots/${encodeURIComponent(slug)}?thread=${encodeURIComponent(g.threadId)}`;
    link.dataset.goalThread = "";
    link.title = "Open the goal's thread";
    link.textContent = g.title;
    h3.append(link);
    const shortId = document.createElement("span");
    shortId.className = "meta mono";
    shortId.textContent = g.id.slice(0, 8);
    head.append(h3, shortId);
    const badges = document.createElement("div");
    badges.className = "goal-badges";
    const stBadge = document.createElement("span");
    stBadge.className = `goal-badge ${g.status}`;
    stBadge.textContent = statusLabel(g.status);
    const crBadge = document.createElement("span");
    crBadge.className = "goal-badge";
    crBadge.textContent = creatorLabel(g.createdBy);
    badges.append(stBadge, crBadge);
    const stats = document.createElement("div");
    stats.className = "goal-stats";
    stats.textContent = goalStats(g);
    art.append(head, badges, stats);
    const addSection = (label, text) => {
      if (!text)
        return;
      const sec = document.createElement("div");
      sec.className = "goal-section";
      const strong = document.createElement("strong");
      strong.textContent = label;
      sec.append(strong, document.createTextNode(text));
      art.append(sec);
    };
    if (open) {
      addSection("Objective", g.objective);
      addSection("Verifiable criteria", g.criteria);
      if (g.blockedReason)
        addSection("Needs input", g.blockedReason);
      else
        addSection("Latest progress", g.lastProgress);
      const acts = document.createElement("div");
      acts.className = "goal-acts";
      const addBtn = (op, label) => {
        const b = document.createElement("button");
        b.type = "button";
        b.className = "btn sm";
        b.dataset.goalOp = op;
        b.dataset.goalId = g.id;
        b.textContent = label;
        acts.append(b);
      };
      if (g.status === "active" || g.status === "auditing" || g.status === "queued")
        addBtn("pause", "Pause");
      if (g.status === "paused" || g.status === "needs_input" || g.status === "queued")
        addBtn("resume", "Resume");
      addBtn("cancel", "Cancel");
      art.append(acts);
    } else {
      if (g.auditSummary)
        addSection("Audit summary", g.auditSummary);
      else
        addSection("Last progress", g.lastProgress);
    }
    const timeline = document.createElement("details");
    timeline.className = "goal-timeline";
    timeline.dataset.goalTimeline = g.id;
    const sum = document.createElement("summary");
    sum.textContent = "Activity timeline";
    const ul = document.createElement("ul");
    ul.className = "goal-events";
    ul.dataset.goalEvents = "";
    timeline.append(sum, ul);
    art.append(timeline);
    return art;
  }
  function mountGoals(root, botId, say) {
    const base = `/api/bots/${encodeURIComponent(botId)}/goals`;
    const slug = root.dataset.botSlug ?? botId;
    const listEl = root.querySelector("#bot-goals-list");
    const strip = root.querySelector("#bot-goal-strip");
    const runAction = async (goalId, op) => {
      try {
        await fetchJSON("POST", `${base}/${encodeURIComponent(goalId)}/${op}`, {});
        say(`Goal ${op}d.`);
        await refresh();
      } catch (err) {
        say(err instanceof Error ? err.message : String(err), true);
      }
    };
    const refresh = async () => {
      if (!listEl)
        return;
      try {
        const rows = await querySQLRows(goalsQuery(botId), { limit: 50 });
        const goals = rows.map(rowToGoal);
        const open = goals.filter((g) => OPEN_STATUSES.has(g.status));
        const history2 = goals.filter((g) => !OPEN_STATUSES.has(g.status));
        listEl.replaceChildren();
        if (open.length === 0) {
          const p = document.createElement("p");
          p.className = "meta";
          p.textContent = "No open goals yet. Type /goal <objective> in chat or use + New goal above.";
          listEl.append(p);
        } else {
          for (const g of open)
            listEl.append(buildGoalCard(g, true, slug));
        }
        if (history2.length > 0) {
          const det = document.createElement("details");
          det.className = "goal-history";
          const sum = document.createElement("summary");
          sum.textContent = `Completed & canceled (${history2.length})`;
          det.append(sum);
          for (const g of history2)
            det.append(buildGoalCard(g, false, slug));
          listEl.append(det);
        }
      } catch (err) {
        say(err instanceof Error ? err.message : String(err), true);
      }
    };
    strip?.querySelector("[data-goal-strip-action]")?.addEventListener("click", () => {
      const id = strip.dataset.goalId ?? "";
      if (!id)
        return;
      const op = strip.dataset.goalStatus === "needs_input" ? "resume" : "pause";
      runAction(id, op);
    });
    const form = root.querySelector("[data-goal-form]");
    form?.addEventListener("submit", async (e) => {
      e.preventDefault();
      const fd = new FormData(form);
      const objective = String(fd.get("objective") ?? "").trim();
      if (!objective)
        return;
      const title = String(fd.get("title") ?? "").trim();
      const criteria = String(fd.get("criteria") ?? "").trim();
      try {
        await fetchJSON("POST", base, { objective, title, criteria });
        form.reset();
        const details = form.closest("details");
        if (details)
          details.open = false;
        say("Goal created: it works in a thread of its own.");
        await refresh();
      } catch (err) {
        say(err instanceof Error ? err.message : String(err), true);
      }
    });
    listEl?.addEventListener("click", (e) => {
      const btn = e.target?.closest("[data-goal-op]");
      if (!btn)
        return;
      const id = btn.dataset.goalId ?? "";
      const op = btn.dataset.goalOp ?? "";
      if (id && (op === "pause" || op === "resume" || op === "cancel")) {
        runAction(id, op);
      }
    });
    listEl?.addEventListener("toggle", (e) => {
      const det = e.target;
      if (!(det instanceof HTMLDetailsElement) || !det.open)
        return;
      const goalId = det.dataset.goalTimeline;
      if (!goalId || det.dataset.loaded === "1")
        return;
      det.dataset.loaded = "1";
      const ul = det.querySelector("[data-goal-events]");
      if (!ul)
        return;
      ul.innerHTML = '<li class="meta">Loading…</li>';
      querySQLRows(goalEventsQuery(goalId), { limit: 30 }).then((rows) => {
        ul.replaceChildren();
        const events = rows.map(rowToGoalEvent);
        if (events.length === 0) {
          const li = document.createElement("li");
          li.className = "meta";
          li.textContent = "No events yet.";
          ul.append(li);
          return;
        }
        for (const ev of events.slice(0, 20)) {
          const li = document.createElement("li");
          const k = document.createElement("span");
          k.className = "goal-ev-kind";
          k.textContent = ev.round > 0 ? `R${ev.round} ${ev.kind}` : ev.kind;
          const s = document.createElement("span");
          s.textContent = ev.summary || ev.reason || ev.decision;
          li.append(k, s);
          ul.append(li);
        }
      }).catch(() => {
        ul.innerHTML = '<li class="meta">Could not load events.</li>';
      });
    }, true);
    root.querySelector('[data-tab="goals"]')?.addEventListener("click", () => {
      refresh();
    });
    return { refresh };
  }

  // internal/web/ts/bots/starts.ts
  function startLine(s, retry) {
    const el = document.createElement("div");
    el.className = `msg-start ${s.retrying ? "retrying" : "failed"}`;
    el.setAttribute("role", "status");
    el.title = s.detail;
    const who = s.kind === "message" ? "" : s.kind === "goal" ? "This goal's next round" : s.routineName || "A scheduled run";
    const text = document.createElement("span");
    el.append(text);
    if (s.retrying) {
      text.textContent = `${who ? `${who} has not run yet` : "Not answered yet"}: ${s.reason}. Trying again `;
      if (s.retryAt) {
        const time = document.createElement("time");
        time.dateTime = s.retryAt;
        time.dataset.format = "short";
        time.textContent = s.retryAt;
        text.append("at ", time, ".");
      } else {
        text.append("now.");
      }
      return el;
    }
    text.textContent = `${who ? `${who} did not run` : "Not answered"}: ${s.reason}.`;
    if (s.uncertain)
      text.append(" It may have started, so it was not tried again by itself: check before you retry.");
    if (s.kind === "goal")
      text.append(" Resume the goal to go on.");
    if (s.canRetry) {
      const btn = document.createElement("button");
      btn.type = "button";
      btn.className = "start-retry";
      btn.textContent = "Retry";
      btn.addEventListener("click", () => {
        btn.disabled = true;
        retry(s.turnId);
      });
      el.append(" ", btn);
    }
    return el;
  }
  function showStarts(log, starts, retry) {
    for (const el of log.querySelectorAll(".msg-start, .start-notice"))
      el.remove();
    for (const s of starts) {
      const line = startLine(s, retry);
      const asked = [...log.querySelectorAll(`.msg.user[data-turn-id="${CSS.escape(s.turnId)}"]`)].pop();
      if (asked) {
        asked.querySelector(".msg-meta")?.before(line);
      } else if (s.kind !== "message") {
        const notice = document.createElement("article");
        notice.className = "msg system start-notice";
        notice.append(line);
        const at = Date.parse(s.createdAt);
        const later = [...log.querySelectorAll("[data-message-id]")].find((m) => {
          const t = m.querySelector(".msg-meta time")?.dateTime ?? "";
          return Date.parse(t) > at;
        });
        if (later)
          later.before(notice);
        else
          log.append(notice);
      }
    }
    globalThis.localTime?.scan(log);
  }

  // internal/web/ts/bots/mcp_host.ts
  var MCP_APPS_PROTOCOL = "2026-01-26";
  var MIN_FRAME_HEIGHT = 84;
  var MAX_FRAME_HEIGHT = 1400;
  function isObj(v) {
    return typeof v === "object" && v !== null && !Array.isArray(v);
  }
  function isSafeAppFrameURL(raw) {
    if (!raw || !raw.startsWith("/api/bots/mcp/resource?"))
      return false;
    if (raw.startsWith("//") || raw.includes("\\") || /[\r\n]/.test(raw))
      return false;
    return true;
  }
  function isSafeOpenLinkURL(raw, baseOrigin = "") {
    const s = raw.trim();
    if (!s || /[\r\n\0]/.test(s))
      return "";
    if (s.startsWith("/")) {
      if (s.startsWith("//") || s.startsWith("/\\"))
        return "";
      return s;
    }
    try {
      const u = new URL(s);
      if (u.protocol === "https:")
        return u.href;
      if (u.protocol === "http:" && baseOrigin && u.origin === baseOrigin)
        return u.href;
      return "";
    } catch {
      return "";
    }
  }
  function currentHostTheme(doc = document, win = window) {
    const dark = typeof win.matchMedia === "function" && win.matchMedia("(prefers-color-scheme: dark)").matches;
    const theme = dark ? "dark" : "light";
    const variables = {};
    if (typeof win.getComputedStyle === "function" && doc.documentElement) {
      const cs = win.getComputedStyle(doc.documentElement);
      const read = (name) => cs.getPropertyValue(name).trim();
      const map = [
        ["--background", "--bg"],
        ["--color-background-primary", "--bg"],
        ["--foreground", "--fg"],
        ["--color-text-primary", "--fg"],
        ["--card", "--panel"],
        ["--card-foreground", "--fg"],
        ["--border", "--line"],
        ["--color-border-primary", "--line"],
        ["--muted-foreground", "--muted"],
        ["--color-text-secondary", "--muted"],
        ["--muted", "--bg-subtle"],
        ["--color-background-secondary", "--bg-subtle"],
        ["--primary", "--accent"],
        ["--destructive", "--red"],
        ["--success", "--green"],
        ["--warning", "--orange"],
        ["--info", "--accent"],
        ["--radius", "--radius"]
      ];
      for (const [target, source] of map) {
        const val = read(source);
        if (val)
          variables[target] = val;
      }
    }
    return { theme, variables };
  }
  var FIRST_PARTY_SERVER = "intelligence";
  var FIRST_PARTY_REVIEW_URI = "ui://intelligence/review";
  var FIRST_PARTY_REVIEW_APP_URL = "/api/bots/mcp/resource?server=" + encodeURIComponent(FIRST_PARTY_SERVER) + "&uri=" + encodeURIComponent(FIRST_PARTY_REVIEW_URI);
  function isFirstPartyReviewApp(card) {
    return card.server === FIRST_PARTY_SERVER && card.resourceUri === FIRST_PARTY_REVIEW_URI && card.appUrl === FIRST_PARTY_REVIEW_APP_URL;
  }
  function extractUIMessageText(params) {
    const parts = [];
    const content = params.content;
    if (Array.isArray(content)) {
      for (const item of content) {
        if (isObj(item) && item.type === "text" && typeof item.text === "string" && item.text.trim()) {
          parts.push(item.text.trim());
        }
      }
    } else if (typeof content === "string" && content.trim()) {
      parts.push(content.trim());
    } else if (typeof params.text === "string" && params.text.trim()) {
      parts.push(params.text.trim());
    }
    return parts.join(`
`).trim();
  }
  function mountMCPAppCard(card, opts = {}) {
    const win = opts.window ?? window;
    const doc = opts.document ?? document;
    const runSQL = opts.querySQL ?? querySQL;
    const callServerTool = opts.callServerTool ?? (async (server, name, args) => {
      return fetchJSON("POST", "/api/bots/mcp/tools/call", { server, name, arguments: args }, { redirectOnUnauthorized: true });
    });
    const openLink = opts.openLink ?? ((url) => {
      win.open(url, "_blank", "noopener,noreferrer");
    });
    const confirmOpenLink = opts.confirmOpenLink ?? ((url) => {
      return typeof win.confirm === "function" && win.confirm(`Open external link?

${url}`);
    });
    const wrap = doc.createElement("div");
    wrap.className = "bot-mcp-card";
    wrap.dataset.cardId = card.id;
    wrap.dataset.mcpServer = card.server;
    if (card.resourceUri)
      wrap.dataset.resourceUri = card.resourceUri;
    const firstParty = isFirstPartyReviewApp(card);
    const iframe = doc.createElement("iframe");
    iframe.className = "mcp-app-frame";
    iframe.setAttribute("sandbox", firstParty ? "allow-scripts allow-forms allow-same-origin" : "allow-scripts allow-forms");
    iframe.setAttribute("loading", "lazy");
    iframe.title = card.toolName || card.resourceUri || "MCP App";
    if (card.appUrl && isSafeAppFrameURL(card.appUrl)) {
      iframe.src = card.appUrl;
    }
    wrap.append(iframe);
    let destroyed = false;
    const postToApp = (msg) => {
      if (destroyed)
        return;
      const target = iframe.contentWindow;
      if (!target)
        return;
      const targetOrigin = firstParty && win.location?.origin && win.location.origin !== "null" ? win.location.origin : "*";
      target.postMessage(msg, targetOrigin);
    };
    const replyResult = (id, result) => {
      postToApp({ jsonrpc: "2.0", id, result });
    };
    const replyError = (id, code, message) => {
      postToApp({ jsonrpc: "2.0", id, error: { code, message } });
    };
    const deliverToolResult = () => {
      const sc = isObj(card.structuredContent) ? card.structuredContent : {};
      postToApp({
        jsonrpc: "2.0",
        method: "ui/notifications/tool-result",
        params: {
          isError: false,
          structuredContent: sc,
          content: [{ type: "text", text: JSON.stringify(sc) }]
        }
      });
    };
    const onMessage = (ev) => {
      if (destroyed)
        return;
      if (!iframe.contentWindow || ev.source !== iframe.contentWindow)
        return;
      const hostOrigin = win.location?.origin ?? "";
      if (!firstParty) {
        if (ev.origin && ev.origin !== "null")
          return;
      } else if (ev.origin && ev.origin !== "null" && hostOrigin && ev.origin !== hostOrigin) {
        return;
      }
      const msg = ev.data;
      if (!isObj(msg) || msg.jsonrpc !== "2.0")
        return;
      const method = typeof msg.method === "string" ? msg.method : "";
      if (!method)
        return;
      const id = msg.id;
      const params = isObj(msg.params) ? msg.params : {};
      switch (method) {
        case "ui/initialize": {
          const { theme, variables } = currentHostTheme(doc, win);
          replyResult(id, {
            protocolVersion: MCP_APPS_PROTOCOL,
            hostInfo: { name: "intelligence-bot-chat", version: "1" },
            hostCapabilities: { openLinks: {}, serverTools: {} },
            hostContext: {
              theme,
              styles: { variables },
              displayMode: "inline",
              toolInfo: { tool: { name: card.toolName || "show_proposal" } }
            }
          });
          return;
        }
        case "ui/notifications/initialized": {
          deliverToolResult();
          return;
        }
        case "ui/notifications/size-changed":
        case "ui/size-changed": {
          const h = Number(params.height);
          if (Number.isFinite(h) && h > 0) {
            iframe.style.height = `${Math.min(MAX_FRAME_HEIGHT, Math.max(MIN_FRAME_HEIGHT, Math.ceil(h)))}px`;
          }
          return;
        }
        case "ui/open-link": {
          const safe = isSafeOpenLinkURL(typeof params.url === "string" ? params.url : "", hostOrigin);
          if (!safe) {
            if (id !== undefined)
              replyError(id, -32602, "unsafe url");
            return;
          }
          if (!firstParty && !safe.startsWith("/")) {
            let isSameOrigin = false;
            try {
              isSameOrigin = !!hostOrigin && new URL(safe).origin === hostOrigin;
            } catch {
              isSameOrigin = false;
            }
            if (!isSameOrigin && !confirmOpenLink(safe)) {
              if (id !== undefined)
                replyError(id, -32003, "link open cancelled by user");
              return;
            }
          }
          openLink(safe);
          if (id !== undefined)
            replyResult(id, {});
          return;
        }
        case "ui/message": {
          if (!firstParty) {
            if (id !== undefined)
              replyError(id, -32601, "ui/message is only available to first-party apps");
            return;
          }
          const text = extractUIMessageText(params);
          if (!text) {
            if (id !== undefined)
              replyError(id, -32602, "message text is required");
            return;
          }
          if (!opts.sendMessage) {
            if (id !== undefined)
              replyError(id, -32601, "chat messaging is unavailable");
            return;
          }
          opts.sendMessage(text).then(() => {
            if (id !== undefined)
              replyResult(id, {});
          }).catch((err) => {
            const message = err instanceof Error ? err.message : String(err);
            if (id !== undefined)
              replyError(id, -32000, message || "could not send message");
          });
          return;
        }
        case "tools/call": {
          const name = typeof params.name === "string" ? params.name : "";
          const args = isObj(params.arguments) ? params.arguments : {};
          if (firstParty) {
            if (name !== "query" && name !== "intelligence__query") {
              if (id !== undefined)
                replyError(id, -32601, "only read-only query tool is allowed");
              return;
            }
            const sql = typeof args.query === "string" ? args.query : typeof args.sql === "string" ? args.sql : "";
            const limit = typeof args.limit === "number" && Number.isFinite(args.limit) ? args.limit : undefined;
            runSQL(sql, { limit, redirectOnUnauthorized: true }).then((res) => {
              if (id !== undefined) {
                replyResult(id, {
                  isError: false,
                  structuredContent: res,
                  content: [{ type: "text", text: JSON.stringify(res) }]
                });
              }
            }).catch((err) => {
              const text = err instanceof Error ? err.message : String(err);
              if (id !== undefined) {
                replyResult(id, {
                  isError: true,
                  content: [{ type: "text", text }]
                });
              }
            });
            return;
          }
          if (!name || !card.server) {
            if (id !== undefined)
              replyError(id, -32602, "tool name is required");
            return;
          }
          callServerTool(card.server, name, args).then((res) => {
            if (id !== undefined)
              replyResult(id, res);
          }).catch((err) => {
            const text = err instanceof Error ? err.message : String(err);
            if (id !== undefined)
              replyError(id, -32601, text || "tool call refused");
          });
          return;
        }
        default:
          if (id !== undefined)
            replyError(id, -32601, "method not found");
      }
    };
    win.addEventListener("message", onMessage);
    const mq = typeof win.matchMedia === "function" ? win.matchMedia("(prefers-color-scheme: dark)") : null;
    const onThemeChange = () => {
      const { theme, variables } = currentHostTheme(doc, win);
      postToApp({
        jsonrpc: "2.0",
        method: "ui/notifications/host-context-changed",
        params: { theme, styles: { variables } }
      });
    };
    mq?.addEventListener?.("change", onThemeChange);
    return {
      element: wrap,
      iframe,
      destroy() {
        if (destroyed)
          return;
        postToApp({ jsonrpc: "2.0", method: "ui/resource-teardown", params: {} });
        destroyed = true;
        win.removeEventListener("message", onMessage);
        mq?.removeEventListener?.("change", onThemeChange);
      }
    };
  }

  // internal/web/ts/bots/chat.ts
  var INACTIVE_MS = 2 * 60000;
  var NEAR_END = 96;
  var ACTIVITY = ["wheel", "touchstart", "touchmove", "pointerdown", "pointermove", "keydown", "input"];
  function author(m) {
    if (m.role === "user") {
      if (m.originClass === "external_untrusted")
        return "agent";
      if (m.originClass === "bot")
        return "Chief of Staff";
      return "";
    }
    if (m.role === "bot")
      return m.originClass === "routine" ? "Routine" : "";
    return "";
  }
  function messageElement(m) {
    const el = document.createElement("article");
    el.className = `msg ${m.role}${m.originClass === "routine" ? " routine" : ""}`;
    el.dataset.messageId = String(m.id);
    if (m.turnId)
      el.dataset.turnId = m.turnId;
    const body = document.createElement("div");
    body.className = "md";
    body.innerHTML = m.html;
    const meta = document.createElement("div");
    meta.className = "msg-meta";
    const who = author(m);
    if (who) {
      const w = document.createElement("span");
      w.className = "msg-who";
      w.textContent = who;
      meta.append(w);
    }
    const time = document.createElement("time");
    time.dateTime = m.createdAt;
    time.dataset.format = "short";
    time.title = m.createdAt;
    time.textContent = m.createdAt;
    meta.append(time);
    el.append(body, meta);
    globalThis.localTime?.scan(el);
    return el;
  }
  var TOOL_ICON = '<svg class="tool-icon" viewBox="0 0 24 24" width="14" height="14" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M14.7 6.3a4 4 0 0 0-5.4 5.4L3 18l3 3 6.3-6.3a4 4 0 0 0 5.4-5.4l-2.6 2.6-2.4-.6-.6-2.4z"/></svg>';
  var CHEVRON = '<svg class="chev" viewBox="0 0 24 24" width="14" height="14" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="m6 9 6 6 6-6"/></svg>';
  function activityElement(a, el) {
    if (!el) {
      el = document.createElement("article");
      el.className = "msg bot streaming";
      const body = document.createElement("div");
      body.className = "md";
      el.append(body);
    }
    el.dataset.liveTurn = a.turnId;
    const body = el.querySelector(".md");
    if (body) {
      body.classList.toggle("thinking", !a.html);
      if (a.html)
        body.innerHTML = a.html;
      else
        body.textContent = "Thinking…";
    }
    const old = el.querySelector(".bot-tools");
    const wasOpen = old?.open ?? false;
    old?.remove();
    const summaryText = toolSummary(a.tools);
    if (summaryText) {
      const box = document.createElement("details");
      box.className = "bot-tools";
      box.open = wasOpen;
      const last = a.tools[a.tools.length - 1];
      if (last?.status === "running" || last?.status === "")
        box.classList.add("running");
      const summary = document.createElement("summary");
      summary.innerHTML = TOOL_ICON;
      const text = document.createElement("span");
      text.className = "tool-sum";
      text.textContent = summaryText;
      summary.append(text);
      summary.insertAdjacentHTML("beforeend", CHEVRON);
      const list = document.createElement("ul");
      for (const t of a.tools) {
        const li = document.createElement("li");
        li.className = `tool-step ${t.status || "running"}`;
        li.title = t.tool;
        li.textContent = t.label;
        list.append(li);
      }
      box.append(summary, list);
      el.prepend(box);
    }
    return el;
  }
  function addCopyButtons(root) {
    for (const pre of root.querySelectorAll(".md pre")) {
      if (pre.querySelector(".code-copy"))
        continue;
      const btn = document.createElement("button");
      btn.type = "button";
      btn.className = "code-copy";
      btn.textContent = "Copy";
      btn.setAttribute("aria-label", "Copy code");
      btn.addEventListener("click", async () => {
        const code = pre.querySelector("code")?.textContent ?? [...pre.childNodes].filter((n) => n !== btn).map((n) => n.textContent).join("");
        try {
          await navigator.clipboard.writeText(code);
          btn.textContent = "Copied";
          btn.classList.add("done");
        } catch {
          btn.textContent = "Copy failed";
        }
        setTimeout(() => {
          btn.textContent = "Copy";
          btn.classList.remove("done");
        }, 1500);
      });
      pre.append(btn);
    }
  }
  async function readAttachments(ids) {
    const out = new Map;
    const q = attachmentDataQuery(ids);
    if (!q)
      return out;
    for (const row of await querySQLRows(q, { redirectOnUnauthorized: true })) {
      const [id, media, b64] = row;
      const bin = atob(String(b64).replace(/\s/g, ""));
      const bytes = new Uint8Array(bin.length);
      for (let i = 0;i < bin.length; i++)
        bytes[i] = bin.charCodeAt(i);
      out.set(id, new Blob([bytes], { type: media }));
    }
    return out;
  }
  var PREVIEW_TYPES = ["image/png", "image/jpeg", "image/gif", "image/webp"];
  async function showAttachments(root, say = () => {}) {
    const chips = [...root.querySelectorAll(".bot-attachment[data-attachment-id]:not([data-shown])")];
    const images = [];
    for (const chip of chips) {
      chip.dataset.shown = "1";
      const id = chip.dataset.attachmentId ?? "";
      const name = chip.dataset.name || chip.textContent || "file";
      if (PREVIEW_TYPES.includes(chip.dataset.mediaType ?? "")) {
        images.push(chip);
        continue;
      }
      const btn = document.createElement("button");
      btn.type = "button";
      btn.className = "link";
      btn.textContent = name;
      btn.title = `Download ${name}`;
      btn.addEventListener("click", async () => {
        try {
          const blob = (await readAttachments([id])).get(id);
          if (!blob)
            throw new Error(`${name} is not available.`);
          const a = document.createElement("a");
          a.href = URL.createObjectURL(blob);
          a.download = name;
          document.body.append(a);
          a.click();
          a.remove();
          setTimeout(() => URL.revokeObjectURL(a.href), 60000);
        } catch (err) {
          say(err instanceof Error ? err.message : String(err), true);
        }
      });
      chip.replaceChildren(btn);
    }
    if (!images.length)
      return;
    let blobs;
    try {
      blobs = await readAttachments(images.map((c) => c.dataset.attachmentId ?? ""));
    } catch {
      return;
    }
    for (const chip of images) {
      const blob = blobs.get(chip.dataset.attachmentId ?? "");
      if (!blob)
        continue;
      const name = chip.dataset.name || chip.textContent || "image";
      const url = URL.createObjectURL(blob);
      const a = document.createElement("a");
      a.href = url;
      a.target = "_blank";
      a.rel = "noopener";
      a.title = `Open ${name}`;
      const img = document.createElement("img");
      img.src = url;
      img.alt = name;
      img.loading = "lazy";
      a.append(img);
      const caption = document.createElement("span");
      caption.textContent = name;
      chip.classList.add("image");
      chip.replaceChildren(a, caption);
    }
  }
  function mountBotChat(root, opts) {
    const say = opts.say ?? (() => {});
    const go = opts.go ?? ((url) => location.href = url);
    const log = root.querySelector("#bot-chat");
    const stateEl = root.querySelector("#bot-state");
    const cancel = root.querySelector("[data-cancel-turn]");
    const live = root.querySelector("#bot-live");
    const liveBlocks = live?.querySelector("[data-live-blocks]") ?? null;
    const liveLink = live?.querySelector("[data-live-link]") ?? null;
    const liveLabel = live?.querySelector("[data-live-label]") ?? null;
    const seen = new MessageLog([...root.querySelectorAll("#bot-chat [data-message-id]")].map((el) => Number(el.dataset.messageId)));
    let state = null;
    let turns = [];
    let starts = [];
    let liveAgent = "";
    let bubble = null;
    let bubbleText = "";
    let posted = { turn: "", text: "" };
    const mountedApps = new Map;
    const jump = root.querySelector("[data-jump-new]");
    let pinned = true;
    let lastActive = Date.now();
    let seenTop = 0;
    let seenHeight = 0;
    let anchors = [];
    const active = () => void (lastActive = Date.now());
    for (const type of ACTIVITY)
      document.addEventListener(type, active, { capture: true, passive: true });
    const follow = () => {
      if (!log)
        return;
      pinned = true;
      anchors = [];
      log.scrollTop = log.scrollHeight;
      seenTop = log.scrollTop;
      seenHeight = log.scrollHeight;
      if (jump)
        jump.hidden = true;
    };
    const findAnchors = (box) => {
      anchors = [];
      const view = box.getBoundingClientRect().top;
      const at = (el) => el.getBoundingClientRect().top - view + box.scrollTop;
      let after;
      for (let parent = box;parent; ) {
        const kids = [...parent.children];
        const i = kids.findIndex((k) => k.getBoundingClientRect().bottom > view);
        const el = kids[i];
        if (!el)
          break;
        after = kids[i + 1] ?? after;
        anchors.push({ el, at: at(el) });
        parent = el.getBoundingClientRect().top < view ? el : undefined;
      }
      if (after && anchors.at(-1)?.el.matches("img, iframe"))
        anchors.push({ el: after, at: at(after) });
    };
    const look = () => {
      if (!log)
        return;
      const top = log.scrollTop;
      const gap = log.scrollHeight - top - log.clientHeight;
      if (top !== seenTop && log.scrollHeight === seenHeight)
        active();
      if (gap < 2)
        pinned = true;
      else if (top < seenTop)
        pinned = false;
      else if (top > seenTop && gap < NEAR_END)
        pinned = true;
      if (pinned) {
        if (jump)
          jump.hidden = true;
      } else {
        const held = anchors.findLast((a) => a.el.isConnected);
        const moved = held ? held.el.getBoundingClientRect().top - log.getBoundingClientRect().top + top - held.at : 0;
        if (Math.abs(moved) >= 1)
          log.scrollTop = top + moved;
        findAnchors(log);
      }
      seenTop = log.scrollTop;
      seenHeight = log.scrollHeight;
    };
    const changed = (isNew = false) => {
      if (pinned)
        follow();
      else if (isNew && jump)
        jump.hidden = false;
      if (log)
        seenHeight = log.scrollHeight;
    };
    log?.addEventListener("scroll", look);
    jump?.addEventListener("click", follow);
    const grew = typeof ResizeObserver === "function" ? new ResizeObserver(() => {
      look();
      changed();
    }) : null;
    if (log)
      for (const el of [log, ...log.children])
        grew?.observe(el);
    const drawer = document.getElementById("bot-page-drawer");
    const drawerTitle = drawer?.querySelector("[data-drawer-title]") ?? null;
    const drawerPath = drawer?.querySelector("[data-drawer-path]") ?? null;
    const drawerLink = drawer?.querySelector("[data-drawer-link]") ?? null;
    const drawerBody = drawer?.querySelector("[data-drawer-body]") ?? null;
    const drawerEdit = drawer?.querySelector("[data-drawer-edit]") ?? null;
    drawerEdit?.addEventListener("click", () => {
      if (drawer)
        drawer.hidden = true;
      const workspace = document.getElementById("bot-workspace-drawer");
      if (workspace?.hidden)
        root.querySelector("[data-workspace-toggle]")?.click();
    });
    const closeDrawer = () => {
      if (drawer)
        drawer.hidden = true;
    };
    drawer?.querySelector("[data-drawer-close]")?.addEventListener("click", closeDrawer);
    drawer?.addEventListener("click", (e) => {
      if (e.target === drawer)
        closeDrawer();
    });
    const onKeyDown = (e) => {
      if (e.key === "Escape" && drawer && !drawer.hidden)
        closeDrawer();
    };
    document.addEventListener("keydown", onKeyDown);
    const openPageDrawer = (page) => {
      if (!drawer || !drawerBody) {
        if (page.url)
          go(page.url);
        return;
      }
      if (drawerTitle)
        drawerTitle.textContent = page.title || page.pageName || "Living Page";
      if (drawerPath)
        drawerPath.textContent = page.pagePath || "";
      if (drawerLink) {
        drawerLink.href = page.url || "#";
        drawerLink.hidden = !page.url;
      }
      if (drawerEdit) {
        drawerEdit.hidden = !page.pagePath;
        if (page.pagePath)
          drawerEdit.dataset.filePath = page.pagePath;
      }
      drawer.hidden = false;
      const existing = page.pageName ? root.querySelector(`.living-page[data-page-name="${CSS.escape(page.pageName)}"]`) : null;
      if (existing) {
        const clone = existing.cloneNode(true);
        clone.querySelector(".page-acts")?.remove();
        drawerBody.innerHTML = clone.innerHTML;
        return;
      }
      drawerBody.textContent = "Loading…";
      if (page.url) {
        fetch(page.url, { credentials: "same-origin" }).then((r) => r.ok ? r.text() : Promise.reject(new Error(`HTTP ${r.status}`))).then((html) => {
          const parsed = new DOMParser().parseFromString(html, "text/html");
          const md = parsed.querySelector(".perm .md, main .md");
          if (md) {
            drawerBody.innerHTML = md.innerHTML;
            return;
          }
          throw new Error("missing page content");
        }).catch(async () => {
          if (!page.pagePath) {
            drawerBody.textContent = "Could not load page.";
            return;
          }
          try {
            const rows = await querySQLRows(fileQuery(opts.botId, page.pagePath), { redirectOnUnauthorized: true });
            const pre = document.createElement("pre");
            pre.textContent = String(rows[0]?.[1] ?? "");
            drawerBody.replaceChildren(pre);
          } catch {
            drawerBody.textContent = "Could not load page.";
          }
        });
      }
    };
    const unmountCards = (msgEl) => {
      const prev = mountedApps.get(msgEl);
      if (prev) {
        for (const app of prev)
          app.destroy();
        mountedApps.delete(msgEl);
      }
    };
    const mountCards = (msgEl, cards) => {
      unmountCards(msgEl);
      let container = msgEl.querySelector(".bot-cards");
      if (!cards.length) {
        container?.remove();
        return;
      }
      if (!container) {
        container = document.createElement("div");
        container.className = "bot-cards";
        msgEl.append(container);
      }
      container.replaceChildren();
      const sendCardMessage = async (text) => {
        await fetchJSON("POST", `/api/bots/${encodeURIComponent(opts.botId)}/messages`, { text, threadId: opts.threadId }, { redirectOnUnauthorized: true });
      };
      const apps = [];
      for (const card of cards) {
        if (card.appUrl) {
          const app = mountMCPAppCard(card, { sendMessage: sendCardMessage });
          apps.push(app);
          container.append(app.element);
        }
      }
      if (apps.length)
        mountedApps.set(msgEl, apps);
    };
    root.querySelectorAll("[data-open-page]").forEach((btn) => btn.addEventListener("click", () => {
      const pageName = btn.dataset.openPage ?? "";
      openPageDrawer({
        title: pageName,
        pageName,
        pagePath: btn.dataset.pagePath ?? `pages/${pageName}.md`,
        url: btn.dataset.pageUrl ?? ""
      });
    }));
    if (log) {
      for (const msgEl of log.querySelectorAll("[data-message-id]")) {
        const slot = msgEl.querySelector(".bot-cards[data-cards]");
        if (!slot?.dataset.cards)
          continue;
        try {
          const parsed = JSON.parse(slot.dataset.cards);
          if (Array.isArray(parsed))
            mountCards(msgEl, parsed);
        } catch {}
      }
    }
    const dropBubble = () => {
      bubble?.remove();
      bubble = null;
    };
    const isActive = opts.isActive ?? (() => document.visibilityState === "visible" && document.hasFocus());
    let unread = true;
    const markRead = () => {
      if (!unread || !isActive())
        return;
      unread = false;
      fetchJSON("POST", `/api/bots/${encodeURIComponent(opts.botId)}/read`, {}).catch(() => {
        unread = true;
      });
    };
    const seenAgain = () => markRead();
    document.addEventListener("visibilitychange", seenAgain);
    window.addEventListener("focus", seenAgain);
    markRead();
    follow();
    if (log) {
      showAttachments(log, say);
      addCopyButtons(log);
    }
    const composer = root.querySelector("#bot-composer");
    const showState = () => {
      if (!state)
        return;
      for (const a of root.querySelectorAll("[data-thread-link]")) {
        a.toggleAttribute("data-working", state.workingThreads.includes(new URL(a.href, location.href).searchParams.get("thread") ?? ""));
      }
      if (stateEl)
        stateEl.textContent = headerStatus(state);
      root.dataset.turn = state.label === "Running" ? "running" : state.label === "Queued" ? "queued" : "";
      const cancellable = cancelTarget(state, turns) !== "";
      if (cancel)
        cancel.hidden = !cancellable;
      composer?.toggleAttribute("data-busy", cancellable);
      const running = state.label === "Running" && state.agentId !== "";
      if (live)
        live.hidden = !running;
      if (liveLink && state.agentUrl)
        liveLink.href = state.agentUrl;
      if (liveLabel)
        liveLabel.textContent = state.agentStatus === "running" ? "Thinking" : "Working";
      if (!running && liveBlocks) {
        liveBlocks.replaceChildren();
        liveAgent = "";
      }
    };
    const showActivity = (a) => {
      if (!a.turnId) {
        dropBubble();
        return;
      }
      if (a.turnId === posted.turn && a.text === posted.text)
        return;
      look();
      if (bubble && bubble.dataset.liveTurn !== a.turnId)
        dropBubble();
      bubbleText = a.text;
      log?.querySelector("[data-empty-chat]")?.remove();
      const begins = !bubble;
      bubble = activityElement(a, bubble ?? undefined);
      if (begins)
        grew?.observe(bubble);
      if (bubble.parentElement !== log || log?.lastElementChild !== bubble)
        log?.append(bubble);
      changed(begins);
    };
    const drawStarts = () => {
      if (!log)
        return;
      look();
      showStarts(log, starts, async (turnId) => {
        try {
          await fetchJSON("POST", `/api/bots/${encodeURIComponent(opts.botId)}/turns/${encodeURIComponent(turnId)}/retry`, {}, { redirectOnUnauthorized: true });
          say("");
        } catch (err) {
          say(err instanceof Error ? err.message : String(err), true);
          drawStarts();
        }
      });
      look();
      changed();
    };
    const addMessage = (m) => {
      if (m.threadId !== opts.threadId || !seen.add(m.id))
        return;
      look();
      if (Date.now() - lastActive >= INACTIVE_MS)
        pinned = true;
      log?.querySelector("[data-empty-chat]")?.remove();
      const el = messageElement(m);
      if (bubble && m.role === "bot" && m.turnId === bubble.dataset.liveTurn) {
        posted = { turn: m.turnId, text: bubbleText };
        const prose = bubble.querySelector(".md");
        for (const a of anchors)
          if (a.el === prose)
            a.el = el.querySelector(".md") ?? el;
        dropBubble();
      }
      if (bubble && bubble.parentElement === log)
        log?.insertBefore(el, bubble);
      else
        log?.append(el);
      if (m.cards?.length)
        mountCards(el, m.cards);
      linkTranscripts();
      if (starts.length)
        drawStarts();
      addCopyButtons(el);
      grew?.observe(el);
      changed(true);
      showAttachments(el, say);
      if (m.role === "bot") {
        unread = true;
        markRead();
      }
    };
    const linkTranscripts = () => {
      for (const t of turns) {
        if (!t.agentUrl)
          continue;
        for (const meta of log?.querySelectorAll(`[data-turn-id="${CSS.escape(t.id)}"] .msg-meta`) ?? []) {
          if (meta.querySelector("a[data-transcript]"))
            continue;
          const a = document.createElement("a");
          a.href = t.agentUrl;
          a.dataset.transcript = "";
          a.target = "_blank";
          a.rel = "noopener";
          a.textContent = "Transcript";
          meta.append(a);
        }
      }
    };
    const updateCards = (ev) => {
      const msgEl = log?.querySelector(`[data-message-id="${ev.messageId}"]`);
      if (!msgEl)
        return;
      look();
      mountCards(msgEl, ev.cards ?? []);
      changed();
    };
    const showBlocks = (b) => {
      if (!liveBlocks)
        return;
      if (b.reset || b.agentId !== liveAgent) {
        liveBlocks.replaceChildren();
        liveAgent = b.agentId;
      }
      for (const el of [...liveBlocks.querySelectorAll("[data-seq]")]) {
        if (Number(el.dataset.seq) >= b.from)
          el.remove();
      }
      for (const blk of b.blocks) {
        const div = document.createElement("div");
        div.dataset.seq = String(blk.seq);
        div.innerHTML = blk.html;
        liveBlocks.append(div);
      }
      liveBlocks.scrollIntoView?.({ block: "nearest" });
    };
    const stream = openSSEStream(streamURL(opts.botId, opts.threadId, opts.after), {
      events: ["bot", "turns", "starts", "message", "cards", "blocks", "activity", "ready"],
      on: {
        bot: (s) => {
          state = s;
          showState();
          renderGoalStrip(root, s);
          root.dispatchEvent(new CustomEvent("bot:state", { detail: s }));
        },
        ready: (s) => {
          state = s;
          showState();
          if (s.label !== "Running")
            dropBubble();
          renderGoalStrip(root, s);
        },
        turns: (t) => {
          turns = t.turns;
          showState();
          linkTranscripts();
        },
        starts: (s) => {
          starts = s.starts;
          drawStarts();
        },
        message: addMessage,
        cards: updateCards,
        blocks: showBlocks,
        activity: showActivity
      }
    });
    const composerBox = composer?.querySelector("textarea[name=text]") ?? null;
    const isTouchOnly = () => {
      if (typeof window === "undefined" || typeof window.matchMedia !== "function")
        return false;
      return window.matchMedia("(pointer: coarse)").matches && !window.matchMedia("(pointer: fine)").matches && !window.matchMedia("(any-pointer: fine)").matches;
    };
    let hasFiles = () => false;
    const markEmpty = () => {
      composer?.toggleAttribute("data-empty", (composerBox?.value.trim() ?? "") === "" && !hasFiles());
    };
    const autoGrow = () => {
      if (!composerBox)
        return;
      markEmpty();
      look();
      composerBox.style.height = composerBox.value === "" ? "" : "auto";
      if (composerBox.value !== "")
        composerBox.style.height = Math.min(composerBox.scrollHeight, 176) + "px";
      if (log && !pinned)
        log.scrollTop = seenTop;
      changed();
    };
    composerBox?.addEventListener("input", autoGrow);
    const longPlaceholder = composerBox?.placeholder ?? "";
    const shortPlaceholder = composerBox?.dataset.shortPlaceholder ?? "";
    const narrow = typeof window.matchMedia === "function" ? window.matchMedia("(max-width: 520px)") : null;
    const fitPlaceholder = () => {
      if (composerBox && shortPlaceholder)
        composerBox.placeholder = narrow?.matches ? shortPlaceholder : longPlaceholder;
    };
    fitPlaceholder();
    narrow?.addEventListener?.("change", fitPlaceholder);
    const panel = composer?.querySelector("#bot-attachments") ?? null;
    const attachSlot = composer?.querySelector("#bot-attach-slot") ?? null;
    const files = composer && composerBox && panel && globalThis.imageAttachments ? globalThis.imageAttachments(composerBox, composer, { panel, action: attachSlot, compact: true }) : null;
    if (files) {
      hasFiles = () => files.hasFiles();
      if (panel && typeof MutationObserver === "function")
        new MutationObserver(markEmpty).observe(panel, { childList: true, subtree: true });
    }
    markEmpty();
    composerBox?.addEventListener("keydown", (e) => {
      if (e.key !== "Enter" || e.shiftKey || e.altKey || e.isComposing || e.keyCode === 229 || e.repeat || e.defaultPrevented)
        return;
      const mod = e.metaKey || e.ctrlKey;
      if (!mod && isTouchOnly())
        return;
      e.preventDefault();
      const send = composer?.querySelector("button[type=submit]");
      if (send?.disabled)
        return;
      const words = composerBox.value.trim();
      if (!words && !files?.hasFiles())
        return;
      composer?.requestSubmit();
    });
    composer?.addEventListener("submit", async (e) => {
      e.preventDefault();
      const box = composerBox;
      const send = composer.querySelector("button[type=submit]");
      if (send?.disabled)
        return;
      const words = box?.value.trim() ?? "";
      if (!box || !words && !files?.hasFiles())
        return;
      if (send)
        send.disabled = true;
      files?.setDisabled(true);
      follow();
      try {
        const text = files?.hasFiles() ? await files.prompt(words) : words;
        await fetchJSON("POST", `/api/bots/${encodeURIComponent(opts.botId)}/messages`, { text, threadId: opts.threadId }, { redirectOnUnauthorized: true });
        box.value = "";
        autoGrow();
        files?.clear();
        say("");
      } catch (err) {
        say(err instanceof Error ? err.message : String(err), true);
      } finally {
        if (send)
          send.disabled = false;
        files?.setDisabled(false);
      }
    });
    root.querySelectorAll("[data-new-thread]").forEach((btn) => btn.addEventListener("click", async () => {
      try {
        const th = await fetchJSON("POST", `/api/bots/${encodeURIComponent(opts.botId)}/threads`, { title: "" }, { redirectOnUnauthorized: true });
        go(`/bots/${encodeURIComponent(opts.slug)}?thread=${encodeURIComponent(th.id)}`);
      } catch (err) {
        say(err instanceof Error ? err.message : String(err), true);
      }
    }));
    const threadMenu = root.querySelector("[data-thread-menu]");
    const closeMenuOutside = (e) => {
      if (threadMenu?.open && !threadMenu.contains(e.target))
        threadMenu.open = false;
    };
    const closeMenuOnEscape = (e) => {
      if (e.key === "Escape" && threadMenu?.open) {
        threadMenu.open = false;
        threadMenu.querySelector("summary")?.focus();
      }
    };
    document.addEventListener("click", closeMenuOutside);
    document.addEventListener("keydown", closeMenuOnEscape);
    threadMenu?.querySelectorAll("[data-open-page]").forEach((b) => b.addEventListener("click", () => threadMenu.open = false));
    cancel?.addEventListener("click", async () => {
      const id = state ? cancelTarget(state, turns) : "";
      if (!id)
        return;
      cancel.disabled = true;
      try {
        await fetchJSON("POST", `/api/bots/${encodeURIComponent(opts.botId)}/turns/${encodeURIComponent(id)}/cancel`, {}, { redirectOnUnauthorized: true });
        say("Turn canceled.");
      } catch (err) {
        say(err instanceof Error ? err.message : String(err), true);
      } finally {
        cancel.disabled = false;
      }
    });
    return {
      close: () => {
        for (const type of ACTIVITY)
          document.removeEventListener(type, active, { capture: true });
        document.removeEventListener("keydown", onKeyDown);
        document.removeEventListener("click", closeMenuOutside);
        document.removeEventListener("keydown", closeMenuOnEscape);
        document.removeEventListener("visibilitychange", seenAgain);
        window.removeEventListener("focus", seenAgain);
        for (const apps of mountedApps.values()) {
          for (const app of apps)
            app.destroy();
        }
        mountedApps.clear();
        grew?.disconnect();
        stream.close();
      },
      get state() {
        return state;
      }
    };
  }

  // internal/web/ts/bots/gatetest.ts
  function el(tag, text = "", className = "") {
    const e = document.createElement(tag);
    if (text)
      e.textContent = text;
    if (className)
      e.className = className;
    return e;
  }
  function verdict(res) {
    if (!res.ok)
      return ["Fails: the routine would not run", "red"];
    return res.wakeAgent ? ["Wakes the agent", "blue"] : ["Skips: no model run", "green"];
  }
  function gateTestView(res) {
    const box = el("div", "", "gate-result");
    const head = el("p");
    const [label, color] = verdict(res);
    const badge = el("span", label, "badge " + color);
    badge.dataset.gateVerdict = "";
    const facts = [res.validJson ? "valid JSON" : "not valid JSON", `wakeAgent ${res.wakeAgent}`, `exit ${res.exitCode}`];
    if (res.durationMs)
      facts.push(`${res.durationMs} ms`);
    if (res.host)
      facts.push(`on ${res.host}`);
    head.append(badge, " ", el("span", facts.join(" · "), "meta"));
    box.append(head);
    if (res.error)
      box.append(el("p", res.error, "warn"));
    if (res.summary)
      box.append(el("p", res.summary));
    if (res.data !== null && res.data !== undefined)
      box.append(el("pre", JSON.stringify(res.data)));
    for (const [name, text] of [["stdout", res.stdout], ["stderr", res.stderr]]) {
      const d = el("details");
      d.open = name === "stderr" ? text !== "" : !res.ok;
      d.append(el("summary", name, "meta"));
      const pre = el("pre", text || "(empty)");
      pre.dataset[name === "stdout" ? "gateStdout" : "gateStderr"] = "";
      d.append(pre);
      box.append(d);
    }
    return box;
  }
  async function testGate(url, body, button, out, say) {
    button.disabled = true;
    const was = button.textContent;
    button.textContent = "Testing…";
    try {
      const res = await fetchJSON("POST", url, body, { redirectOnUnauthorized: true });
      if (out) {
        out.replaceChildren(gateTestView(res));
        out.hidden = false;
      }
    } catch (err) {
      say(err instanceof Error ? err.message : String(err), true);
    } finally {
      button.disabled = false;
      button.textContent = was;
    }
  }
  function mountGateTests(root, base, say) {
    root.querySelectorAll("[data-test-gate]").forEach((b) => b.addEventListener("click", () => {
      const routine = b.dataset.testGate ?? "";
      const scope = b.closest("form, [data-routine]");
      const out = scope?.querySelector("[data-gate-result]") ?? null;
      if (routine) {
        testGate(`${base}/routines/${encodeURIComponent(routine)}/test-gate`, {}, b, out, say);
        return;
      }
      const input = b.closest("form")?.querySelector("[name=gateCommand]");
      const gateCommand = input?.value.trim() ?? "";
      if (!gateCommand) {
        say("Write a gate command to test first.", true);
        return;
      }
      testGate(`${base}/test-gate`, { gateCommand }, b, out, say);
    }));
  }

  // internal/web/ts/bots/inspector.ts
  var browserTz = () => Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC";
  var message = (err) => err instanceof Error ? err.message : String(err);
  function value(form, name) {
    const el = form.elements.namedItem(name);
    if (el instanceof HTMLInputElement || el instanceof HTMLTextAreaElement || el instanceof HTMLSelectElement)
      return el.value;
    return "";
  }
  function checked(form, name) {
    const el = form.elements.namedItem(name);
    return el instanceof HTMLInputElement && el.checked;
  }
  function botFormValues(form) {
    const preset = form.querySelector("select[name=preset]");
    const opt = preset?.selectedOptions[0];
    return {
      name: value(form, "name"),
      emoji: value(form, "emoji"),
      slug: value(form, "slug"),
      role: value(form, "role"),
      template: opt?.dataset.template ?? "",
      primary: checked(form, "primary"),
      modelGroup: value(form, "modelGroup"),
      bgModelGroup: value(form, "bgModelGroup"),
      model: value(form, "model"),
      thinking: value(form, "thinking"),
      bgModel: value(form, "bgModel"),
      bgThinking: value(form, "bgThinking"),
      runtime: value(form, "runtime"),
      host: value(form, "host"),
      notifyPolicy: value(form, "notifyPolicy"),
      quietStart: value(form, "quietStart"),
      quietEnd: value(form, "quietEnd"),
      quietTz: value(form, "quietTz"),
      repo: value(form, "repo"),
      repoUrl: value(form, "repoUrl")
    };
  }
  function routineFormValues(form) {
    return {
      name: value(form, "name"),
      instructions: value(form, "instructions"),
      cadence: form.querySelector("[name=cadence]:checked")?.value ?? "cron",
      cron: value(form, "cron"),
      tz: value(form, "tz"),
      every: value(form, "every"),
      at: value(form, "at"),
      gateCommand: value(form, "gateCommand"),
      overlapPolicy: value(form, "overlapPolicy"),
      modelClass: value(form, "modelClass"),
      maxConsecutiveFailures: value(form, "maxConsecutiveFailures"),
      isolatedSession: checked(form, "isolatedSession")
    };
  }
  function selectTab(root, tab) {
    const tabs = [...root.querySelectorAll("[data-tab]")];
    if (!tabs.some((t) => t.dataset.tab === tab))
      return;
    for (const t of tabs)
      t.setAttribute("aria-selected", String(t.dataset.tab === tab));
    for (const p of root.querySelectorAll("[data-panel]"))
      p.hidden = p.dataset.panel !== tab;
  }
  function mountInspector(root, botId, say, reload = () => location.reload()) {
    const base = `/api/bots/${encodeURIComponent(botId)}`;
    const drawer = root.querySelector("#bot-workspace-drawer");
    const toggles = root.querySelectorAll("[data-workspace-toggle]");
    const setDrawerOpen = (open) => {
      if (!drawer)
        return;
      drawer.hidden = !open;
      toggles.forEach((b) => b.setAttribute("aria-expanded", String(open)));
    };
    toggles.forEach((b) => b.addEventListener("click", () => setDrawerOpen(drawer?.hidden === true)));
    root.querySelectorAll("[data-workspace-tab]").forEach((b) => b.addEventListener("click", () => {
      selectTab(root, b.dataset.workspaceTab ?? "");
      setDrawerOpen(true);
    }));
    drawer?.querySelector("[data-workspace-close]")?.addEventListener("click", () => setDrawerOpen(false));
    drawer?.addEventListener("click", (e) => {
      if (e.target === drawer)
        setDrawerOpen(false);
    });
    document.addEventListener("keydown", (e) => {
      if (e.key === "Escape" && drawer && !drawer.hidden)
        setDrawerOpen(false);
    });
    root.querySelectorAll("[data-tab]").forEach((t) => t.addEventListener("click", () => {
      selectTab(root, t.dataset.tab ?? "");
      history.replaceState(null, "", "#" + (t.dataset.tab ?? ""));
    }));
    const hash = location.hash.replace(/^#/, "");
    if (hash && root.querySelector(`[data-tab="${CSS.escape(hash)}"]`)) {
      selectTab(root, hash);
      setDrawerOpen(true);
    }
    root.querySelectorAll("[data-show-page]").forEach((b) => b.addEventListener("click", () => {
      for (const a of root.querySelectorAll("[data-page-name]"))
        a.hidden = a.dataset.pageName !== b.dataset.showPage;
    }));
    const editor = root.querySelector("#bot-editor");
    const text = editor?.querySelector("[data-editor-text]") ?? null;
    const pathEl = editor?.querySelector("[data-editor-path]") ?? null;
    const metaEl = editor?.querySelector("[data-editor-meta]") ?? null;
    const revs = editor?.querySelector("[data-editor-revisions]") ?? null;
    let open = null;
    const show = (f, content, meta) => {
      open = f;
      if (pathEl)
        pathEl.textContent = f.path;
      if (metaEl)
        metaEl.textContent = meta;
      if (text)
        text.value = content;
      revs?.replaceChildren();
      if (editor) {
        editor.hidden = false;
        editor.scrollIntoView?.({ block: "nearest" });
      }
    };
    const openFile = async (path) => {
      try {
        const rows = await querySQLRows(fileQuery(botId, path), { redirectOnUnauthorized: true });
        const r = rows[0];
        if (!r) {
          say(`${path} is gone.`, true);
          return;
        }
        show({ path, sha256: String(r[2]) }, String(r[1] ?? ""), `revision ${String(r[3])} · by ${String(r[4])}`);
      } catch (err) {
        say(message(err), true);
      }
    };
    root.addEventListener("click", (e) => {
      const b = e.target?.closest("[data-file-path]");
      if (b?.dataset.filePath)
        openFile(b.dataset.filePath);
    });
    root.querySelectorAll("[data-new-file-go]").forEach((b) => b.addEventListener("click", () => {
      const kind = b.dataset.newFileGo ?? "";
      const input = root.querySelector(`input[data-new-file="${kind}"]`);
      const path = newFilePath(kind, input?.value ?? "");
      if (!path) {
        say("Give it a name first.", true);
        return;
      }
      show({ path, sha256: "new" }, newFileContent(kind, input?.value ?? ""), "new file");
    }));
    editor?.querySelector("[data-editor-close]")?.addEventListener("click", () => {
      editor.hidden = true;
      open = null;
    });
    editor?.querySelector("[data-editor-save]")?.addEventListener("click", async () => {
      if (!open || !text)
        return;
      try {
        await fetchJSON("PUT", `${base}/files`, { path: open.path, content: text.value, expectSha256: open.sha256 }, { redirectOnUnauthorized: true });
        say(`Saved ${open.path}.`);
        reload();
      } catch (err) {
        say(message(err), true);
      }
    });
    editor?.querySelector("[data-editor-delete]")?.addEventListener("click", async () => {
      if (!open || open.sha256 === "new" || !confirm(`Delete ${open.path}? Its revisions stay.`))
        return;
      try {
        await fetchJSON("DELETE", `${base}/files`, { path: open.path }, { redirectOnUnauthorized: true });
        reload();
      } catch (err) {
        say(message(err), true);
      }
    });
    editor?.querySelector("[data-editor-history]")?.addEventListener("click", async () => {
      if (!open || !revs)
        return;
      try {
        const rows = await querySQLRows(revisionsQuery(botId, open.path), { redirectOnUnauthorized: true });
        revs.replaceChildren(...rows.map((r) => {
          const li = document.createElement("li");
          const b = document.createElement("button");
          b.type = "button";
          b.className = "btn sm";
          b.textContent = `rev ${String(r[0])}`;
          b.addEventListener("click", () => {
            if (text)
              text.value = String(r[6] ?? "");
          });
          const t = document.createElement("time");
          t.dateTime = String(r[4]);
          t.dataset.format = "short";
          t.textContent = String(r[4]);
          const meta = document.createElement("span");
          meta.className = "meta";
          meta.textContent = ` ${String(r[1])} by ${String(r[2])} (${String(r[3])}) · ${String(r[5])} bytes · `;
          li.append(b, meta, t);
          return li;
        }));
        if (!rows.length)
          revs.textContent = "No revisions.";
      } catch (err) {
        say(message(err), true);
      }
    });
    const q = root.querySelector("#bot-memory-q");
    const hits = root.querySelector("#bot-memory-hits");
    const search = async () => {
      if (!q || !hits)
        return;
      const term = q.value.trim();
      if (!term) {
        hits.replaceChildren();
        return;
      }
      try {
        const rows = await querySQLRows(searchQuery(botId, term), { redirectOnUnauthorized: true });
        hits.replaceChildren(...rows.map((r) => {
          const li = document.createElement("li");
          const b = document.createElement("button");
          b.type = "button";
          b.className = "link";
          b.dataset.filePath = String(r[0]);
          b.textContent = String(r[0]);
          const snip = document.createElement("div");
          snip.className = "meta";
          for (const seg of highlightSegments(String(r[1] ?? ""))) {
            if (seg.hit) {
              const m = document.createElement("mark");
              m.textContent = seg.text;
              snip.append(m);
            } else
              snip.append(seg.text);
          }
          li.append(b, snip);
          return li;
        }));
        if (!rows.length)
          hits.textContent = "Nothing matches.";
      } catch (err) {
        say(message(err), true);
      }
    };
    root.querySelector("[data-memory-search]")?.addEventListener("click", () => void search());
    q?.addEventListener("keydown", (e) => {
      if (e.key === "Enter") {
        e.preventDefault();
        search();
      }
    });
    const rform = root.querySelector("[data-routine-form]");
    if (rform)
      mountRoutineForm(rform, base, say, reload);
    mountGateTests(root, base, say);
    root.querySelectorAll("[data-routine-action]").forEach((b) => b.addEventListener("click", async () => {
      if (b.dataset.confirm && !confirm(b.dataset.confirm))
        return;
      const id = encodeURIComponent(b.dataset.routineId ?? "");
      const action = b.dataset.routineAction;
      b.disabled = true;
      try {
        if (action === "run") {
          await fetchJSON("POST", `${base}/routines/${id}/run`, {}, { redirectOnUnauthorized: true });
          say("Queued: its turn shows in the chat.");
        } else if (action === "pause" || action === "resume") {
          await fetchJSON("PUT", `${base}/routines/${id}`, { status: action === "pause" ? "paused" : "active" }, { redirectOnUnauthorized: true });
        } else if (action === "delete") {
          await fetchJSON("DELETE", `${base}/routines/${id}`, undefined, { redirectOnUnauthorized: true });
        }
        if (action !== "run")
          reload();
      } catch (err) {
        say(message(err), true);
      } finally {
        b.disabled = false;
      }
    }));
    root.querySelectorAll("[data-routine-edit]").forEach((b) => b.addEventListener("click", () => {
      if (!rform)
        return;
      fillRoutineForm(rform, b.dataset);
      rform.scrollIntoView?.({ block: "nearest" });
    }));
    const settings = root.querySelector("[data-bot-settings]");
    settings?.addEventListener("submit", async (e) => {
      e.preventDefault();
      try {
        await fetchJSON("PUT", base, botPatch(botFormValues(settings), browserTz()), { redirectOnUnauthorized: true });
        say("Saved.");
        reload();
      } catch (err) {
        say(message(err), true);
      }
    });
    root.querySelectorAll("[data-bot-action]").forEach((b) => b.addEventListener("click", async () => {
      if (b.dataset.confirm && !confirm(b.dataset.confirm))
        return;
      try {
        if (b.dataset.botAction === "archive") {
          await fetchJSON("DELETE", base, undefined, { redirectOnUnauthorized: true });
          location.href = "/bots";
          return;
        }
        await fetchJSON("PUT", base, { status: b.dataset.botAction === "pause" ? "paused" : "active" }, { redirectOnUnauthorized: true });
        reload();
      } catch (err) {
        say(message(err), true);
      }
    }));
  }
  function showCadence(form) {
    const kind = form.querySelector("[name=cadence]:checked")?.value ?? "cron";
    form.querySelectorAll("[data-cadence]").forEach((el) => {
      el.hidden = el.dataset.cadence !== kind;
    });
  }
  function setValue(form, name, v) {
    const el = form.elements.namedItem(name);
    if (el instanceof HTMLInputElement || el instanceof HTMLTextAreaElement || el instanceof HTMLSelectElement)
      el.value = v;
  }
  function fillRoutineForm(form, d) {
    setValue(form, "id", d.routineEdit ?? "");
    setValue(form, "name", d.name ?? "");
    setValue(form, "instructions", d.instructions ?? "");
    setValue(form, "cron", d.cron ?? "");
    setValue(form, "tz", d.tz ?? "");
    setValue(form, "every", d.every ?? "");
    setValue(form, "at", d.at ? localInputValue(d.at) : "");
    setValue(form, "gateCommand", d.gate ?? "");
    setValue(form, "overlapPolicy", d.overlap ?? "skip");
    setValue(form, "modelClass", d.modelClass ?? "background");
    setValue(form, "maxConsecutiveFailures", d.maxFailures ?? "3");
    const iso = form.elements.namedItem("isolatedSession");
    if (iso instanceof HTMLInputElement)
      iso.checked = d.isolated === "true";
    const kind = d.cron ? "cron" : d.every ? "every" : d.at ? "at" : "cron";
    form.querySelectorAll("[name=cadence]").forEach((r) => r.checked = r.value === kind);
    const title = form.querySelector("[data-routine-form-title]");
    if (title)
      title.textContent = `Edit ${d.name ?? "routine"}`;
    showCadence(form);
  }
  function isolateNewRoutine(form) {
    const iso = form.elements.namedItem("isolatedSession");
    if (iso instanceof HTMLInputElement)
      iso.checked = true;
    const title = form.querySelector("[data-routine-form-title]");
    if (title)
      title.textContent = "New routine";
  }
  function mountRoutineForm(form, base, say, reload) {
    form.querySelectorAll("[name=cadence]").forEach((r) => r.addEventListener("change", () => showCadence(form)));
    showCadence(form);
    const tz = form.elements.namedItem("tz");
    if (tz instanceof HTMLInputElement)
      tz.placeholder = browserTz();
    if (!value(form, "id"))
      isolateNewRoutine(form);
    form.addEventListener("reset", () => {
      setTimeout(() => {
        isolateNewRoutine(form);
        showCadence(form);
      });
    });
    form.addEventListener("submit", async (e) => {
      e.preventDefault();
      const id = value(form, "id");
      const spec = routineSpec(routineFormValues(form), browserTz());
      try {
        if (id)
          await fetchJSON("PUT", `${base}/routines/${encodeURIComponent(id)}`, spec, { redirectOnUnauthorized: true });
        else
          await fetchJSON("POST", `${base}/routines`, spec, { redirectOnUnauthorized: true });
        reload();
      } catch (err) {
        say(message(err), true);
      }
    });
  }

  // internal/web/ts/bots/roster.ts
  function localizeInboxTimes(root, now = new Date) {
    for (const el of root.querySelectorAll("time[data-inbox-time]")) {
      const at = new Date(el.dateTime || el.getAttribute("datetime") || "");
      if (!isNaN(at))
        el.textContent = inboxTime(at, now);
    }
  }
  function mountRosterSearch(root) {
    localizeInboxTimes(root);
    const input = root.querySelector("[data-roster-search]");
    if (!input)
      return;
    const hero = root.querySelector("[data-bot-hero]");
    const filter = () => {
      const q = input.value;
      const searching = q.trim() !== "";
      root.toggleAttribute("data-searching", searching);
      if (hero)
        hero.hidden = searching;
      for (const row of root.querySelectorAll(".bot-row[data-bot-search]")) {
        row.hidden = !matchesRosterFilter(row.dataset.botSearch ?? "", q);
      }
    };
    input.addEventListener("input", filter);
  }
  function mountRoster(root, say, go = (u) => location.href = u) {
    mountRosterSearch(root);
    const modal = root.querySelector("#bot-new-modal");
    const form = root.querySelector("form[data-bot-form=create]");
    if (!form)
      return;
    const host = modal ?? form;
    const toggles = root.querySelectorAll("[data-bots-new]");
    const setOpen = (open) => {
      host.hidden = !open;
      toggles.forEach((t) => t.setAttribute("aria-expanded", String(open)));
      if (open)
        form.querySelector("input[name=name]")?.focus();
    };
    toggles.forEach((t) => t.addEventListener("click", () => setOpen(host.hidden === true)));
    modal?.addEventListener("click", (e) => {
      if (e.target === modal)
        setOpen(false);
    });
    document.addEventListener("keydown", (e) => {
      if (e.key === "Escape" && !host.hidden)
        setOpen(false);
    });
    const field = (name) => form.querySelector(`[name=${name}]`);
    const name = field("name");
    const slug = field("slug");
    const emoji = field("emoji");
    const role = field("role");
    const preset = field("preset");
    const pills = [...form.querySelectorAll("[data-starter]")];
    let slugEdited = false;
    slug?.addEventListener("input", () => slugEdited = slug.value !== "");
    name?.addEventListener("input", () => {
      if (slug && !slugEdited)
        slug.value = slugify(name.value);
    });
    let lastRole = "";
    const syncPills = () => {
      const cur = preset?.value ?? "";
      for (const p of pills)
        p.setAttribute("aria-pressed", String(p.dataset.starter === cur));
    };
    const applyPreset = () => {
      const opt = preset?.selectedOptions[0];
      if (!opt)
        return;
      if (emoji)
        emoji.value = opt.dataset.emoji ?? "";
      if (role && (role.value === "" || role.value === lastRole))
        role.value = opt.dataset.role ?? "";
      lastRole = opt.dataset.role ?? "";
      if (name && !name.value)
        name.placeholder = opt.textContent ?? "";
      syncPills();
    };
    preset?.addEventListener("change", applyPreset);
    for (const p of pills) {
      p.addEventListener("click", () => {
        if (preset && p.dataset.starter) {
          preset.value = p.dataset.starter;
          applyPreset();
        }
      });
    }
    applyPreset();
    form.addEventListener("submit", async (e) => {
      e.preventDefault();
      const submit = form.querySelector("button[type=submit]");
      if (submit)
        submit.disabled = true;
      say("Creating bot…");
      try {
        const b = await fetchJSON("POST", "/api/bots", botSpec(botFormValues(form), Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC"), { redirectOnUnauthorized: true });
        go("/bots/" + encodeURIComponent(b.slug));
      } catch (err) {
        say(err instanceof Error ? err.message : String(err), true);
        if (submit)
          submit.disabled = false;
      }
    });
  }

  // internal/web/ts/bots.ts
  function say(text, warn) {
    const progress = document.getElementById("progress");
    if (!progress) {
      if (warn)
        alert(text);
      return;
    }
    progress.textContent = text;
    progress.className = warn ? "progress warn" : "progress meta";
  }
  function start() {
    const main = document.querySelector("main[data-page]");
    if (!main)
      return;
    if (main.dataset.page === "bots") {
      mountRoster(main, say);
      return;
    }
    if (main.dataset.page !== "bot")
      return;
    mountRosterSearch(main);
    const botId = main.dataset.botId ?? "";
    mountInspector(main, botId, say);
    const goals = mountGoals(main, botId, say);
    main.addEventListener("bot:state", () => {
      const drawer = main.querySelector("#bot-workspace-drawer");
      const tab = main.querySelector('[data-tab="goals"]');
      if (drawer && !drawer.hidden && tab?.getAttribute("aria-selected") === "true") {
        goals.refresh();
      }
    });
    if (main.hasAttribute("data-archived"))
      return;
    mountBotChat(main, {
      botId,
      slug: main.dataset.botSlug ?? "",
      threadId: main.dataset.threadId ?? "",
      after: Number(main.dataset.after ?? "0"),
      say
    });
    const composer = document.getElementById("bot-composer");
    const actionsRow = document.getElementById("bot-composer-actions") ?? composer;
    const text = document.getElementById("bot-text");
    const mic = document.getElementById("dictate");
    const tokenPath = composer?.dataset.dictation;
    const dictation = window.dictation;
    if (tokenPath && text && mic && actionsRow && composer instanceof HTMLFormElement && dictation) {
      dictation({
        text,
        tokenPath,
        mic,
        row: actionsRow,
        large: true,
        label: () => "Send",
        send: () => composer.requestSubmit(),
        warn: (m) => say(m, true)
      });
    }
  }
  if (document.readyState === "complete")
    start();
  else
    document.addEventListener("DOMContentLoaded", start);
})();
