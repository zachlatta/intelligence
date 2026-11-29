// Live workflow run approval & monitoring cards in the Grimm thread.
// State comes from the Grimm SSE stream's `workflow_runs` event (rows of grimm_workflow_run_status).
// Approve and Reject call the existing browser-only proposal routes (/api/workflow-proposals/{id}/approve|reject);
// Edit input calls /api/grimm/sessions/{id}/workflow-requests/{pid}/input (also browser-only);
// Inline clarification replies call /api/workflow-runs/{run_id}/reply (browser-session-only; sign-off stays on the run page).
"use strict";
(() => {
const runsByProposal = new Map();
const editState = new Map();  // proposal_id -> { open, draft, saving, error, actionError }
const replyState = new Map(); // proposal_id -> { draft, sending, error }
const busyState = new Map();  // proposal_id -> string ("Approving…", "Rejecting…")
const expandedInputs = new Set();

function esc(s) {
  return String(s ?? "").replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]));
}

function sessionID() {
  const root = document.getElementById("grimm");
  return root ? root.dataset.session || "" : "";
}

function shortTime(iso) {
  return iso ? new Date(iso).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" }) : "";
}

async function postJSON(path, body) {
  const r = await fetch(path, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
  if (r.status === 401) {
    location.href = "/login?next=" + encodeURIComponent(location.pathname);
    throw new Error("signed out");
  }
  const text = await r.text();
  let data = {};
  try { data = text ? JSON.parse(text) : {}; } catch (_) { data = { error: text }; }
  if (!r.ok) throw new Error(data.error || data.message || `${r.status} ${r.statusText}`);
  return data;
}

function statusMeta(r) {
  if (!r) return { cls: "pending", label: "Pending approval" };
  if (r.run_id && r.run_status) {
    if (r.run_status === "running" && r.sent_back) {
      return { cls: "warn", label: "Sent back" };
    }
    if (r.run_status === "waiting") {
      const ak = r.ask_kind || (r.require_human_signoff || r.step_kind === "signoff" ? "signoff" : "");
      if (ak === "signoff") return { cls: "waiting", label: "Waiting on Zach · sign-off" };
      if (ak === "secret") return { cls: "waiting", label: "Waiting on Zach · secret" };
      return { cls: "waiting", label: "Waiting on Zach" };
    }
    const map = {
      queued: ["queued", "Queued"],
      finding_project: ["running", "Finding project"],
      starting: ["running", "Starting"],
      running: ["running", "Running"],
      stalled: ["warn", "Stalled"],
      succeeded: ["done", "Succeeded"],
      failed: ["error", "Failed"],
      canceled: ["muted", "Canceled"],
    };
    const m = map[r.run_status] || ["muted", r.run_status];
    return { cls: m[0], label: m[1] };
  }
  const pmap = {
    pending: ["pending", "Pending approval"],
    applied: ["running", "Approved"],
    rejected: ["muted", "Rejected"],
    withdrawn: ["muted", "Withdrawn"],
    expired: ["muted", "Expired"],
    stale: ["warn", "Stale"],
  };
  const m = pmap[r.proposal_status] || ["muted", r.proposal_status || "Pending"];
  return { cls: m[0], label: m[1] };
}

function stepBadge(s) {
  const cls = `gw-step gw-step-${esc(s.outcome || "pending")}` + (s.kind === "gate" || s.kind === "signoff" ? " gw-step-gate" : "");
  const icon = { passed: "✓", skipped: "–", current: "●", waiting: "?", failed: "✕", stalled: "!", canceled: "×", pending: "○" }[s.outcome] || "○";
  const kindTag = s.kind === "gate" ? "gate" : s.kind === "signoff" ? "sign-off" : "";
  return `<span class="${cls}" title="${esc(s.title)}${kindTag ? " (" + kindTag + ")" : ""}: ${esc(s.outcome)}"><i>${icon}</i>${esc(s.title || s.id)}${kindTag ? `<small>${kindTag}</small>` : ""}</span>`;
}

function guidanceKindLabel(kind) {
  if (kind === "reply") return "Grimm reply";
  if (kind === "cancel") return "Canceled via Grimm";
  return "Grimm input";
}

function populateCard(node, it, r) {
  const data = (it && it.data) || {};
  const pid = (r && r.proposal_id) || data.proposalId || "";
  const wfName = (r && r.workflow_name) || data.workflowName || "Workflow";
  const host = (r && r.host) || data.host || "";
  const summary = (r && r.summary) || (it && it.body) || "";
  const input = (r && r.input) || "";
  const st = statusMeta(r);
  const busy = busyState.get(pid) || "";
  const ed = editState.get(pid);
  const rp = replyState.get(pid) || { draft: "", sending: false, error: "" };
  const isPending = !r || r.proposal_status === "pending";

  node.className = `gw-card gw-st-${st.cls}`;
  node.dataset.proposalId = pid;

  let headRight = `<span class="gw-badge gw-badge-${st.cls}"><i></i>${esc(st.label)}</span>`;
  let links = "";
  if (r && r.run_id) {
    links = `<a class="gw-link" href="/workflow-runs/${esc(r.run_id)}">Open run →</a><a class="gw-link muted" href="/workflows">Workflows</a>`;
  } else if (pid) {
    links = `<a class="gw-link muted" href="/workflow-proposals/${esc(pid)}">Review proposal →</a>`;
  }

  let bodyHTML = "";
  if (summary) {
    bodyHTML += `<div class="gw-summary">${esc(summary)}</div>`;
  }

  // Input preview or inline editor
  if (ed && ed.open && isPending) {
    bodyHTML += `<div class="gw-edit">
      <label class="gw-edit-label">Task input</label>
      <textarea class="gw-edit-area" rows="5" ${ed.saving ? "disabled" : ""}>${esc(ed.draft)}</textarea>
      ${ed.error ? `<div class="gw-err" role="alert">${esc(ed.error)}</div>` : ""}
      <div class="gw-actions">
        <button type="button" class="btn sm primary gw-save-edit" ${ed.saving ? "disabled" : ""}>${ed.saving ? "Saving…" : "Save input"}</button>
        <button type="button" class="btn sm ghost gw-cancel-edit" ${ed.saving ? "disabled" : ""}>Cancel</button>
      </div>
    </div>`;
  } else if (input) {
    const long = input.length > 260 || input.split("\n").length > 4;
    const open = expandedInputs.has(pid);
    const shown = long && !open ? input.slice(0, 260) + "…" : input;
    bodyHTML += `<div class="gw-input-wrap"><pre class="gw-input">${esc(shown)}</pre>${long ? `<button type="button" class="gw-more">${open ? "Show less" : "Show full input"}</button>` : ""}</div>`;
  }

  // Live run progress: current step, gates, queue reason, waiting/sign-off callout, Grimm guidance log, deliverables, error
  if (r && r.run_id) {
    if (r.step_count > 0 && r.run_step >= 0) {
      const idx = Math.min(r.run_step + 1, r.step_count);
      const kindSuffix = r.step_kind && r.step_kind !== "step" ? ` · ${r.step_kind === "signoff" ? "sign-off" : r.step_kind}` : "";
      bodyHTML += `<div class="gw-progress">
        <span class="gw-step-now">Step ${idx}/${r.step_count}: <b>${esc(r.step_title || r.step_id)}</b>${esc(kindSuffix)}</span>
        ${r.run_updated_at ? `<span class="gw-time">${esc(shortTime(r.run_updated_at))}</span>` : ""}
      </div>`;
    }
    const steps = Array.isArray(r.steps) ? r.steps : [];
    if (steps.length) {
      bodyHTML += `<div class="gw-steps">${steps.map(stepBadge).join("")}</div>`;
    }
    if (r.run_status === "queued" && r.queue_reason) {
      bodyHTML += `<div class="gw-callout gw-callout-info"><b>Queued:</b> ${esc(r.queue_reason)}</div>`;
    }
    if (r.run_status === "waiting") {
      const askKind = r.ask_kind || (r.require_human_signoff || r.step_kind === "signoff" ? "signoff" : "clarification");
      if (askKind === "signoff") {
        bodyHTML += `<div class="gw-callout gw-callout-signoff">
          <div class="gw-callout-head">
            <b>Sign-off waiting on you <span class="gw-tag-browser">browser sign-off only</span></b>
            <a class="btn sm primary" href="/workflow-runs/${esc(r.run_id)}">Review &amp; sign off</a>
          </div>
          ${r.run_note ? `<pre class="gw-callout-note">${esc(r.run_note)}</pre>` : (r.waiting_on ? `<p class="gw-callout-note">${esc(r.waiting_on)}</p>` : "")}
        </div>`;
      } else if (askKind === "secret") {
        bodyHTML += `<div class="gw-callout gw-callout-wait">
          <div class="gw-callout-head">
            <b>Secret requested <span class="gw-tag-browser">browser only</span></b>
            <a class="btn sm primary" href="/workflow-runs/${esc(r.run_id)}">Provide secret on run</a>
          </div>
          ${r.run_note ? `<pre class="gw-callout-note">${esc(r.run_note)}</pre>` : (r.waiting_on ? `<p class="gw-callout-note">${esc(r.waiting_on)}</p>` : "")}
        </div>`;
      } else {
        bodyHTML += `<div class="gw-callout gw-callout-wait">
          <div class="gw-callout-head">
            <b>Question waiting on you</b>
            <a class="btn sm ghost" href="/workflow-runs/${esc(r.run_id)}">Open run</a>
          </div>
          ${r.run_note ? `<pre class="gw-callout-note">${esc(r.run_note)}</pre>` : (r.waiting_on ? `<p class="gw-callout-note">${esc(r.waiting_on)}</p>` : "")}
          <div class="gw-reply-form">
            <textarea class="gw-reply-area" rows="2" placeholder="Reply directly to this run…" ${rp.sending ? "disabled" : ""}>${esc(rp.draft)}</textarea>
            ${rp.error ? `<div class="gw-err" role="alert">${esc(rp.error)}</div>` : ""}
            <div class="gw-actions">
              <button type="button" class="btn sm primary gw-reply-send" ${rp.sending ? "disabled" : ""}>${rp.sending ? "Sending…" : "Send reply"}</button>
            </div>
          </div>
        </div>`;
      }
    }
    const grimmEvents = Array.isArray(r.grimm_events) ? r.grimm_events : [];
    if (grimmEvents.length) {
      bodyHTML += `<div class="gw-guidance">
        <div class="gw-guidance-head">Grimm mid-run guidance (${grimmEvents.length})</div>
        <ul class="gw-guidance-list">${grimmEvents.map((ev) => `<li class="gw-guidance-item gw-guidance-${esc(ev.kind || "input")}">
          <div class="gw-guidance-meta"><span class="gw-guidance-kind">${esc(guidanceKindLabel(ev.kind))}</span>${ev.at ? `<span class="gw-time">${esc(shortTime(ev.at))}</span>` : ""}</div>
          <div class="gw-guidance-text">${esc(ev.text || "")}</div>
        </li>`).join("")}</ul>
      </div>`;
    }
    if (r.run_status === "succeeded" && (r.done_summary || (Array.isArray(r.deliverables) && r.deliverables.length))) {
      const delivs = Array.isArray(r.deliverables) ? r.deliverables : [];
      bodyHTML += `<div class="gw-callout gw-callout-done">
        ${r.done_summary ? `<div class="gw-callout-note">${esc(r.done_summary)}</div>` : ""}
        ${delivs.length ? `<div class="gw-delivs"><b>Deliverables:</b> ${delivs.map((d) => `<code>${esc(d)}</code>`).join(" ")}</div>` : ""}
      </div>`;
    }
    if (r.run_error) {
      bodyHTML += `<div class="gw-callout gw-callout-err"><b>${r.run_status === "stalled" ? "Stalled" : "Error"}:</b> ${esc(r.run_error)}</div>`;
    }
  } else if (r && r.proposal_status === "stale") {
    bodyHTML += `<div class="gw-callout gw-callout-err">The workflow definition changed after this request. Ask Grimm to request it again.</div>`;
  }

  // Pending actions
  if (isPending && !(ed && ed.open) && pid) {
    bodyHTML += `<div class="gw-actions">
      <button type="button" class="btn sm primary gw-approve" ${busy ? "disabled" : ""}>${busy === "Approving…" ? "Approving…" : "Approve & start"}</button>
      <button type="button" class="btn sm ghost gw-edit-btn" ${busy ? "disabled" : ""}>Edit input</button>
      <button type="button" class="btn sm danger gw-reject" ${busy ? "disabled" : ""}>${busy === "Rejecting…" ? "Rejecting…" : "Reject"}</button>
    </div>`;
  }
  if (ed && ed.actionError) {
    bodyHTML += `<div class="gw-err" role="alert">${esc(ed.actionError)}</div>`;
  }

  node.innerHTML = `<div class="gw-head">
      <div class="gw-title-wrap">
        <span class="gw-ico" aria-hidden="true">⚡</span>
        <span class="gw-title">${esc(wfName)}</span>
        ${host ? `<code class="gw-host">${esc(host)}</code>` : ""}
      </div>
      ${headRight}
    </div>
    <div class="gw-body">${bodyHTML}</div>
    <div class="gw-foot">
      <span class="gw-meta">${r && r.decided_at ? `Decided ${esc(shortTime(r.decided_at))}` : (r && r.created_at ? `Requested ${esc(shortTime(r.created_at))}` : "Workflow request")}</span>
      <div class="gw-links">${links}</div>
    </div>`;

  // Wire buttons
  const moreBtn = node.querySelector(".gw-more");
  if (moreBtn) {
    moreBtn.addEventListener("click", () => {
      if (expandedInputs.has(pid)) expandedInputs.delete(pid); else expandedInputs.add(pid);
      populateCard(node, it, runsByProposal.get(pid) || r);
    });
  }
  const appBtn = node.querySelector(".gw-approve");
  if (appBtn) {
    appBtn.addEventListener("click", async () => {
      busyState.set(pid, "Approving…");
      editState.delete(pid);
      populateCard(node, it, runsByProposal.get(pid) || r);
      try {
        await postJSON(`/api/workflow-proposals/${encodeURIComponent(pid)}/approve`, {});
      } catch (e) {
        editState.set(pid, { open: false, actionError: e.message });
      } finally {
        busyState.delete(pid);
        populateCard(node, it, runsByProposal.get(pid) || r);
      }
    });
  }
  const rejBtn = node.querySelector(".gw-reject");
  if (rejBtn) {
    rejBtn.addEventListener("click", async () => {
      busyState.set(pid, "Rejecting…");
      editState.delete(pid);
      populateCard(node, it, runsByProposal.get(pid) || r);
      try {
        await postJSON(`/api/workflow-proposals/${encodeURIComponent(pid)}/reject`, {});
      } catch (e) {
        editState.set(pid, { open: false, actionError: e.message });
      } finally {
        busyState.delete(pid);
        populateCard(node, it, runsByProposal.get(pid) || r);
      }
    });
  }
  const editBtn = node.querySelector(".gw-edit-btn");
  if (editBtn) {
    editBtn.addEventListener("click", () => {
      editState.set(pid, { open: true, draft: input, saving: false, error: "" });
      populateCard(node, it, runsByProposal.get(pid) || r);
      const ta = node.querySelector(".gw-edit-area");
      if (ta) ta.focus();
    });
  }
  const cancelBtn = node.querySelector(".gw-cancel-edit");
  if (cancelBtn) {
    cancelBtn.addEventListener("click", () => {
      editState.delete(pid);
      populateCard(node, it, runsByProposal.get(pid) || r);
    });
  }
  const saveBtn = node.querySelector(".gw-save-edit");
  if (saveBtn) {
    saveBtn.addEventListener("click", async () => {
      const ta = node.querySelector(".gw-edit-area");
      const val = ta ? ta.value.trim() : "";
      if (!val) {
        editState.set(pid, { open: true, draft: ta ? ta.value : "", saving: false, error: "Input cannot be empty." });
        populateCard(node, it, runsByProposal.get(pid) || r);
        return;
      }
      editState.set(pid, { open: true, draft: val, saving: true, error: "" });
      populateCard(node, it, runsByProposal.get(pid) || r);
      try {
        await postJSON(`/api/grimm/sessions/${encodeURIComponent(sessionID())}/workflow-requests/${encodeURIComponent(pid)}/input`, { input: val });
        editState.delete(pid);
        const cur = runsByProposal.get(pid);
        if (cur) cur.input = val;
      } catch (e) {
        editState.set(pid, { open: true, draft: val, saving: false, error: e.message });
      }
      populateCard(node, it, runsByProposal.get(pid) || r);
    });
  }
  const replyArea = node.querySelector(".gw-reply-area");
  if (replyArea) {
    replyArea.addEventListener("input", () => {
      const cur = replyState.get(pid) || { draft: "", sending: false, error: "" };
      replyState.set(pid, { ...cur, draft: replyArea.value, error: "" });
    });
  }
  const replyBtn = node.querySelector(".gw-reply-send");
  if (replyBtn && r && r.run_id) {
    replyBtn.addEventListener("click", async () => {
      const ta = node.querySelector(".gw-reply-area");
      const val = ta ? ta.value.trim() : "";
      if (!val) {
        replyState.set(pid, { draft: ta ? ta.value : "", sending: false, error: "Reply cannot be empty." });
        populateCard(node, it, runsByProposal.get(pid) || r);
        return;
      }
      replyState.set(pid, { draft: val, sending: true, error: "" });
      populateCard(node, it, runsByProposal.get(pid) || r);
      try {
        await postJSON(`/api/workflow-runs/${encodeURIComponent(r.run_id)}/reply`, { text: val });
        replyState.delete(pid);
      } catch (e) {
        replyState.set(pid, { draft: val, sending: false, error: e.message });
      }
      populateCard(node, it, runsByProposal.get(pid) || r);
    });
  }
}

const threadItemsByProposal = new Map();

function renderCard(it) {
  const pid = (it && it.data && it.data.proposalId) || "";
  if (pid) threadItemsByProposal.set(pid, it);
  const node = document.createElement("div");
  populateCard(node, it, runsByProposal.get(pid));
  return node;
}

function firstLine(s) {
  const t = String(s || "").trim();
  if (!t) return "";
  const line = t.split("\n").map((x) => x.trim()).find(Boolean) || "";
  return line.length > 140 ? line.slice(0, 140) + "…" : line;
}

function isFinishedItem(r) {
  if (!r) return false;
  if (r.run_id) {
    return r.run_status === "succeeded" || r.run_status === "failed" || r.run_status === "canceled";
  }
  return r.proposal_status !== "pending" && r.proposal_status !== "applied";
}

function activeRank(r) {
  if (r.run_id) {
    if (r.run_status === "waiting") return 0;
    if (r.run_status === "stalled" || (r.run_status === "running" && r.sent_back)) return 1;
    if (r.run_status === "running" || r.run_status === "starting" || r.run_status === "finding_project") return 2;
    if (r.run_status === "queued") return 3;
    return 5;
  }
  return r.proposal_status === "pending" ? 4 : 5;
}

function itemTime(r) {
  const iso = r.run_finished_at || r.run_updated_at || r.decided_at || r.created_at || "";
  const ms = iso ? Date.parse(iso) : 0;
  return Number.isFinite(ms) ? ms : 0;
}

function displayTitle(r) {
  return (r.run_title || r.summary || firstLine(r.input) || r.workflow_name || "Workflow").trim();
}

function panelDetail(r) {
  if (r.run_id) {
    if (r.run_status === "queued" && r.queue_reason) {
      return { cls: "info", text: r.queue_reason };
    }
    if (r.run_status === "running" && r.sent_back) {
      const reason = firstLine(r.last_back_reason);
      return { cls: "warn", text: reason ? `Sent back: ${reason}` : "Sent back to earlier step" };
    }
    if (r.run_status === "waiting") {
      const why = firstLine(r.waiting_on || r.run_note);
      if (why) return { cls: "warn", text: why };
    }
    if ((r.run_status === "failed" || r.run_status === "stalled") && r.run_error) {
      return { cls: r.run_status === "failed" ? "err" : "warn", text: firstLine(r.run_error) };
    }
    return null;
  }
  if (r.proposal_status === "withdrawn" && r.withdraw_reason) {
    return { cls: "muted", text: firstLine(r.withdraw_reason) };
  }
  if (r.proposal_status === "stale") {
    return { cls: "warn", text: "Workflow changed since proposal" };
  }
  return null;
}

function renderPanelItem(r) {
  const st = statusMeta(r);
  const title = displayTitle(r);
  const href = r.run_id
    ? `/workflow-runs/${esc(r.run_id)}`
    : (r.proposal_id ? `/workflow-proposals/${esc(r.proposal_id)}` : "/workflows");
  const wfName = r.workflow_name || "Workflow";
  const host = r.host || "";
  const stepText = (r.run_id && r.step_count > 0 && r.run_step >= 0)
    ? `${Math.min(r.run_step + 1, r.step_count)}/${r.step_count}${r.step_title || r.step_id ? " · " + (r.step_title || r.step_id) : ""}`
    : "";
  const detail = panelDetail(r);
  const linkTag = r.link_kind === "interacted"
    ? `<span class="g-wf-tag" title="Grimm sent input or reply to this run">interacted</span>`
    : (!r.run_id ? `<span class="g-wf-tag">proposal</span>` : "");
  const key = r.run_id || r.proposal_id || "";

  return `<article class="g-wf-item g-wf-st-${esc(st.cls)}" data-wf-key="${esc(key)}" data-link-kind="${esc(r.link_kind || "requested")}">
    <div class="g-wf-top">
      <a class="g-wf-title" href="${href}" title="${esc(title)}">${esc(title)}</a>
      <span class="g-wf-badge g-wf-badge-${esc(st.cls)}"><i></i>${esc(st.label)}</span>
    </div>
    <div class="g-wf-meta">
      <span class="g-wf-name">${esc(wfName)}</span>
      ${host ? `<code class="g-wf-host">${esc(host)}</code>` : ""}
      ${stepText ? `<span class="g-wf-step" title="Step ${esc(stepText)}">${esc(stepText)}</span>` : ""}
      ${linkTag}
      <a class="g-wf-open" href="${href}" aria-label="${r.run_id ? "Open run" : "Review proposal"}">${r.run_id ? "Run ↗" : "Proposal ↗"}</a>
    </div>
    ${detail ? `<div class="g-wf-detail g-wf-detail-${esc(detail.cls)}" title="${esc(detail.text)}">${esc(detail.text)}</div>` : ""}
  </article>`;
}

function renderPanel(items) {
  const panel = document.getElementById("g-workflows-panel");
  if (!panel) return;
  const list = (items || []).filter(Boolean);
  const right = document.getElementById("g-right");
  const activeEl = document.getElementById("g-workflows-active");
  const finDetails = document.getElementById("g-workflows-finished");
  const finCountEl = document.getElementById("g-workflows-finished-count");
  const finListEl = document.getElementById("g-workflows-finished-list");
  const summaryEl = document.getElementById("g-workflows-summary");
  const tabCountEl = document.getElementById("g-wf-count");

  if (!list.length) {
    panel.hidden = true;
    if (right) right.classList.remove("has-workflows");
    if (tabCountEl) {
      tabCountEl.textContent = "";
      tabCountEl.hidden = true;
      tabCountEl.classList.remove("is-waiting");
    }
    return;
  }

  panel.hidden = false;
  if (right) right.classList.add("has-workflows");

  const active = [];
  const finished = [];
  for (const r of list) {
    if (isFinishedItem(r)) finished.push(r);
    else active.push(r);
  }
  active.sort((a, b) => (activeRank(a) - activeRank(b)) || (itemTime(b) - itemTime(a)));
  finished.sort((a, b) => itemTime(b) - itemTime(a));

  let waiting = 0, running = 0, queued = 0, pending = 0;
  for (const r of active) {
    if (r.run_id) {
      if (r.run_status === "waiting") waiting++;
      else if (r.run_status === "queued") queued++;
      else running++;
    } else if (r.proposal_status === "pending") {
      pending++;
    }
  }
  if (summaryEl) {
    const parts = [];
    if (waiting) parts.push(`${waiting} waiting`);
    if (running) parts.push(`${running} running`);
    if (queued) parts.push(`${queued} queued`);
    if (pending) parts.push(`${pending} pending`);
    if (!parts.length && finished.length) parts.push(`${finished.length} finished`);
    summaryEl.textContent = parts.join(" · ");
  }
  if (tabCountEl) {
    if (active.length) {
      tabCountEl.textContent = `⚡${active.length}`;
      tabCountEl.hidden = false;
      tabCountEl.classList.toggle("is-waiting", waiting > 0);
    } else {
      tabCountEl.textContent = "";
      tabCountEl.hidden = true;
      tabCountEl.classList.remove("is-waiting");
    }
  }

  if (activeEl) {
    activeEl.innerHTML = active.map(renderPanelItem).join("");
  }
  if (finDetails && finCountEl && finListEl) {
    finDetails.hidden = finished.length === 0;
    finCountEl.textContent = finished.length ? `(${finished.length})` : "";
    finListEl.innerHTML = finished.map(renderPanelItem).join("");
  }
}

function update(items) {
  const list = items || [];
  for (const r of list) {
    if (!r || !r.proposal_id) continue;
    runsByProposal.set(r.proposal_id, r);
    const node = document.querySelector(`.gw-card[data-proposal-id="${CSS.escape(r.proposal_id)}"]`);
    if (node) {
      // Do not clobber an active inline edit or inline reply textarea while typing.
      const ed = editState.get(r.proposal_id);
      if (ed && ed.open && r.proposal_status === "pending") continue;
      const activeEl = document.activeElement;
      if (activeEl && node.contains(activeEl) && activeEl.classList.contains("gw-reply-area") && r.run_status === "waiting") continue;
      populateCard(node, threadItemsByProposal.get(r.proposal_id), r);
    }
  }
  renderPanel(list);
}

window.grimmRuns = { renderCard, update, renderPanel };
})();
