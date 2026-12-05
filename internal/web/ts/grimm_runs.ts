// Live workflow run approval, inline ask & prefill cards in the Grimm thread and Workflows panel.
// State comes from the Grimm SSE stream's `workflow_runs` event (rows of grimm_workflow_run_status).
// All human decisions use browser-session-only JSON routes:
// - Approve & Deny (with reason): POST /api/workflow-proposals/{id}/approve|reject; a run proposal's
//   declared secret slots are filled on its card and sent with the approval (never in transcript)
// - Approve all (a group of plain pending proposals): POST /api/workflow-proposals/approve-batch
// - Edit proposal (brief/summary/repo/host): PUT /api/grimm/sessions/{id}/workflow-requests/{pid}
// - Dismiss Grimm prefill: POST /api/grimm/sessions/{id}/workflow-prefills/{prefillId}/dismiss
// - Answer clarification / Approve sign-off / Send back: POST /api/workflow-runs/{run_id}/reply
// - Submit requested secrets: POST /api/workflow-runs/{run_id}/secrets (password inputs only; never in transcript)
// - Approve / Deny a Grimm session's request to steer a run: POST /api/grimm/sessions/{id}/run-links/{link_id}/approve|deny
// Rows are keyed by item_key: the proposal id, else the run id (a tracked or attached run without a proposal).

import { querySQLRows } from "./api/client";
import {
  approveDevboxProposal,
  approveWorkflowProposalsBatch,
  decideGrimmRunLink,
  decideWorkflowProposal,
  denyDevboxProposal,
  dismissGrimmWorkflowPrefill,
  editGrimmWorkflowRequest,
  proposeDevbox,
  replyToWorkflowRun,
  submitWorkflowRunSecrets,
} from "./api/grimm";
import type { WorkflowLaunchSecretSubmission, WorkflowSecretSubmission } from "./api/types.gen";
import type {
  DevboxProposal,
  GrimmMessageAttachment,
  GrimmProposalPrefill,
  GrimmSecretSlot,
  GrimmThreadItem,
  GrimmThreadItemData,
  GrimmWorkflowItem,
  GrimmWorkflowStep,
} from "./grimm/types";
import type { DagNode } from "./workflow_dag/model";
import type { DagAction, DagController } from "./workflow_dag/view";

interface SteerActionState {
  busy?: string;
  error?: string;
}

interface EditState {
  open: boolean;
  summary?: string;
  input?: string;
  repo?: string;
  host?: string;
  saving?: boolean;
  error?: string;
  actionError?: string;
}

interface DenyState {
  open: boolean;
  reason: string;
  sending: boolean;
  error: string;
}

interface ReplyState {
  draft: string;
  touched: boolean;
  prefillId: string;
  sending: boolean;
  error: string;
}

interface HostCatalog {
  hosts: string[];
  reposByHost: Map<string, string[]>;
}

interface AskRenderOptions {
  compact?: boolean;
  tray?: boolean;
}

interface ProposalRenderOptions {
  inputPreviewHTML?: string;
  editRows?: number;
}

interface InlineItemRenderOptions {
  compact?: boolean;
  tray?: boolean;
  note?: string;
}

const runsByProposal = new Map<string, GrimmWorkflowItem>();   // item key -> row of grimm_session_workflow_items
const devboxProposalsById = new Map<string, DevboxProposal>(); // proposal id -> row of devbox_proposal_status
const devboxDrafts = new Map<string, {
  idleTimeoutMin: number;
  hardLifetimeMin: number;
  spendCapUsd: number;
  reposText: string;
  reposTouched?: boolean;
  busy?: string;
  error?: string;
}>();
const steerItemsByLink = new Map<string, GrimmThreadItem>();   // link_id -> thread item (workflow_steer)
const steerState = new Map<string, SteerActionState>();        // scope key -> { busy, error }

// dataKey is a thread card's item key (proposal id, else run id), as itemKey is a row's.
function dataKey(data: GrimmThreadItemData | null | undefined): string {
  if (!data) return "";
  return data.itemKey || data.proposalId || data.runId || "";
}

function isSteerPending(r: GrimmWorkflowItem | null | undefined): boolean {
  return !!(r && r.mode === "steer" && r.link_status === "pending");
}

// isReleased: the session untracked the run (a run it requested keeps its row, read-only).
function isReleased(r: GrimmWorkflowItem | null | undefined): boolean {
  return !!(r && r.link_status === "released");
}

const editState = new Map<string, EditState>();   // proposal_id -> { open, summary, input, repo, host, saving, error, actionError }
const denyState = new Map<string, DenyState>();   // proposal_id -> { open, reason, sending, error }
const replyState = new Map<string, ReplyState>(); // key -> { draft, touched, prefillId, sending, error } (NEVER holds secret values)
const busyState = new Map<string, string>();      // proposal_id -> string ("Approving…", "Denying…", "Applying…")
// launchSecretDrafts is what Zach has typed into a pending proposal's launch secret fields, by
// proposal id and slot index, kept only so a live rerender of the card (or its other copy in the
// tray) does not wipe it. Values live in memory and in field values only, never in markup or
// attributes, and are dropped once the proposal is approved, denied or no longer pending.
const launchSecretDrafts = new Map<string, string[]>();
const expandedInputs = new Set<string>();

let hostCatalog: HostCatalog | null = null;       // { hosts: string[], reposByHost: Map<string, string[]> }
let hostCatalogPromise: Promise<HostCatalog> | null = null;

const escMap: Record<string, string> = { "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" };
function esc(s: unknown): string {
  return String(s ?? "").replace(/[&<>"']/g, (c) => escMap[c] ?? c);
}

function errMsg(e: unknown): string {
  return e instanceof Error ? e.message : String(e ?? "");
}

function sessionID(): string {
  const root = document.getElementById("grimm");
  return root ? root.dataset.session || "" : "";
}

function secretsConfigured(): boolean {
  const root = document.getElementById("grimm");
  return !root || root.dataset.secretsConfigured !== "false";
}

function shortTime(iso: string | undefined): string {
  return iso ? new Date(iso).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" }) : "";
}

function renderMarkdown(text: string): string {
  if (!text) return "";
  if (typeof window.grimmMd === "function") {
    return `<div class="gw-md">${window.grimmMd(text)}</div>`;
  }
  return `<pre class="gw-callout-note">${esc(text)}</pre>`;
}

function extractRepoPrefix(input: string | undefined): string {
  const lines = String(input || "").trim().split("\n");
  const first = lines[0];
  if (first !== undefined && /^repo:/i.test(first.trim())) {
    return first.trim().slice(5).trim();
  }
  return "";
}

function stripRepoPrefix(input: string | undefined): string {
  const lines = String(input || "").trim().split("\n");
  const first = lines[0];
  if (first !== undefined && /^repo:/i.test(first.trim())) {
    return lines.slice(1).join("\n").trim();
  }
  return String(input || "").trim();
}

function shortRepo(repo: string | undefined): string {
  const s = String(repo || "").trim().replace(/\/+$/, "");
  if (!s) return "";
  const parts = s.split("/");
  return parts.length > 2 ? "…/" + parts.slice(-2).join("/") : s;
}

function querySQL(sql: string): Promise<unknown[]> {
  return querySQLRows(sql, { redirectOnUnauthorized: true });
}

function loadHostCatalog(): Promise<HostCatalog> {
  if (hostCatalog) return Promise.resolve(hostCatalog);
  if (hostCatalogPromise) return hostCatalogPromise;
  hostCatalogPromise = (async () => {
    const hosts: string[] = [];
    const reposByHost = new Map<string, string[]>();
    try {
      const [hRows, rRows] = await Promise.all([
        querySQL("SELECT name FROM host_status WHERE NOT archived AND coalesce(availability, 'offline') <> 'archived' AND NOT (ephemeral AND coalesce(availability, 'offline') = 'provisioning') ORDER BY name"),
        querySQL("SELECT host, directory FROM host_repositories ORDER BY host, directory"),
      ]);
      for (const row of hRows) {
        const h = Array.isArray(row) ? row[0] : (row as Record<string, unknown> | null)?.name;
        if (h) hosts.push(String(h));
      }
      for (const row of rRows) {
        const h = Array.isArray(row) ? row[0] : (row as Record<string, unknown> | null)?.host;
        const d = Array.isArray(row) ? row[1] : (row as Record<string, unknown> | null)?.directory;
        if (h && d) {
          const hs = String(h);
          const list = reposByHost.get(hs);
          if (list) list.push(String(d));
          else reposByHost.set(hs, [String(d)]);
        }
      }
    } catch (_) {
      // Fallback gracefully if /api/sql is unavailable in a unit test harness.
    }
    hostCatalog = { hosts, reposByHost };
    return hostCatalog;
  })();
  return hostCatalogPromise;
}

// askingZach says a run with status waits on Zach's answer to its ask: waiting, or a V2 run parked
// for his sign-off (parked_signoff), which reads as a sign-off ask.
export function askingZach(status: string | null | undefined): boolean {
  return status === "waiting" || status === "parked_signoff";
}

function statusMeta(r: GrimmWorkflowItem | null | undefined, compact?: boolean): { cls: string; label: string } {
  if (!r) return { cls: "pending", label: "Pending approval" };
  if (r.run_id && r.run_status) {
    if (r.run_status === "running" && r.sent_back) {
      return { cls: "warn", label: "Sent back" };
    }
    if (askingZach(r.run_status)) {
      const ak = r.ask_kind || (r.require_human_signoff || r.step_kind === "signoff" ? "signoff" : "");
      if (ak === "signoff") return { cls: "waiting", label: "Waiting on Zach · sign-off" };
      if (ak === "secret") return { cls: "waiting", label: "Waiting on Zach · secret" };
      return { cls: "waiting", label: "Waiting on Zach" };
    }
    const map: Record<string, [string, string]> = {
      waiting_dependency: ["queued", "Waiting on dep"],
      dependency_blocked: ["error", "Blocked on dep"],
      queued: ["queued", "Queued"],
      finding_project: ["running", "Finding project"],
      starting: ["running", "Starting"],
      running: ["running", "Running"],
      stalled: ["warn", "Stalled"],
      succeeded: ["done", "Succeeded"],
      failed: ["error", "Failed"],
      canceled: ["muted", "Canceled"],
    };
    const m = map[r.run_status];
    return m ? { cls: m[0], label: m[1] } : { cls: "muted", label: r.run_status };
  }
  const pmap: Record<string, [string, string]> = {
    pending: ["pending", "Pending approval"],
    applied: ["running", "Approved"],
    rejected: ["muted", "Denied"],
    withdrawn: ["muted", "Withdrawn"],
    expired: ["muted", "Expired"],
    stale: ["warn", compact ? "Stale" : "Stale (workflow changed)"],
  };
  const m = r.proposal_status ? pmap[r.proposal_status] : undefined;
  return m ? { cls: m[0], label: m[1] } : { cls: "muted", label: r.proposal_status || "Pending" };
}

function stepBadge(s: GrimmWorkflowStep): string {
  const cls = `gw-step gw-step-${esc(s.outcome || "pending")}` + (s.kind === "gate" || s.kind === "signoff" ? " gw-step-gate" : "");
  const icons: Record<string, string> = {
    passed: "✓",
    skipped: "–",
    current: "●",
    waiting: "?",
    failed: "✕",
    stalled: "!",
    canceled: "×",
    pending: "○",
  };
  const icon = (s.outcome ? icons[s.outcome] : undefined) || "○";
  const kindTag = s.kind === "gate" ? "gate" : s.kind === "signoff" ? "sign-off" : "";
  return `<span class="${cls}" title="${esc(s.title)}${kindTag ? " (" + kindTag + ")" : ""}: ${esc(s.outcome)}"><i>${icon}</i>${esc(s.title || s.id)}${kindTag ? `<small>${kindTag}</small>` : ""}</span>`;
}

function guidanceKindLabel(kind: string | undefined): string {
  if (kind === "reply") return "Grimm reply";
  if (kind === "cancel") return "Canceled via Grimm";
  return "Grimm input";
}

function recommendationLabel(rec: string | undefined): string {
  if (rec === "approve") return "Recommends: Approve";
  if (rec === "send_back") return "Recommends: Send back";
  if (rec === "deny") return "Recommends: Deny";
  if (rec === "answer") return "Drafted answer";
  return "";
}

function syncAskPrefillState(key: string, r: GrimmWorkflowItem): ReplyState {
  const pf = r && r.ask_prefill;
  let rp = replyState.get(key);
  if (!rp) {
    rp = { draft: "", touched: false, prefillId: "", sending: false, error: "" };
    replyState.set(key, rp);
  }
  if (pf && pf.id && pf.id !== rp.prefillId) {
    rp.prefillId = pf.id;
    if (!rp.touched && pf.reply_text) {
      rp.draft = pf.reply_text;
    }
  }
  return rp;
}

function renderAskBlock(r: GrimmWorkflowItem, key: string, opts?: AskRenderOptions): string {
  const askKind = r.ask_kind || (r.require_human_signoff || r.step_kind === "signoff" ? "signoff" : "clarification");
  const isSignoff = askKind === "signoff" || !!r.require_human_signoff || r.step_kind === "signoff";
  const pendingSecrets = Array.isArray(r.pending_secrets) ? r.pending_secrets : [];
  const hasSecrets = pendingSecrets.length > 0;
  const rp = syncAskPrefillState(key, r);
  const pf = r.ask_prefill;
  const secOK = secretsConfigured();
  const compact = !!(opts && opts.compact);
  const isTray = !!(opts && opts.tray);

  let title = "Question waiting on you";
  let calloutCls = "gw-callout-wait";
  if (isSignoff) {
    title = "Sign-off waiting on you";
    calloutCls = "gw-callout-signoff";
  } else if (hasSecrets) {
    title = pendingSecrets.length === 1 ? "Secret requested" : "Secrets requested";
  }

  let html = `<div class="gw-callout ${calloutCls}${compact ? " gw-callout-compact" : ""}" data-ask-key="${esc(key)}">`;
  if (!compact) {
    html += `<div class="gw-callout-head">
      <b>${esc(title)}${isSignoff || hasSecrets ? ` <span class="gw-tag-browser">Zach only</span>` : ""}</b>
      <a class="btn sm ghost" href="/workflow-runs/${esc(r.run_id)}">Open run</a>
    </div>`;
  }

  if (r.run_note) {
    html += isTray ? `<div class="gw-tray-note">${esc(firstLine(r.run_note))}</div>` : renderMarkdown(r.run_note);
  } else if (r.waiting_on) {
    html += `<p class="gw-callout-note">${esc(isTray ? firstLine(r.waiting_on) : r.waiting_on)}</p>`;
  }

  if (pf && pf.id) {
    const recText = recommendationLabel(pf.recommendation);
    const matchesDraft = !pf.reply_text || rp.draft === pf.reply_text;
    if (isTray || compact) {
      html += `<div class="gw-tray-prefill" data-prefill-id="${esc(pf.id)}">
        <span class="gw-prefill-tag">Grimm</span>
        ${recText ? `<span class="gw-prefill-rec gw-prefill-rec-${esc(pf.recommendation)}">${esc(recText)}</span>` : ""}
        ${pf.note ? `<span class="gw-prefill-note">${esc(firstLine(pf.note))}</span>` : ""}
        ${pf.reply_text && !matchesDraft ? `<button type="button" class="gw-more gw-use-ask-prefill">Use draft</button>` : ""}
        <button type="button" class="gw-more gw-dismiss-prefill" data-prefill-id="${esc(pf.id)}">Dismiss</button>
      </div>`;
    } else {
      html += `<div class="gw-prefill" data-prefill-id="${esc(pf.id)}">
        <div class="gw-prefill-head">
          <span class="gw-prefill-tag">Grimm suggestion</span>
          ${recText ? `<span class="gw-prefill-rec gw-prefill-rec-${esc(pf.recommendation)}">${esc(recText)}</span>` : ""}
        </div>
        ${pf.note ? `<div class="gw-prefill-note">${esc(pf.note)}</div>` : ""}
        ${pf.reply_text && !matchesDraft ? `<pre class="gw-prefill-preview">${esc(pf.reply_text)}</pre>` : ""}
        <div class="gw-actions">
          ${pf.reply_text && !matchesDraft ? `<button type="button" class="btn sm ghost gw-use-ask-prefill">Use draft</button>` : ""}
          <button type="button" class="btn sm ghost gw-dismiss-prefill" data-prefill-id="${esc(pf.id)}">Dismiss</button>
        </div>
      </div>`;
    }
  }

  if (hasSecrets) {
    html += `<div class="gw-secret-box">
      <div class="gw-secret-meta">Encrypted by Intelligence; fetched only with this run's host key and never saved in chat transcripts or run events.</div>
      ${!secOK ? `<div class="gw-err" role="alert">Secret storage is not configured on this server (<code>INTELLIGENCE_SECRETS_KEY</code>). You can still send a plain reply.</div>` : ""}
      ${pendingSecrets.map((sec) => {
        const fid = `gw-sec-${esc(key)}-${esc(sec.id)}`;
        return `<div class="gw-secret-field">
          <label for="${fid}"><b>${esc(sec.name)}</b>${sec.username ? ` <span class="gw-meta">(username: <code>${esc(sec.username)}</code>)</span>` : ""}</label>
          ${sec.purpose ? `<div class="gw-secret-purpose">${esc(sec.purpose)}</div>` : ""}
          <div class="gw-secret-row">
            ${sec.multiline
              ? `<textarea id="${fid}" class="gw-secret-input gw-secret-multiline masked" data-secret-id="${esc(sec.id)}" autocomplete="off" autocorrect="off" autocapitalize="off" spellcheck="false" rows="3" placeholder="Paste secret value" ${!secOK || rp.sending ? "disabled" : ""}></textarea>`
              : `<input id="${fid}" type="password" class="gw-secret-input" data-secret-id="${esc(sec.id)}" autocomplete="new-password" autocorrect="off" autocapitalize="off" spellcheck="false" placeholder="Enter secret value" ${!secOK || rp.sending ? "disabled" : ""}>`}
            <button type="button" class="btn sm ghost gw-toggle-secret" data-secret-target="${fid}" ${!secOK ? "disabled" : ""}>Show</button>
          </div>
        </div>`;
      }).join("")}
    </div>`;
  }

  const placeholder = hasSecrets
    ? "Optional non-secret note (never paste secret values here)…"
    : (isSignoff
      ? "Optional note with approval, or explain what to change when sending back…"
      : "Reply directly to this run…");

  html += `<div class="gw-reply-form">
    ${!isTray && !compact && pf && pf.reply_text && !rp.touched ? `<div class="gw-prefill-hint">Prefilled by Grimm — edit before sending.</div>` : ""}
    <textarea class="gw-reply-area" rows="${isTray || compact ? 1 : 2}" placeholder="${esc(placeholder)}" ${rp.sending ? "disabled" : ""}>${esc(rp.draft)}</textarea>
    ${rp.error ? `<div class="gw-err" role="alert">${esc(rp.error)}</div>` : ""}
    <div class="gw-actions">`;

  if (hasSecrets) {
    const label = pendingSecrets.length === 1 ? "secret" : "secrets";
    if (isSignoff) {
      html += `<button type="button" class="btn sm primary gw-secret-submit" data-approve="true" ${!secOK || rp.sending ? "disabled" : ""}>${rp.sending ? "Sending…" : `Store ${label} & approve sign-off`}</button>
        <button type="button" class="btn sm ghost gw-secret-submit" data-approve="false" ${!secOK || rp.sending ? "disabled" : ""}>Store ${label} & reply</button>
        <button type="button" class="btn sm ghost gw-reply-send" data-approve="false" ${rp.sending ? "disabled" : ""}>Send plain reply</button>`;
    } else {
      html += `<button type="button" class="btn sm primary gw-secret-submit" data-approve="false" ${!secOK || rp.sending ? "disabled" : ""}>${rp.sending ? "Sending…" : `Store ${label} & reply`}</button>
        <button type="button" class="btn sm ghost gw-reply-send" data-approve="false" ${rp.sending ? "disabled" : ""}>Send plain reply</button>`;
    }
  } else if (isSignoff) {
    html += `<button type="button" class="btn sm primary gw-reply-send" data-approve="true" ${rp.sending ? "disabled" : ""}>${rp.sending ? "Sending…" : "Approve sign-off"}</button>
      <button type="button" class="btn sm danger gw-reply-send" data-approve="false" data-send-back="true" ${rp.sending ? "disabled" : ""}>Send back</button>`;
  } else {
    html += `<button type="button" class="btn sm primary gw-reply-send" data-approve="false" ${rp.sending ? "disabled" : ""}>${rp.sending ? "Sending…" : "Send answer"}</button>`;
  }

  html += `</div></div></div>`;
  return html;
}

function wireAskBlock(container: Element | null, r: GrimmWorkflowItem | null | undefined, key: string, rerender: () => void): void {
  if (!container || !r || !r.run_id) return;
  const runId = r.run_id;
  const replyArea = container.querySelector<HTMLTextAreaElement>(".gw-reply-area");
  if (replyArea) {
    replyArea.addEventListener("input", () => {
      const cur = replyState.get(key) || { draft: "", touched: false, prefillId: "", sending: false, error: "" };
      replyState.set(key, { ...cur, draft: replyArea.value, touched: true, error: "" });
    });
  }

  const useDraftBtn = container.querySelector<HTMLButtonElement>(".gw-use-ask-prefill");
  if (useDraftBtn && r.ask_prefill) {
    const pf = r.ask_prefill;
    useDraftBtn.addEventListener("click", () => {
      const cur = replyState.get(key) || { draft: "", touched: false, prefillId: pf.id, sending: false, error: "" };
      replyState.set(key, { ...cur, draft: pf.reply_text || "", touched: false, error: "" });
      rerender();
    });
  }

  const dismissBtn = container.querySelector<HTMLButtonElement>(".gw-dismiss-prefill");
  if (dismissBtn) {
    dismissBtn.addEventListener("click", async () => {
      const pfid = dismissBtn.dataset.prefillId || "";
      if (!pfid) return;
      try {
        await dismissGrimmWorkflowPrefill(sessionID(), pfid);
        if (r.ask_prefill && r.ask_prefill.id === pfid) r.ask_prefill = null;
      } catch (e) {
        const cur = replyState.get(key) || { draft: "", touched: false, prefillId: "", sending: false, error: "" };
        replyState.set(key, { ...cur, error: errMsg(e) });
      }
      rerender();
    });
  }

  wireSecretToggles(container);

  for (const secBtn of container.querySelectorAll<HTMLButtonElement>(".gw-secret-submit")) {
    secBtn.addEventListener("click", async () => {
      const approve = secBtn.dataset.approve === "true";
      const inputs = [...container.querySelectorAll<HTMLInputElement | HTMLTextAreaElement>(".gw-secret-input")];
      const secrets: WorkflowSecretSubmission[] = [];
      for (const inp of inputs) {
        const val = inp.value;
        if (!val) {
          const cur = replyState.get(key) || { draft: "", touched: false, prefillId: "", sending: false, error: "" };
          replyState.set(key, { ...cur, error: "Fill in every requested secret, or use Send plain reply." });
          rerender();
          return;
        }
        secrets.push({ id: inp.dataset.secretId || "", value: val });
      }
      const note = replyArea ? replyArea.value.trim() : "";
      const cur = replyState.get(key) || { draft: note, touched: true, prefillId: "", sending: false, error: "" };
      replyState.set(key, { ...cur, draft: note, sending: true, error: "" });
      try {
        await submitWorkflowRunSecrets(runId, { secrets, text: note, approve });
        // Wipe secret DOM inputs immediately.
        for (const inp of inputs) inp.value = "";
        replyState.delete(key);
      } catch (e) {
        replyState.set(key, { ...cur, draft: note, sending: false, error: errMsg(e) });
      }
      rerender();
    });
  }

  for (const sendBtn of container.querySelectorAll<HTMLButtonElement>(".gw-reply-send")) {
    sendBtn.addEventListener("click", async () => {
      const approve = sendBtn.dataset.approve === "true";
      const sendBack = sendBtn.dataset.sendBack === "true";
      const val = replyArea ? replyArea.value.trim() : "";
      if (!approve && !val) {
        const cur = replyState.get(key) || { draft: "", touched: false, prefillId: "", sending: false, error: "" };
        replyState.set(key, {
          ...cur,
          draft: replyArea ? replyArea.value : "",
          sending: false,
          error: sendBack ? "Add a note explaining what to change before sending back." : "Reply cannot be empty.",
        });
        rerender();
        return;
      }
      const cur = replyState.get(key) || { draft: val, touched: true, prefillId: "", sending: false, error: "" };
      replyState.set(key, { ...cur, draft: val, sending: true, error: "" });
      rerender();
      try {
        await replyToWorkflowRun(runId, { text: val, approve });
        replyState.delete(key);
      } catch (e) {
        replyState.set(key, { ...cur, draft: val, sending: false, error: errMsg(e) });
      }
      rerender();
    });
  }
}

function populateCard(node: HTMLElement, it: GrimmThreadItem | null | undefined, r: GrimmWorkflowItem | undefined): void {
  const data = (it && it.data) || {};
  const pid = (r && r.proposal_id) || data.proposalId || "";
  const wfName = (r && r.workflow_name) || data.workflowName || "Workflow";
  const host = (r && r.host) || data.host || "";
  const input = (r && r.input) || "";
  const repo = r ? (r.repo || extractRepoPrefix(input)) : (data.repo || extractRepoPrefix(input));
  const summary = (r && r.summary) || (it && it.body) || "";
  const st = statusMeta(r);
  const ed = editState.get(pid);
  const isPending = !r || r.proposal_status === "pending";
  const pf = isPending && r && r.proposal_prefill && r.proposal_prefill.id ? r.proposal_prefill : null;
  const propModel: GrimmWorkflowItem = {
    proposal_id: pid, host, repo, summary, input, proposal_prefill: pf,
    proposal_operation: r ? r.proposal_operation : undefined, secret_slots: r ? r.secret_slots : null,
  };

  node.className = `gw-card gw-st-${st.cls}`;
  node.dataset.proposalId = pid;

  const headRight = `<span class="gw-badge gw-badge-${st.cls}"><i></i>${esc(st.label)}</span>`;
  let links = "";
  if (r && r.run_id) {
    links = `<a class="gw-link" href="/workflow-runs/${esc(r.run_id)}">Open run →</a><a class="gw-link muted" href="/workflows">Workflows</a>`;
  } else if (pid) {
    links = `<a class="gw-link muted" href="/workflow-proposals/${esc(pid)}">Review proposal →</a>`;
  }

  let inputPreviewHTML = "";
  if (input) {
    const long = input.length > 260 || input.split("\n").length > 4;
    const open = expandedInputs.has(pid);
    const shown = long && !open ? input.slice(0, 260) + "…" : input;
    inputPreviewHTML = `<div class="gw-input-wrap"><pre class="gw-input">${esc(shown)}</pre>${long ? `<button type="button" class="gw-more">${open ? "Show less" : "Show full input"}</button>` : ""}</div>`;
  }

  let bodyHTML = "";
  if (isPending) {
    bodyHTML += renderProposalInlineBlock(propModel, pid, { inputPreviewHTML, editRows: 5 });
  } else {
    if (summary) {
      bodyHTML += `<div class="gw-summary">${esc(summary)}</div>`;
    }
    if (inputPreviewHTML) {
      bodyHTML += inputPreviewHTML;
    }
    if (r && r.proposal_status === "rejected" && r.reject_reason) {
      bodyHTML += `<div class="gw-callout gw-callout-info"><b>Denied:</b> ${esc(r.reject_reason)}</div>`;
    }
    if (r && r.run_id) {
      if ((r.step_count ?? 0) > 0 && (r.run_step ?? -1) >= 0) {
        const stepCount = r.step_count ?? 0;
        const runStep = r.run_step ?? 0;
        const idx = Math.min(runStep + 1, stepCount);
        const kindSuffix = r.step_kind && r.step_kind !== "step" ? ` · ${r.step_kind === "signoff" ? "sign-off" : r.step_kind}` : "";
        bodyHTML += `<div class="gw-progress">
          <span class="gw-step-now">Step ${idx}/${stepCount}: <b>${esc(r.step_title || r.step_id)}</b>${esc(kindSuffix)}</span>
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
      if (askingZach(r.run_status)) {
        const hasAskCard = askItemsByKey.has(`ask:${pid}:${Number(r.ask_event_id || 0)}`);
        if (hasAskCard) {
          bodyHTML += `<div class="gw-callout gw-callout-wait">
            <div class="gw-callout-head">
              <b>Waiting on you in chat below</b>
              <a class="btn sm ghost" href="/workflow-runs/${esc(r.run_id)}">Open run</a>
            </div>
            ${r.run_note ? `<div class="gw-callout-note">${esc(firstLine(r.run_note))}</div>` : ""}
          </div>`;
        } else {
          bodyHTML += renderAskBlock(r, `card:${pid}`);
        }
      }
      const grimmEvents = Array.isArray(r.grimm_events) ? r.grimm_events : [];
      if (grimmEvents.length) {
        bodyHTML += `<div class="gw-guidance">
          <div class="gw-guidance-head">Grimm mid-run guidance (${grimmEvents.length})</div>
          <ul class="gw-guidance-list">${grimmEvents.map((ev) => `<li class="gw-guidance-item gw-guidance-${esc(ev.kind || "input")}">
            <div class="gw-guidance-meta"><span class="gw-guidance-kind">${esc(guidanceKindLabel(ev.kind))}</span>${ev.at ? `<span class="gw-time">${esc(shortTime(ev.at))}</span>` : ""}</div>
            <div class="gw-guidance-text">${renderMarkdown(ev.text || "")}</div>
          </li>`).join("")}</ul>
        </div>`;
      }
      if (r.run_status === "succeeded" && (r.done_summary || (Array.isArray(r.deliverables) && r.deliverables.length))) {
        const delivs = Array.isArray(r.deliverables) ? r.deliverables : [];
        bodyHTML += `<div class="gw-callout gw-callout-done">
          ${r.done_summary ? `<div class="gw-callout-note">${renderMarkdown(r.done_summary)}</div>` : ""}
          ${delivs.length ? `<div class="gw-delivs"><b>Deliverables:</b> ${delivs.map((d) => `<code>${esc(d)}</code>`).join(" ")}</div>` : ""}
        </div>`;
      }
      if (r.run_error) {
        bodyHTML += `<div class="gw-callout gw-callout-err"><b>${r.run_status === "stalled" ? "Stalled" : "Error"}:</b> ${esc(r.run_error)}</div>`;
      }
    } else if (r && r.proposal_status === "stale") {
      bodyHTML += `<div class="gw-callout gw-callout-err">The workflow definition changed after this request. Ask Grimm to request it again.</div>`;
    }
    if (ed && ed.actionError) {
      bodyHTML += `<div class="gw-err" role="alert">${esc(ed.actionError)}</div>`;
    }
  }

  node.innerHTML = `<div class="gw-head">
      <div class="gw-title-wrap">
        <span class="gw-ico" aria-hidden="true">⚡</span>
        <span class="gw-title">${esc(wfName)}</span>
        ${host ? `<code class="gw-host">${esc(host)}</code>` : ""}
        ${repo ? `<code class="gw-repo" title="${esc(repo)}">${esc(shortRepo(repo))}</code>` : ""}
      </div>
      ${headRight}
    </div>
    <div class="gw-body">${bodyHTML}</div>
    <div class="gw-foot">
      <span class="gw-meta">${r && r.decided_at ? `Decided ${esc(shortTime(r.decided_at))}` : (r && r.created_at ? `Requested ${esc(shortTime(r.created_at))}` : "Workflow request")}</span>
      <div class="gw-links">${links}</div>
    </div>`;

  const rerender = (): void => populateCard(node, it, runsByProposal.get(pid) || r);

  const moreBtn = node.querySelector(".gw-more");
  if (moreBtn) {
    moreBtn.addEventListener("click", () => {
      if (expandedInputs.has(pid)) expandedInputs.delete(pid); else expandedInputs.add(pid);
      rerender();
    });
  }

  if (isPending && pid) {
    wireProposalInlineBlock(node, propModel, pid, rerender);
  }

  if (r && r.run_id && askingZach(r.run_status)) {
    wireAskBlock(node.querySelector(`[data-ask-key="card:${CSS.escape(pid)}"]`), r, `card:${pid}`, rerender);
  }
}

const threadItemsByProposal = new Map<string, GrimmThreadItem>();
const askItemsByKey = new Map<string, GrimmThreadItem>();
const attachItemsByKey = new Map<string, GrimmThreadItem>();
const msgTextById = new Map<string, string>();
const msgAttachmentsById = new Map<string, GrimmMessageAttachment[]>(); // itemId -> [{ proposalId, note }]
let trayCollapsed = false;
let trayUserToggled = false;

function isPhoneViewport(): boolean {
  return typeof window.matchMedia === "function" && window.matchMedia("(max-width: 720px)").matches;
}

function itemKey(r: GrimmWorkflowItem | null | undefined): string {
  if (!r) return "";
  return r.item_key || r.proposal_id || r.run_id || "";
}

function setMessageAttachments(itemId: string, list: GrimmMessageAttachment[]): void {
  if (!itemId) return;
  const cleaned = Array.isArray(list) ? list.filter((x) => x && (x.itemKey || x.proposalId || x.runId)) : [];
  if (cleaned.length) msgAttachmentsById.set(itemId, cleaned);
  else msgAttachmentsById.delete(itemId);
}

function isPendingProposal(key: string): boolean {
  const r = key ? runsByProposal.get(key) : undefined;
  return !!(r && !r.run_id && !isReleased(r) && r.proposal_status === "pending");
}

function isSessionArchived(): boolean {
  const root = document.getElementById("grimm");
  return !!(root && root.dataset.status === "archived");
}

function isNeedsYou(r: GrimmWorkflowItem | null | undefined): boolean {
  if (!r || !itemKey(r) || isReleased(r)) return false;
  if (isSteerPending(r)) return true;
  if (r.run_id) return askingZach(r.run_status);
  return r.proposal_status === "pending";
}

function needsYouRank(r: GrimmWorkflowItem): number {
  if (isSteerPending(r)) return 3;
  if (r.run_id && askingZach(r.run_status)) {
    const ak = r.ask_kind || (r.require_human_signoff || r.step_kind === "signoff" ? "signoff" : "clarification");
    if (ak === "signoff") return 0;
    if (ak === "secret") return 1;
    return 2;
  }
  return 3;
}

function isHexChar(ch: string | undefined): boolean {
  return !!ch && /[0-9a-f]/i.test(ch);
}

// findMentionedPending returns session-linked pending proposals or waiting runs explicitly
// referenced by UUID or >=8-char hex prefix in text. Never guesses from loose prose.
function findMentionedPending(text?: string): GrimmWorkflowItem[] {
  const src = String(text || "");
  if (!src) return [];
  const pending: GrimmWorkflowItem[] = [];
  for (const r of runsByProposal.values()) {
    if (isNeedsYou(r)) pending.push(r);
  }
  if (!pending.length) return [];

  const re = /[0-9a-f]{8}(?:-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})?|[0-9a-f]{8,32}/gi;
  const matched: GrimmWorkflowItem[] = [];
  const seen = new Set<string>();
  let m: RegExpExecArray | null;
  while ((m = re.exec(src)) !== null) {
    const start = m.index;
    const end = start + m[0].length;
    if (start > 0 && isHexChar(src[start - 1])) continue;
    if (end < src.length && isHexChar(src[end])) continue;
    const tok = m[0].toLowerCase();
    for (const r of pending) {
      const k = itemKey(r);
      if (!k || seen.has(k)) continue;
      const pid = String(r.proposal_id || "").toLowerCase();
      const rid = String(r.run_id || "").toLowerCase();
      if ((pid && (pid === tok || pid.startsWith(tok))) || (rid && (rid === tok || rid.startsWith(tok)))) {
        seen.add(k);
        matched.push(r);
      }
    }
  }
  return matched;
}

// proposalSecretSlots is a pending run proposal's declared secret slots (metadata, never values).
function proposalSecretSlots(r: GrimmWorkflowItem | null | undefined): GrimmSecretSlot[] {
  if (!r || (r.proposal_operation && r.proposal_operation !== "run")) return [];
  const list = Array.isArray(r.secret_slots) ? r.secret_slots : [];
  return list.filter((sl): sl is GrimmSecretSlot => !!sl && typeof sl.name === "string" && sl.name.trim() !== "");
}

function filledLaunchSecrets(pid: string): number {
  return (launchSecretDrafts.get(pid) || []).filter((v) => !!v).length;
}

function approveLabel(isRunOp: boolean, pid: string): string {
  if (!isRunOp) return "Approve";
  const n = filledLaunchSecrets(pid);
  return n ? `Approve &amp; start (${esc(plural(n, "secret", "secrets"))})` : "Approve &amp; start";
}

// renderLaunchSecretsBlock shows each secret slot a run proposal declares, with a masked field to
// fill before Approve & start. Every slot is optional: a blank one lets the run ask later.
function renderLaunchSecretsBlock(slots: GrimmSecretSlot[], scopeKey: string, busy: boolean): string {
  const secOK = secretsConfigured();
  const dis = !secOK || busy ? " disabled" : "";
  const fields = slots.map((sl, i) => {
    const fid = `gw-lsec-${esc(scopeKey)}-${i}`;
    const common = `id="${fid}" class="gw-secret-input gw-launch-secret-input${sl.multiline ? " gw-secret-multiline masked" : ""}" data-slot-index="${i}" autocorrect="off" autocapitalize="off" spellcheck="false" placeholder="Optional — leave blank to let the run ask later"${dis}`;
    return `<div class="gw-secret-field">
      <label for="${fid}"><b>${esc(sl.name)}</b>${sl.username ? ` <span class="gw-meta">(username: <code>${esc(sl.username)}</code>)</span>` : ""}${sl.multiline ? ` <span class="gw-meta">· several lines</span>` : ""}</label>
      ${sl.purpose ? `<div class="gw-secret-purpose">${esc(sl.purpose)}</div>` : ""}
      <div class="gw-secret-row">
        ${sl.multiline
          ? `<textarea ${common} autocomplete="off" rows="3"></textarea>`
          : `<input type="password" ${common} autocomplete="new-password">`}
        <button type="button" class="btn sm ghost gw-toggle-secret" data-secret-target="${fid}"${!secOK ? " disabled" : ""}>Show</button>
      </div>
    </div>`;
  }).join("");
  return `<div class="gw-secret-box gw-launch-secrets">
    <div class="gw-launch-secrets-head">
      <b>${esc(slots.length === 1 ? "1 secret requested" : `${slots.length} secrets requested`)}</b>
      <span class="gw-launch-secrets-opt">Optional</span>
    </div>
    <div class="gw-secret-meta">Paste here to send with Approve &amp; start. Encrypted by Intelligence, scoped to this run, never saved in chat transcripts or run events.</div>
    ${!secOK ? `<div class="gw-err" role="alert">Secret storage is not configured on this server (<code>INTELLIGENCE_SECRETS_KEY</code>). You can still approve and start without secrets.</div>` : ""}
    ${fields}
  </div>`;
}

// wireSecretToggles makes each Show/Hide button unmask or mask its secret field.
function wireSecretToggles(container: Element): void {
  for (const toggleBtn of container.querySelectorAll<HTMLButtonElement>(".gw-toggle-secret")) {
    toggleBtn.addEventListener("click", () => {
      const target = document.getElementById(toggleBtn.dataset.secretTarget || "");
      if (!target) return;
      if (target.tagName === "TEXTAREA") {
        const masked = target.classList.toggle("masked");
        toggleBtn.textContent = masked ? "Show" : "Hide";
      } else {
        const inputEl = target as HTMLInputElement;
        const hidden = inputEl.type === "password";
        inputEl.type = hidden ? "text" : "password";
        toggleBtn.textContent = hidden ? "Hide" : "Show";
      }
    });
  }
}

function renderProposalInlineBlock(r: GrimmWorkflowItem, scopeKey: string, opts?: ProposalRenderOptions): string {
  const pid = r.proposal_id || "";
  const host = r.host || "";
  const input = r.input || "";
  const repo = r.repo || extractRepoPrefix(input);
  const summary = r.summary || "";
  const busy = busyState.get(pid) || "";
  const ed = editState.get(scopeKey);
  const dn = denyState.get(scopeKey);
  const pf = r.proposal_prefill && r.proposal_prefill.id ? r.proposal_prefill : null;
  const isRunOp = !r.proposal_operation || r.proposal_operation === "run";
  const inputPreviewHTML = (opts && opts.inputPreviewHTML) || "";
  const editRows = (opts && opts.editRows) || 4;

  let html = "";
  if (summary && !(ed && ed.open)) {
    html += `<div class="gw-summary">${esc(summary)}</div>`;
  }
  if (pf && !(ed && ed.open)) {
    const recText = recommendationLabel(pf.recommendation);
    const changes: string[] = [];
    if (pf.summary) changes.push(`<div><b>Summary:</b> ${esc(pf.summary)}</div>`);
    if (pf.host) changes.push(`<div><b>Host:</b> <code>${esc(pf.host)}</code></div>`);
    if (pf.repo) changes.push(`<div><b>Repo:</b> <code>${esc(pf.repo)}</code></div>`);
    if (pf.input) changes.push(`<div><b>Brief:</b><pre class="gw-prefill-preview">${esc(pf.input)}</pre></div>`);
    html += `<div class="gw-prefill" data-prefill-id="${esc(pf.id)}">
      <div class="gw-prefill-head">
        <span class="gw-prefill-tag">Grimm suggestion</span>
        ${recText ? `<span class="gw-prefill-rec gw-prefill-rec-${esc(pf.recommendation)}">${esc(recText)}</span>` : ""}
      </div>
      ${pf.note ? `<div class="gw-prefill-note">${esc(pf.note)}</div>` : ""}
      ${changes.length ? `<div class="gw-prefill-changes">${changes.join("")}</div>` : ""}
      <div class="gw-actions">
        ${pf.summary || pf.host || pf.repo || pf.input ? `<button type="button" class="btn sm primary gw-apply-prefill" ${busy ? "disabled" : ""}>Apply suggestion</button>` : ""}
        ${pf.summary || pf.host || pf.repo || pf.input ? `<button type="button" class="btn sm ghost gw-edit-prefill" ${busy ? "disabled" : ""}>Edit with suggestion</button>` : ""}
        <button type="button" class="btn sm ghost gw-dismiss-prop-prefill" data-prefill-id="${esc(pf.id)}" ${busy ? "disabled" : ""}>Dismiss</button>
      </div>
    </div>`;
  }
  if (ed && ed.open) {
    const hosts = [...new Set([...(hostCatalog ? hostCatalog.hosts : []), host, ed.host].filter((h): h is string => Boolean(h)))];
    const curHost = ed.host || host;
    const repos = (hostCatalog && hostCatalog.reposByHost.get(curHost)) || [];
    const listId = `gw-repos-${esc(scopeKey)}`;
    html += `<div class="gw-edit">
      <div class="gw-edit-field">
        <label class="gw-edit-label">Summary</label>
        <input type="text" class="gw-edit-input gw-edit-summary" value="${esc(ed.summary)}" placeholder="Short summary" ${ed.saving ? "disabled" : ""}>
      </div>
      <div class="gw-edit-grid">
        <div class="gw-edit-field">
          <label class="gw-edit-label">Host</label>
          <select class="gw-edit-input gw-edit-host" ${ed.saving ? "disabled" : ""}>
            ${hosts.map((h) => `<option value="${esc(h)}"${h === curHost ? " selected" : ""}>${esc(h)}</option>`).join("")}
          </select>
        </div>
        <div class="gw-edit-field">
          <label class="gw-edit-label">Repository</label>
          <input type="text" class="gw-edit-input gw-edit-repo" list="${listId}" value="${esc(ed.repo)}" placeholder="/path/to/repo (optional)" ${ed.saving ? "disabled" : ""}>
          <datalist id="${listId}">${repos.map((rp) => `<option value="${esc(rp)}"></option>`).join("")}</datalist>
        </div>
      </div>
      <div class="gw-edit-field">
        <label class="gw-edit-label">Brief / task input</label>
        <textarea class="gw-edit-area" rows="${editRows}" ${ed.saving ? "disabled" : ""}>${esc(ed.input)}</textarea>
      </div>
      ${ed.error ? `<div class="gw-err" role="alert">${esc(ed.error)}</div>` : ""}
      <div class="gw-actions">
        <button type="button" class="btn sm primary gw-save-edit" ${ed.saving ? "disabled" : ""}>${ed.saving ? "Saving…" : "Save changes"}</button>
        <button type="button" class="btn sm ghost gw-cancel-edit" ${ed.saving ? "disabled" : ""}>Cancel</button>
      </div>
    </div>`;
  } else {
    if (inputPreviewHTML) {
      html += inputPreviewHTML;
    }
    if (pid) {
      if (dn && dn.open) {
        html += `<div class="gw-deny-box">
          <label class="gw-edit-label">Reason for denying (optional)</label>
          <input type="text" class="gw-edit-input gw-deny-reason" value="${esc(dn.reason)}" placeholder="Tell Grimm why so it can adjust…" ${dn.sending ? "disabled" : ""}>
          ${dn.error ? `<div class="gw-err" role="alert">${esc(dn.error)}</div>` : ""}
          <div class="gw-actions">
            <button type="button" class="btn sm danger gw-confirm-deny" ${dn.sending ? "disabled" : ""}>${dn.sending ? "Denying…" : "Confirm deny"}</button>
            <button type="button" class="btn sm ghost gw-cancel-deny" ${dn.sending ? "disabled" : ""}>Cancel</button>
          </div>
        </div>`;
      } else {
        const slots = proposalSecretSlots(r);
        if (slots.length) html += renderLaunchSecretsBlock(slots, scopeKey, !!busy);
        html += `<div class="gw-actions">
          <button type="button" class="btn sm primary gw-approve" ${busy ? "disabled" : ""}>${busy === "Approving…" ? "Approving…" : approveLabel(isRunOp, pid)}</button>
          ${isRunOp ? `<button type="button" class="btn sm ghost gw-edit-btn" ${busy ? "disabled" : ""}>Edit</button>` : ""}
          <button type="button" class="btn sm danger gw-reject" ${busy ? "disabled" : ""}>${busy === "Denying…" ? "Denying…" : "Deny"}</button>
        </div>`;
      }
    }
  }
  if (ed && ed.actionError) {
    html += `<div class="gw-err" role="alert">${esc(ed.actionError)}</div>`;
  }
  return html;
}

function wireProposalInlineBlock(container: Element | null, r: GrimmWorkflowItem | null | undefined, scopeKey: string, rerender: () => void): void {
  if (!container || !r || !r.proposal_id) return;
  const pid = r.proposal_id;
  const host = r.host || "";
  const input = r.input || "";
  const repo = r.repo || extractRepoPrefix(input);
  const summary = r.summary || "";
  const pf = r.proposal_prefill && r.proposal_prefill.id ? r.proposal_prefill : null;

  const slots = proposalSecretSlots(r);
  const secretFields = [...container.querySelectorAll<HTMLInputElement | HTMLTextAreaElement>(".gw-launch-secret-input")];
  if (slots.length) {
    wireSecretToggles(container);
    const drafts = launchSecretDrafts.get(pid) || [];
    for (const f of secretFields) {
      const i = Number(f.dataset.slotIndex);
      f.value = drafts[i] || "";
      f.addEventListener("input", () => {
        const cur = launchSecretDrafts.get(pid) || [];
        cur[i] = f.value;
        if (cur.some((v) => !!v)) launchSecretDrafts.set(pid, cur);
        else launchSecretDrafts.delete(pid);
        const btn = container.querySelector(".gw-approve");
        if (btn && !busyState.get(pid)) btn.innerHTML = approveLabel(true, pid);
      });
    }
  }

  const appBtn = container.querySelector(".gw-approve");
  if (appBtn) {
    appBtn.addEventListener("click", async () => {
      // Read the secrets before the busy rerender rebuilds the fields.
      const drafts = launchSecretDrafts.get(pid) || [];
      const secrets: WorkflowLaunchSecretSubmission[] = [];
      slots.forEach((sl, i) => {
        const field = secretFields.find((f) => Number(f.dataset.slotIndex) === i);
        const value = (field && field.value) || drafts[i] || "";
        if (!value) return;
        secrets.push(sl.multiline ? { name: sl.name, value, multiline: true } : { name: sl.name, value });
      });
      busyState.set(pid, "Approving…");
      editState.delete(scopeKey);
      denyState.delete(scopeKey);
      rerender();
      try {
        await decideWorkflowProposal(pid, "approve", secrets.length ? { secrets } : {});
        launchSecretDrafts.delete(pid);
      } catch (e) {
        editState.set(scopeKey, { open: false, actionError: errMsg(e) });
      } finally {
        busyState.delete(pid);
        rerender();
      }
    });
  }

  const rejBtn = container.querySelector(".gw-reject");
  if (rejBtn) {
    rejBtn.addEventListener("click", () => {
      denyState.set(scopeKey, { open: true, reason: "", sending: false, error: "" });
      rerender();
      const inp = container.querySelector<HTMLInputElement>(".gw-deny-reason");
      if (inp) inp.focus();
    });
  }

  const denyInput = container.querySelector<HTMLInputElement>(".gw-deny-reason");
  if (denyInput) {
    denyInput.addEventListener("input", () => {
      const cur = denyState.get(scopeKey) || { open: true, reason: "", sending: false, error: "" };
      denyState.set(scopeKey, { ...cur, reason: denyInput.value, error: "" });
    });
  }

  const cancelDeny = container.querySelector(".gw-cancel-deny");
  if (cancelDeny) {
    cancelDeny.addEventListener("click", () => {
      denyState.delete(scopeKey);
      rerender();
    });
  }

  const confirmDeny = container.querySelector(".gw-confirm-deny");
  if (confirmDeny) {
    confirmDeny.addEventListener("click", async () => {
      const reason = denyInput ? denyInput.value.trim() : "";
      denyState.set(scopeKey, { open: true, reason, sending: true, error: "" });
      rerender();
      try {
        await decideWorkflowProposal(pid, "reject", reason ? { reason } : {});
        denyState.delete(scopeKey);
        launchSecretDrafts.delete(pid);
      } catch (e) {
        denyState.set(scopeKey, { open: true, reason, sending: false, error: errMsg(e) });
      }
      rerender();
    });
  }

  const openEditor = (seed: GrimmProposalPrefill | null): void => {
    denyState.delete(scopeKey);
    editState.set(scopeKey, {
      open: true,
      summary: seed && seed.summary ? seed.summary : summary,
      input: seed && seed.input ? stripRepoPrefix(seed.input) : stripRepoPrefix(input),
      repo: seed && seed.repo ? seed.repo : repo,
      host: seed && seed.host ? seed.host : host,
      saving: false,
      error: "",
    });
    rerender();
    loadHostCatalog().then(() => {
      if (editState.get(scopeKey)?.open) rerender();
    });
    const ta = container.querySelector<HTMLTextAreaElement>(".gw-edit-area");
    if (ta) ta.focus();
  };

  const editBtn = container.querySelector(".gw-edit-btn");
  if (editBtn) editBtn.addEventListener("click", () => openEditor(null));

  const editPrefillBtn = container.querySelector(".gw-edit-prefill");
  if (editPrefillBtn && pf) editPrefillBtn.addEventListener("click", () => openEditor(pf));

  const applyPrefillBtn = container.querySelector(".gw-apply-prefill");
  if (applyPrefillBtn && pf) {
    applyPrefillBtn.addEventListener("click", async () => {
      busyState.set(pid, "Applying…");
      rerender();
      const payload = {
        summary: pf.summary || summary,
        input: pf.input ? stripRepoPrefix(pf.input) : stripRepoPrefix(input),
        repo: pf.repo || repo,
        host: pf.host || host,
      };
      try {
        await editGrimmWorkflowRequest(sessionID(), pid, payload);
        const cur = runsByProposal.get(pid);
        if (cur) {
          cur.summary = payload.summary;
          cur.repo = payload.repo;
          cur.host = payload.host;
          cur.input = payload.repo ? `Repo: ${payload.repo}\n\n${payload.input}` : payload.input;
          cur.proposal_prefill = null;
        }
      } catch (e) {
        editState.set(scopeKey, { open: false, actionError: errMsg(e) });
      } finally {
        busyState.delete(pid);
        rerender();
      }
    });
  }

  const dismissPropPrefill = container.querySelector<HTMLButtonElement>(".gw-dismiss-prop-prefill");
  if (dismissPropPrefill) {
    dismissPropPrefill.addEventListener("click", async () => {
      const pfid = dismissPropPrefill.dataset.prefillId || "";
      if (!pfid) return;
      try {
        await dismissGrimmWorkflowPrefill(sessionID(), pfid);
        const cur = runsByProposal.get(pid);
        if (cur && cur.proposal_prefill && cur.proposal_prefill.id === pfid) cur.proposal_prefill = null;
      } catch (e) {
        editState.set(scopeKey, { open: false, actionError: errMsg(e) });
      }
      rerender();
    });
  }

  const hostSelect = container.querySelector<HTMLSelectElement>(".gw-edit-host");
  if (hostSelect) {
    hostSelect.addEventListener("change", () => {
      const cur = editState.get(scopeKey);
      if (!cur) return;
      cur.host = hostSelect.value;
      const dl = container.querySelector(`#gw-repos-${CSS.escape(scopeKey)}`);
      if (dl && hostCatalog) {
        const repos = hostCatalog.reposByHost.get(cur.host) || [];
        dl.innerHTML = repos.map((rp) => `<option value="${esc(rp)}"></option>`).join("");
      }
    });
  }

  const cancelBtn = container.querySelector(".gw-cancel-edit");
  if (cancelBtn) {
    cancelBtn.addEventListener("click", () => {
      editState.delete(scopeKey);
      rerender();
    });
  }

  const saveBtn = container.querySelector(".gw-save-edit");
  if (saveBtn) {
    saveBtn.addEventListener("click", async () => {
      const sumEl = container.querySelector<HTMLInputElement>(".gw-edit-summary");
      const hostEl = container.querySelector<HTMLSelectElement>(".gw-edit-host");
      const repoEl = container.querySelector<HTMLInputElement>(".gw-edit-repo");
      const ta = container.querySelector<HTMLTextAreaElement>(".gw-edit-area");
      const nextSummary = sumEl ? sumEl.value.trim() : summary;
      const nextHost = hostEl ? hostEl.value.trim() : host;
      const nextRepo = repoEl ? repoEl.value.trim() : "";
      const nextInput = ta ? ta.value.trim() : "";
      if (!nextInput) {
        editState.set(scopeKey, { open: true, summary: nextSummary, input: "", repo: nextRepo, host: nextHost, saving: false, error: "Brief cannot be empty." });
        rerender();
        return;
      }
      editState.set(scopeKey, { open: true, summary: nextSummary, input: nextInput, repo: nextRepo, host: nextHost, saving: true, error: "" });
      rerender();
      try {
        await editGrimmWorkflowRequest(sessionID(), pid, {
          summary: nextSummary,
          input: nextInput,
          repo: nextRepo,
          host: nextHost,
        });
        editState.delete(scopeKey);
        const cur = runsByProposal.get(pid);
        if (cur) {
          cur.summary = nextSummary || cur.summary;
          cur.host = nextHost || cur.host;
          cur.repo = nextRepo;
          cur.input = nextRepo ? `Repo: ${nextRepo}\n\n${nextInput}` : nextInput;
          cur.proposal_prefill = null;
        }
      } catch (e) {
        editState.set(scopeKey, { open: true, summary: nextSummary, input: nextInput, repo: nextRepo, host: nextHost, saving: false, error: errMsg(e) });
      }
      rerender();
    });
  }
}

// renderSteerBlock is the inline Approve/Deny for a Grimm session's request to steer a run it
// did not propose (send input, cancel). Sign-offs, asks and secrets stay the human's either way.
function renderSteerBlock(r: GrimmWorkflowItem, scopeKey: string, data?: GrimmThreadItemData | null): string {
  const d = data || {};
  const st = steerState.get(scopeKey) || {};
  const reason = r.link_reason || d.reason || "";
  const holderID = r.steer_holder_session_id || "";
  const holderTitle = r.steer_holder_title || "";
  const run = (r.run_id || d.runId || "").slice(0, 8);
  let html = "";
  if (reason) html += `<div class="gw-summary">${esc(reason)}</div>`;
  if (holderID) {
    html += `<div class="gw-callout gw-callout-wait gw-steer-holder"><span>Steered now by <b>${esc(holderTitle || "another Grimm session")}</b> <code>${esc(holderID.slice(0, 8))}</code>. Approving hands the run over; that session keeps tracking it read-only.</span></div>`;
  }
  html += `<div class="gw-callout-note gw-steer-note">Lets this Grimm session send input to and cancel run <code>${esc(run)}</code>. Approvals, asks, sign-offs and secrets stay yours.</div>`;
  if (st.error) html += `<div class="gw-err" role="alert">${esc(st.error)}</div>`;
  html += `<div class="gw-actions">
    <button type="button" class="btn sm primary gw-steer-approve" ${st.busy ? "disabled" : ""}>${st.busy === "approve" ? "Approving…" : "Approve steering"}</button>
    <button type="button" class="btn sm danger gw-steer-deny" ${st.busy ? "disabled" : ""}>${st.busy === "deny" ? "Denying…" : "Deny"}</button>
  </div>`;
  return `<div class="gw-steer" data-steer-key="${esc(scopeKey)}">${html}</div>`;
}

function wireSteerBlock(container: Element | null, r: GrimmWorkflowItem | null | undefined, scopeKey: string, rerender: () => void): void {
  if (!container || !r || !r.link_id) return;
  const linkId = String(r.link_id);
  const decide = async (action: "approve" | "deny"): Promise<void> => {
    steerState.set(scopeKey, { busy: action });
    rerender();
    try {
      await decideGrimmRunLink(sessionID(), linkId, action);
      steerState.delete(scopeKey);
    } catch (e) {
      steerState.set(scopeKey, { error: errMsg(e) });
    }
    rerender();
  };
  const approve = container.querySelector(".gw-steer-approve");
  if (approve) approve.addEventListener("click", () => { void decide("approve"); });
  const deny = container.querySelector(".gw-steer-deny");
  if (deny) deny.addEventListener("click", () => { void decide("deny"); });
}

function populateSteerCard(node: HTMLElement, it: GrimmThreadItem | null | undefined, r: GrimmWorkflowItem | null | undefined): void {
  const data = (it && it.data) || {};
  const linkID = String(data.linkId || (r && r.link_id) || "");
  const wfName = (r && r.workflow_name) || data.workflowName || "Workflow";
  const runId = (r && r.run_id) || data.runId || "";
  const key = `steer:${(it && it.item_id) || linkID}`;
  const pending = !!(r && isSteerPending(r) && !isSessionArchived());
  let badge = "Resolved", cls = "muted";
  if (pending) { badge = "Needs you"; cls = "waiting"; }
  else if (r && r.mode === "steer" && r.link_status === "active") { badge = "Approved"; cls = "done"; }
  else if (r && r.link_status === "denied") { badge = "Denied"; }
  else if (r && r.link_status === "released") { badge = "Released"; }
  else if (r && r.mode === "watch") { badge = "Handed over"; }

  node.className = `gw-card gw-steer-card ${pending ? "gw-st-waiting" : "gw-st-muted"}`;
  node.dataset.linkId = linkID;
  node.dataset.steerKey = key;
  const body = pending && r
    ? renderSteerBlock(r, key, data)
    : (data.reason || (r && r.link_reason) ? `<div class="gw-summary">${esc(data.reason || (r && r.link_reason))}</div>` : "");
  node.innerHTML = `<div class="gw-head">
      <div class="gw-title-wrap">
        <span class="gw-kind-pill gw-kind-steer">Steer</span>
        <span class="gw-title">${esc(wfName)}</span>
        ${runId ? `<code class="gw-inline-id">${esc(runId.slice(0, 8))}</code>` : ""}
      </div>
      <div class="gw-links">
        <span class="gw-badge gw-badge-${esc(cls)}"><i></i>${esc(badge)}</span>
        ${runId ? `<a class="gw-link" href="/workflow-runs/${esc(runId)}">Run ↗</a>` : ""}
      </div>
    </div>
    <div class="gw-body">${body}</div>`;
  if (pending && r) {
    wireSteerBlock(node, r, key, () => populateSteerCard(node, it, steerRow(linkID) || r));
  }
}

function steerRow(linkID: string): GrimmWorkflowItem | null {
  for (const r of runsByProposal.values()) {
    if (r && String(r.link_id) === String(linkID)) return r;
  }
  return null;
}

function renderSteerCard(it?: GrimmThreadItem | null): HTMLDivElement {
  const data = (it && it.data) || {};
  const linkID = String(data.linkId || "");
  if (linkID && it) steerItemsByLink.set(linkID, it);
  const node = document.createElement("div");
  populateSteerCard(node, it, steerRow(linkID));
  return node;
}

function itemKindMeta(r: GrimmWorkflowItem): { cls: string; label: string; id: string } {
  if (isSteerPending(r)) return { cls: "steer", label: "Steer", id: (r.run_id || "").slice(0, 8) };
  if (!r.run_id) return { cls: "proposal", label: "Proposal", id: (r.proposal_id || "").slice(0, 8) };
  const ak = r.ask_kind || (r.require_human_signoff || r.step_kind === "signoff" ? "signoff" : "clarification");
  if (ak === "signoff") return { cls: "signoff", label: "Sign-off", id: (r.run_id || "").slice(0, 8) };
  if (ak === "secret") return { cls: "secret", label: "Secret", id: (r.run_id || "").slice(0, 8) };
  return { cls: "ask", label: "Ask", id: (r.run_id || "").slice(0, 8) };
}

function renderInlineItemHTML(r: GrimmWorkflowItem, scopeKey: string, opts?: InlineItemRenderOptions): string {
  const km = itemKindMeta(r);
  const wfName = r.workflow_name || "Workflow";
  const stepSuffix = r.run_id && (r.step_title || r.step_id) ? ` · ${r.step_title || r.step_id}` : "";
  const href = r.run_id ? `/workflow-runs/${esc(r.run_id)}` : `/workflow-proposals/${esc(r.proposal_id)}`;
  const repo = r.repo || extractRepoPrefix(r.input || "");
  const isTray = !!(opts && opts.tray);
  const attachNote = (opts && opts.note) ? String(opts.note).trim() : "";
  const needsBrowserTag = km.cls === "signoff" || km.cls === "secret";
  const secretSlotCount = !r.run_id && r.proposal_status === "pending" ? proposalSecretSlots(r).length : 0;

  const noteHTML = attachNote ? `<div class="gw-attach-note">${esc(attachNote)}</div>` : "";
  const inner = isSteerPending(r)
    ? renderSteerBlock(r, scopeKey)
    : !r.run_id
      ? renderProposalInlineBlock(r, scopeKey)
      : renderAskBlock(r, scopeKey, { compact: true, tray: isTray });

  return `<div class="${isTray ? "gw-tray-item" : "gw-inline-card"} gw-inline-${esc(km.cls)}" data-scope-key="${esc(scopeKey)}" data-item-key="${esc(itemKey(r))}" data-proposal-id="${esc(r.proposal_id || "")}">
    <div class="gw-inline-head">
      <div class="gw-inline-title-wrap">
        <span class="gw-kind-pill gw-kind-${esc(km.cls)}">${esc(km.label)}</span>
        <span class="gw-inline-title" title="${esc(wfName + stepSuffix)}">${esc(wfName)}${esc(stepSuffix)}</span>
        ${needsBrowserTag ? `<span class="gw-tag-browser">Zach only</span>` : ""}
        ${secretSlotCount ? `<span class="gw-tag-secret" title="Asks for secrets: fill them below before approving">${esc(plural(secretSlotCount, "secret", "secrets"))}</span>` : ""}
        ${km.id ? `<code class="gw-inline-id">${esc(km.id)}</code>` : ""}
        ${!isTray && !r.run_id && r.host ? `<code class="gw-host">${esc(r.host)}</code>` : ""}
        ${!isTray && !r.run_id && repo ? `<code class="gw-repo" title="${esc(repo)}">${esc(shortRepo(repo))}</code>` : ""}
      </div>
      <a class="gw-link" href="${href}">${r.run_id ? "Run ↗" : "Review ↗"}</a>
    </div>
    <div class="gw-inline-body">${noteHTML}${inner}</div>
  </div>`;
}

function wireInlineItem(container: Element | null, r: GrimmWorkflowItem | null | undefined, scopeKey: string, rerender: () => void): void {
  if (!container || !r) return;
  if (isSteerPending(r)) {
    wireSteerBlock(container, r, scopeKey, rerender);
  } else if (!r.run_id && r.proposal_status === "pending") {
    wireProposalInlineBlock(container, r, scopeKey, rerender);
  } else if (r.run_id && askingZach(r.run_status)) {
    wireAskBlock(container.querySelector(`[data-ask-key="${CSS.escape(scopeKey)}"]`), r, scopeKey, rerender);
  }
}

function resolveMessagePendingEntries(text: string, itemId: string): { r: GrimmWorkflowItem; note: string }[] {
  const entries: { r: GrimmWorkflowItem; note: string }[] = [];
  const seen = new Set<string>();
  const attached = itemId ? (msgAttachmentsById.get(itemId) || []) : [];
  for (const a of attached) {
    const lookup = a.itemKey || a.proposalId || a.runId || "";
    const r = lookup ? runsByProposal.get(lookup) : null;
    const k = itemKey(r);
    if (!r || !k || !isNeedsYou(r) || seen.has(k)) continue;
    seen.add(k);
    entries.push({ r, note: a.note || "" });
  }
  for (const r of findMentionedPending(text || "")) {
    const k = itemKey(r);
    if (!k || seen.has(k)) continue;
    seen.add(k);
    entries.push({ r, note: "" });
  }
  return entries;
}

function isEditingActiveItemInside(node: Element, activeKeys: Set<string>): boolean {
  if (!isEditingInside(node)) return false;
  const activeEl = document.activeElement;
  const itemNode = activeEl && typeof activeEl.closest === "function" ? activeEl.closest("[data-item-key]") : null;
  if (!itemNode) return true;
  const k = itemNode.getAttribute("data-item-key") || "";
  return !!k && activeKeys.has(k);
}

function trayShowsProposal(proposalId: string | undefined): boolean {
  if (!proposalId || isSessionArchived()) return false;
  const trayEl = document.getElementById("g-needs-tray");
  if (!trayEl) return false;
  const r = runsByProposal.get(proposalId);
  return !!(r && isNeedsYou(r));
}

// ---------- Approve all ----------
// A Grimm message (or the expanded Needs you tray) holding two or more plain pending proposals
// shows one "Approve all (N)" bar: a two-step inline confirm, then one batch call that approves
// each on its own (POST /api/workflow-proposals/approve-batch). Anything that deserves a look of
// its own stays out and is counted as needing individual review: sign-offs, asks, secrets, steer
// requests, proposals with secret slots or an unapplied Grimm suggestion, and any with an edit or
// deny form open or another action in flight.

interface BatchState {
  confirm: boolean;
  running: boolean;
  ids: string[];   // the proposals sent, frozen while running
  result: string;  // the last run's summary
  failed: boolean;
}

// BATCH_MAX is the most proposals one Approve all sends (the server refuses more); a bigger group
// approves its first ten, in the order shown, and the rest wait for the next click.
const BATCH_MAX = 10;

const batchState = new Map<string, BatchState>(); // bar scope ("msg:<id>" or "tray") -> state
const batchBusy = new Set<string>();              // proposal ids an Approve all is approving

function formOpenFor(pid: string): boolean {
  for (const m of [editState, denyState] as Map<string, { open?: boolean }>[]) {
    for (const [k, st] of m) {
      if (st && st.open && (k === pid || k.endsWith(":" + pid))) return true;
    }
  }
  return false;
}

// batchEligible: a pending proposal that one click may approve with others.
function batchEligible(r: GrimmWorkflowItem): boolean {
  const pid = r.proposal_id || "";
  if (!pid || r.run_id || r.proposal_status !== "pending" || isSteerPending(r) || isReleased(r)) return false;
  if (r.proposal_prefill && r.proposal_prefill.id) return false;
  if (Number(r.secret_slot_count || 0) > 0) return false;
  if (busyState.get(pid) && !batchBusy.has(pid)) return false;
  return !formOpenFor(pid);
}

function plural(n: number, one: string, many: string): string {
  return `${n} ${n === 1 ? one : many}`;
}

// batchGroup splits items waiting on Zach into those one click may approve and the rest.
// Those asking for secrets are counted on their own, so the bar can say why they wait.
function batchGroup(items: GrimmWorkflowItem[]): { eligible: GrimmWorkflowItem[]; individual: number; secrets: number } {
  const eligible: GrimmWorkflowItem[] = [];
  let individual = 0;
  let secrets = 0;
  for (const r of items) {
    if (!isNeedsYou(r)) continue;
    if (batchEligible(r)) eligible.push(r);
    else if (!r.run_id && r.proposal_status === "pending" && Number(r.secret_slot_count || 0) > 0) secrets++;
    else individual++;
  }
  return { eligible, individual, secrets };
}

// renderBatchBar is the bar's HTML for scope, or "" when there is no group and no result to show.
function renderBatchBar(scope: string, items: GrimmWorkflowItem[], opts: { reviewLink: boolean }): string {
  const st = batchState.get(scope);
  const { eligible, individual, secrets } = batchGroup(items);
  const running = !!(st && st.running);
  const ids = running && st ? st.ids : eligible.slice(0, BATCH_MAX).map((r) => r.proposal_id || "");
  const n = ids.length;
  const more = running ? 0 : Math.max(0, eligible.length - BATCH_MAX);
  if (n < 2 && !running && !(st && st.result)) return "";
  let list = "";
  let actions = "";
  if (n >= 2 || running) {
    const rows = ids.map((id) => runsByProposal.get(id)).filter((r): r is GrimmWorkflowItem => !!r);
    list = `<ul class="gw-batch-list">${rows.map((r) => `<li data-batch-id="${esc(r.proposal_id || "")}"><code class="gw-inline-id">${esc((r.proposal_id || "").slice(0, 8))}</code> <span class="gw-batch-item">${esc(r.summary || r.workflow_name || "Proposal")}</span></li>`).join("")}</ul>`;
    const notes: string[] = [];
    if (more) notes.push(`${more} more after these`);
    if (individual && !running) notes.push(plural(individual, "needs individual review", "need individual review"));
    if (secrets && !running) notes.push(`${secrets} ${secrets === 1 ? "asks" : "ask"} for secrets: approve on ${secrets === 1 ? "its" : "their"} own card`);
    const note = notes.length ? `<span class="gw-batch-note">${esc(notes.join(" · "))}</span>` : "";
    let buttons: string;
    if (running) {
      buttons = `<button type="button" class="btn primary gw-batch-btn" disabled>Approving ${n}…</button>`;
    } else if (st && st.confirm) {
      buttons = `<button type="button" class="btn primary gw-batch-btn gw-batch-confirm">Confirm: approve ${n}</button>
        <button type="button" class="btn ghost gw-batch-cancel">Cancel</button>`;
    } else {
      buttons = `<button type="button" class="btn primary gw-batch-btn gw-batch-approve">Approve all (${n})</button>`;
    }
    actions = `<div class="gw-batch-actions">${buttons}${note}${opts.reviewLink ? `<a class="gw-batch-review" href="#g-needs-tray">Review in Needs you</a>` : ""}</div>`;
  }
  const result = st && st.result && !running
    ? `<div class="gw-batch-result${st.failed ? " gw-err" : ""}" role="status">${esc(st.result)}</div>`
    : "";
  const head = n >= 2 || running ? `<div class="gw-batch-head">${esc(plural(n, "proposal", "proposals"))} ready to approve together</div>` : "";
  return `<div class="gw-batch" data-batch-scope="${esc(scope)}">${head}${list}${actions}${result}</div>`;
}

// summarizeBatch reads the batch's results: a proposal that was already approved counts as approved.
function summarizeBatch(results: { id: string; status: string; message?: string }[]): { text: string; failed: boolean } {
  let approved = 0;
  const failures: string[] = [];
  for (const res of results) {
    const msg = res.message || "";
    if (res.status === "approved" || (res.status === "conflict" && /^proposal is (applied|approved)\b/.test(msg))) {
      approved++;
      continue;
    }
    const r = runsByProposal.get(res.id);
    const name = (r && r.summary) || res.id.slice(0, 8);
    failures.push(`${name}: ${msg || res.status.replace(/_/g, " ")}`);
  }
  let text = `${approved} approved`;
  if (failures.length) text += ` · ${failures.length} failed: ${failures.join("; ")}`;
  return { text, failed: failures.length > 0 };
}

function openNeedsYou(): void {
  const tab = isPhoneViewport() ? document.querySelector<HTMLElement>('#g-tabs [data-tab="needs"]') : null;
  if (tab) {
    tab.click();
    return;
  }
  trayUserToggled = true;
  trayCollapsed = false;
  renderTray();
  const trayEl = document.getElementById("g-needs-tray");
  if (trayEl && typeof trayEl.scrollIntoView === "function") trayEl.scrollIntoView({ block: "nearest", behavior: "smooth" });
}

// rerenderBatchViews redraws every place an Approve all bar or a busy proposal shows.
function rerenderBatchViews(): void {
  syncAllMessageActions();
  renderTray();
}

function wireBatchBar(container: Element | null, scope: string): void {
  const bar = container ? container.querySelector(`.gw-batch[data-batch-scope="${CSS.escape(scope)}"]`) : null;
  if (!bar) return;
  const ids = (): string[] => {
    const out: string[] = [];
    for (const li of bar.querySelectorAll<HTMLElement>(".gw-batch-list [data-batch-id]")) {
      const r = runsByProposal.get(li.dataset.batchId || "");
      if (r && r.proposal_id && batchEligible(r)) out.push(r.proposal_id);
    }
    return out.slice(0, BATCH_MAX);
  };
  bar.querySelector(".gw-batch-approve")?.addEventListener("click", () => {
    batchState.set(scope, { confirm: true, running: false, ids: [], result: "", failed: false });
    rerenderBatchViews();
  });
  bar.querySelector(".gw-batch-cancel")?.addEventListener("click", () => {
    batchState.delete(scope);
    rerenderBatchViews();
  });
  bar.querySelector(".gw-batch-review")?.addEventListener("click", (ev) => {
    ev.preventDefault();
    openNeedsYou();
  });
  bar.querySelector(".gw-batch-confirm")?.addEventListener("click", async () => {
    const sent = ids();
    if (sent.length < 2) {
      batchState.delete(scope);
      rerenderBatchViews();
      return;
    }
    batchState.set(scope, { confirm: false, running: true, ids: sent, result: "", failed: false });
    for (const id of sent) {
      batchBusy.add(id);
      busyState.set(id, "Approving…");
    }
    rerenderBatchViews();
    let summary: { text: string; failed: boolean };
    try {
      const res = await approveWorkflowProposalsBatch(sent);
      summary = summarizeBatch(res.results || []);
    } catch (e) {
      summary = { text: `Approve all failed: ${errMsg(e)}`, failed: true };
    }
    for (const id of sent) {
      batchBusy.delete(id);
      busyState.delete(id);
    }
    batchState.set(scope, { confirm: false, running: false, ids: [], result: summary.text, failed: summary.failed });
    rerenderBatchViews();
  });
}

function syncAllMessageActions(): void {
  const msgNodes = typeof document.querySelectorAll === "function"
    ? document.querySelectorAll<HTMLElement>(".g-msg.grimm[data-id]")
    : [];
  for (const msgNode of msgNodes) {
    const id = msgNode.dataset.id || "";
    if (!id || !msgTextById.has(id)) continue;
    syncMessageActions(msgNode, msgTextById.get(id), id);
  }
}

function syncMessageActions(msgNode: HTMLElement | null, text?: string, itemId?: string): void {
  if (!msgNode) return;
  if (itemId) msgTextById.set(itemId, text || "");
  const slot = msgNode.querySelector<HTMLElement>(".gw-msg-actions");
  if (!slot) return;
  const idPart = itemId || msgNode.dataset.id || "msg";
  const all = resolveMessagePendingEntries(text || "", idPart);
  // The group's Approve all bar shows under the message even though each card is in the tray.
  const batchScope = `msg:${idPart}`;
  const barHTML = isSessionArchived() ? "" : renderBatchBar(batchScope, all.map((e) => e.r), { reviewLink: !!document.getElementById("g-needs-tray") });
  // De-duplicate against #g-needs-tray: each pending action shows once in the always-reachable dock.
  const entries = all.filter((e) => !trayShowsProposal(e.r.proposal_id));
  if ((!entries.length && !barHTML) || isSessionArchived()) {
    slot.innerHTML = "";
    slot.hidden = true;
    return;
  }
  const activeKeys = new Set(entries.map((e) => itemKey(e.r)));
  if (isEditingActiveItemInside(slot, activeKeys)) return;
  slot.innerHTML = barHTML + entries.map((e) => renderInlineItemHTML(e.r, `msg:${idPart}:${itemKey(e.r)}`, { compact: true, note: e.note })).join("");
  slot.hidden = false;
  wireBatchBar(slot, batchScope);
  for (const e of entries) {
    const scopeKey = `msg:${idPart}:${itemKey(e.r)}`;
    const card = slot.querySelector(`[data-scope-key="${CSS.escape(scopeKey)}"]`);
    wireInlineItem(card, e.r, scopeKey, () => syncMessageActions(msgNode, msgTextById.get(idPart) || text || "", idPart));
  }
}

function populateAttachCard(node: HTMLElement, it: GrimmThreadItem | null | undefined, r: GrimmWorkflowItem | undefined): void {
  const data = (it && it.data) || {};
  const pid = data.proposalId || (r && r.proposal_id) || "";
  const runId = data.runId || (r && r.run_id) || "";
  const keyId = data.itemKey || pid || runId || itemKey(r);
  const wfName = (r && r.workflow_name) || data.workflowName || "Workflow";
  const stepTitle = (r && r.step_title) || data.stepTitle || "";
  const key = `attach:${(it && it.item_id) || keyId}:${keyId}`;
  const active = !!(r && isNeedsYou(r) && !isSessionArchived());

  node.className = `gw-card gw-attach-card ${active ? "gw-st-waiting" : "gw-st-muted"}`;
  node.dataset.proposalId = pid;
  node.dataset.itemKey = keyId;
  node.dataset.attachKey = key;

  if (active && r) {
    const noteHTML = it && it.body ? `<div class="gw-summary">${esc(it.body)}</div>` : "";
    const km = itemKindMeta(r);
    const inner = isSteerPending(r) ? renderSteerBlock(r, key) : !r.run_id ? renderProposalInlineBlock(r, key) : renderAskBlock(r, key);
    node.innerHTML = `<div class="gw-head">
        <div class="gw-title-wrap">
          <span class="gw-kind-pill gw-kind-${esc(km.cls)}">${esc(km.label)}</span>
          <span class="gw-title">${esc(wfName)}${stepTitle ? ` · ${esc(stepTitle)}` : ""}</span>
          ${km.id ? `<code class="gw-inline-id">${esc(km.id)}</code>` : ""}
        </div>
        <span class="gw-badge gw-badge-waiting"><i></i>Needs you</span>
      </div>
      <div class="gw-body">${noteHTML}${inner}</div>`;
    wireInlineItem(node, r, key, () => populateAttachCard(node, it, runsByProposal.get(keyId) || r));
  } else {
    const st = statusMeta(r, true);
    const resolvedRunId = runId || (r && r.run_id) || "";
    const href = resolvedRunId ? `/workflow-runs/${esc(resolvedRunId)}` : (data.proposalId ? `/workflow-proposals/${esc(data.proposalId)}` : "/workflows");
    node.innerHTML = `<div class="gw-head">
        <div class="gw-title-wrap">
          <span class="gw-title">${esc(wfName)}${stepTitle ? ` · ${esc(stepTitle)}` : ""}</span>
        </div>
        <div class="gw-links">
          <span class="gw-badge gw-badge-${esc(st.cls)}"><i></i>${esc(st.label)}</span>
          <a class="gw-link" href="${href}">${resolvedRunId ? "Open run →" : "Review →"}</a>
        </div>
      </div>`;
  }
}

function renderAttachCard(it?: GrimmThreadItem | null): HTMLDivElement {
  const data = (it && it.data) || {};
  const keyId = data.itemKey || data.proposalId || data.runId || "";
  const key = `attach:${(it && it.item_id) || keyId}:${keyId}`;
  if (it) attachItemsByKey.set(key, it);
  const node = document.createElement("div");
  populateAttachCard(node, it, runsByProposal.get(keyId));
  return node;
}

// needsTabOpen: the tray is the phone's Needs you tab right now (it then renders expanded).
function needsTabOpen(): boolean {
  const root = document.getElementById("grimm");
  return !!(root && root.dataset && root.dataset.tab === "needs");
}

// syncNeedsCount shows how many items wait on Zach on the phone's Needs you tab.
function syncNeedsCount(n: number): void {
  const countEl = document.getElementById("g-needs-count");
  if (!countEl) return;
  const text = n ? String(n) : "";
  if (countEl.textContent !== text) countEl.textContent = text;
  countEl.hidden = !n;
  // The chat header's Now running bar shows the same count (nowbar.ts).
  document.dispatchEvent(new CustomEvent("grimm-needs", { detail: n }));
}

function renderTray(): void {
  const trayEl = document.getElementById("g-needs-tray");
  if (!trayEl) return;
  if (isSessionArchived()) {
    trayEl.hidden = true;
    trayEl.innerHTML = "";
    syncNeedsCount(0);
    return;
  }
  const items: GrimmWorkflowItem[] = [];
  for (const r of runsByProposal.values()) {
    if (isNeedsYou(r)) items.push(r);
  }
  const pendingDevboxes: DevboxProposal[] = [];
  for (const p of devboxProposalsById.values()) {
    if (p.effective_status === "pending") pendingDevboxes.push(p);
  }
  pendingDevboxes.sort((a, b) => Date.parse(b.created_at || "") - Date.parse(a.created_at || ""));

  const totalCount = items.length + pendingDevboxes.length;
  syncNeedsCount(totalCount);
  if (!totalCount) {
    trayEl.hidden = true;
    trayEl.innerHTML = "";
    return;
  }
  items.sort((a, b) => (needsYouRank(a) - needsYouRank(b)) || (itemTime(b) - itemTime(a)));

  let nProp = 0, nAsk = 0, nSign = 0, nSec = 0, nSteer = 0;
  for (const r of items) {
    const km = itemKindMeta(r);
    if (km.cls === "steer") nSteer++;
    else if (km.cls === "proposal") nProp++;
    else if (km.cls === "signoff") nSign++;
    else if (km.cls === "secret") nSec++;
    else nAsk++;
  }
  const parts: string[] = [];
  if (pendingDevboxes.length) parts.push(`${pendingDevboxes.length} burst devbox${pendingDevboxes.length === 1 ? "" : "es"}`);
  if (nSign) parts.push(`${nSign} sign-off${nSign === 1 ? "" : "s"}`);
  if (nSec) parts.push(`${nSec} secret${nSec === 1 ? "" : "s"}`);
  if (nAsk) parts.push(`${nAsk} ask${nAsk === 1 ? "" : "s"}`);
  if (nProp) parts.push(`${nProp} proposal${nProp === 1 ? "" : "s"}`);
  if (nSteer) parts.push(`${nSteer} steer request${nSteer === 1 ? "" : "s"}`);

  const activeTrayKeys = new Set([
    ...items.map((r) => itemKey(r)),
    ...pendingDevboxes.map((p) => `devbox:${p.id}`),
  ]);
  if (isEditingActiveItemInside(trayEl, activeTrayKeys)) {
    const titleEl = trayEl.querySelector(".gw-tray-title");
    if (titleEl) titleEl.textContent = `Needs you (${totalCount})`;
    const sumEl = trayEl.querySelector(".gw-tray-summary");
    if (sumEl) sumEl.textContent = parts.join(" · ");
    return;
  }

  const collapsed = needsTabOpen() ? false : trayUserToggled ? trayCollapsed : isPhoneViewport();
  trayEl.hidden = false;
  trayEl.classList.toggle("is-collapsed", collapsed);
  // Expanded, the tray offers Approve all for its plain pending proposals; collapsed, it stays a bar.
  const trayBatch = collapsed ? "" : renderBatchBar("tray", items, { reviewLink: false });
  trayEl.innerHTML = `<div class="gw-tray-head">
      <button type="button" class="gw-tray-toggle" aria-expanded="${collapsed ? "false" : "true"}">
        <span class="gw-tray-dot" aria-hidden="true"></span>
        <strong class="gw-tray-title">Needs you (${totalCount})</strong>
        <span class="gw-tray-summary">${esc(parts.join(" · "))}</span>
        <span class="gw-tray-caret" aria-hidden="true">${collapsed ? "▸" : "▾"}</span>
      </button>
      ${trayBatch}
    </div>
    <div class="gw-tray-body"${collapsed ? " hidden" : ""}>
      ${pendingDevboxes.map((p) => renderDevboxCardHTML(p, `tray:devbox:${p.id}`, true)).join("")}
      ${items.map((r) => renderInlineItemHTML(r, `tray:${itemKey(r)}`, { compact: true, tray: true })).join("")}
    </div>`;

  const toggleBtn = trayEl.querySelector(".gw-tray-toggle");
  if (toggleBtn) {
    toggleBtn.addEventListener("click", () => {
      trayUserToggled = true;
      trayCollapsed = !collapsed;
      renderTray();
    });
  }
  if (!collapsed) {
    wireBatchBar(trayEl, "tray");
    for (const p of pendingDevboxes) {
      const scopeKey = `tray:devbox:${p.id}`;
      const itemNode = trayEl.querySelector<HTMLElement>(`[data-scope-key="${CSS.escape(scopeKey)}"]`);
      if (itemNode) wireDevboxCard(itemNode, p, scopeKey, renderTray);
    }
    for (const r of items) {
      const scopeKey = `tray:${itemKey(r)}`;
      const itemNode = trayEl.querySelector(`[data-scope-key="${CSS.escape(scopeKey)}"]`);
      wireInlineItem(itemNode, r, scopeKey, renderTray);
    }
  }
}

function populateAskCard(node: HTMLElement, it: GrimmThreadItem | null | undefined, r: GrimmWorkflowItem | undefined): void {
  const data = (it && it.data) || {};
  const pid = dataKey(data) || itemKey(r);
  const runId = data.runId || (r && r.run_id) || "";
  const askEventId = Number(data.askEventId || 0);
  const wfName = (r && r.workflow_name) || data.workflowName || "Workflow";
  const stepTitle = data.stepTitle || (r && r.step_title) || "";
  const key = `ask:${pid}:${askEventId}`;
  const isActive = !!(r && !isReleased(r) && askingZach(r.run_status) && (!askEventId || Number(r.ask_event_id) === askEventId));

  node.className = `gw-card gw-ask-card ${isActive ? "gw-st-waiting" : "gw-st-muted"}`;
  node.dataset.proposalId = pid;
  node.dataset.askKey = key;

  let bodyHTML = "";
  if (isActive && r) {
    bodyHTML = renderAskBlock(r, key);
  } else {
    const orig = (it && it.body) || "";
    bodyHTML = `<div class="gw-callout gw-callout-info">
      <div class="gw-callout-head">
        <b>Resolved</b>
        ${runId ? `<a class="gw-link" href="/workflow-runs/${esc(runId)}">Open run →</a>` : ""}
      </div>
      ${orig ? `<div class="gw-callout-note">${esc(firstLine(orig))}</div>` : ""}
    </div>`;
  }

  node.innerHTML = `<div class="gw-head">
      <div class="gw-title-wrap">
        <span class="gw-ico" aria-hidden="true">?</span>
        <span class="gw-title">${esc(wfName)}${stepTitle ? ` · ${esc(stepTitle)}` : ""}</span>
      </div>
      <span class="gw-badge ${isActive ? "gw-badge-waiting" : "gw-badge-muted"}"><i></i>${isActive ? "Waiting on Zach" : "Resolved"}</span>
    </div>
    <div class="gw-body">${bodyHTML}</div>`;

  if (isActive && r) {
    wireAskBlock(node.querySelector(`[data-ask-key="${CSS.escape(key)}"]`), r, key, () => populateAskCard(node, it, runsByProposal.get(pid) || r));
  }
}

function renderCard(it?: GrimmThreadItem | null): HTMLDivElement {
  const pid = (it && it.data && it.data.proposalId) || "";
  if (pid && it) threadItemsByProposal.set(pid, it);
  const node = document.createElement("div");
  populateCard(node, it, runsByProposal.get(pid));
  return node;
}

function renderAskCard(it?: GrimmThreadItem | null): HTMLDivElement {
  const data = (it && it.data) || {};
  const pid = dataKey(data);
  const askEventId = Number(data.askEventId || 0);
  const key = `ask:${pid}:${askEventId}`;
  if (it) askItemsByKey.set(key, it);
  const node = document.createElement("div");
  populateAskCard(node, it, runsByProposal.get(pid));
  return node;
}

function firstLine(s: string | undefined): string {
  const t = String(s || "").trim();
  if (!t) return "";
  const line = t.split("\n").map((x) => x.trim()).find(Boolean) || "";
  return line.length > 140 ? line.slice(0, 140) + "…" : line;
}

function isFinishedItem(r: GrimmWorkflowItem | null | undefined): boolean {
  if (!r) return false;
  if (r.run_id) {
    return r.run_status === "succeeded" || r.run_status === "failed" || r.run_status === "canceled";
  }
  return r.proposal_status !== "pending" && r.proposal_status !== "applied";
}

function activeRank(r: GrimmWorkflowItem): number {
  if (r.run_id) {
    if (askingZach(r.run_status)) return 0;
    if (r.run_status === "stalled" || (r.run_status === "running" && r.sent_back)) return 1;
    if (r.run_status === "running" || r.run_status === "starting" || r.run_status === "finding_project") return 2;
    if (r.run_status === "queued") return 3;
    return 5;
  }
  return r.proposal_status === "pending" ? 4 : 5;
}

function itemTime(r: GrimmWorkflowItem): number {
  const iso = r.run_finished_at || r.run_updated_at || r.decided_at || r.created_at || "";
  const ms = iso ? Date.parse(iso) : 0;
  return Number.isFinite(ms) ? ms : 0;
}

function displayTitle(r: GrimmWorkflowItem): string {
  return (r.summary || r.run_title || firstLine(r.input) || r.workflow_name || "Workflow").trim();
}

function panelDetail(r: GrimmWorkflowItem): { cls: string; text: string } | null {
  if (r.run_id) {
    if (r.run_status === "queued" && r.queue_reason) {
      return { cls: "info", text: r.queue_reason };
    }
    if (r.run_status === "running" && r.sent_back) {
      const reason = firstLine(r.last_back_reason);
      return { cls: "warn", text: reason ? `Sent back: ${reason}` : "Sent back to earlier step" };
    }
    if (askingZach(r.run_status)) {
      const why = firstLine(r.waiting_on || r.run_note);
      if (why) return { cls: "warn", text: why };
    }
    if ((r.run_status === "failed" || r.run_status === "stalled") && r.run_error) {
      return { cls: r.run_status === "failed" ? "err" : "warn", text: firstLine(r.run_error) };
    }
    return null;
  }
  if (r.proposal_status === "rejected" && r.reject_reason) {
    return { cls: "muted", text: firstLine(r.reject_reason) };
  }
  if (r.proposal_status === "withdrawn" && r.withdraw_reason) {
    return { cls: "muted", text: firstLine(r.withdraw_reason) };
  }
  if (r.proposal_status === "stale") {
    return { cls: "warn", text: "Workflow changed since proposal" };
  }
  return null;
}

function renderDepsSummaryHTML(r: GrimmWorkflowItem): string {
  const deps = Array.isArray(r.dependencies) ? r.dependencies : [];
  const downs = Array.isArray(r.dependents) ? r.dependents : [];
  if (!deps.length && !downs.length) return "";
  const parts: string[] = [];
  if (deps.length) {
    const items = deps.map((d) => {
      const href = d.kind === "proposal" ? `/workflow-proposals/${esc(d.id)}` : `/workflow-runs/${esc(d.id)}`;
      const label = d.title || (d.id || "").slice(0, 8);
      return `<a href="${href}">${esc(label)}</a> (${esc(d.status || d.state || "waiting")})`;
    }).join(", ");
    parts.push(`Waits on: ${items}`);
  }
  if (downs.length) {
    const items = downs.map((d) => {
      const href = d.kind === "proposal" ? `/workflow-proposals/${esc(d.id)}` : `/workflow-runs/${esc(d.id)}`;
      const label = d.title || (d.id || "").slice(0, 8);
      return `<a href="${href}">${esc(label)}</a> (${esc(d.status || "waiting")})`;
    }).join(", ");
    parts.push(`Blocks: ${items}`);
  }
  return `<div class="g-wf-detail g-wf-detail-muted">${parts.join(" · ")}</div>`;
}

function renderPanelItem(r: GrimmWorkflowItem): string {
  const st = statusMeta(r, true);
  const title = displayTitle(r);
  const href = r.run_id
    ? `/workflow-runs/${esc(r.run_id)}`
    : (r.proposal_id ? `/workflow-proposals/${esc(r.proposal_id)}` : "/workflows");
  const wfName = r.workflow_name || "Workflow";
  const host = r.host || "";
  const stepCount = r.step_count ?? 0;
  const runStep = r.run_step ?? -1;
  const stepText = (r.run_id && stepCount > 0 && runStep >= 0)
    ? `${Math.min(runStep + 1, stepCount)}/${stepCount}${r.step_title || r.step_id ? " · " + (r.step_title || r.step_id) : ""}`
    : "";
  const detail = panelDetail(r);
  const depsHTML = renderDepsSummaryHTML(r);
  const linkTag = isReleased(r) ? "untracked"
    : r.mode === "steer" && r.link_status === "active" ? "steering"
    : r.mode === "steer" && r.link_status === "pending" ? "steer pending"
    : r.mode === "watch" ? "tracked" : "";
  const proposalTag = !r.run_id ? `<span class="g-wf-tag">proposal</span>` : (linkTag ? `<span class="g-wf-tag">${esc(linkTag)}</span>` : "");
  const key = r.run_id || r.proposal_id || "";

  return `<article class="g-wf-item g-wf-st-${esc(st.cls)}" data-wf-key="${esc(key)}">
    <div class="g-wf-top">
      <a class="g-wf-title" href="${href}" title="${esc(title)}">${esc(title)}</a>
      <span class="g-wf-badge g-wf-badge-${esc(st.cls)}"><i></i>${esc(st.label)}</span>
    </div>
    <div class="g-wf-meta">
      <span class="g-wf-name">${esc(wfName)}</span>
      ${host ? `<code class="g-wf-host">${esc(host)}</code>` : ""}
      ${stepText ? `<span class="g-wf-step" title="Step ${esc(stepText)}">${esc(stepText)}</span>` : ""}
      ${proposalTag}
      <a class="g-wf-open" href="${href}" aria-label="${r.run_id ? "Open run" : "Review proposal"}">${r.run_id ? "Run ↗" : "Proposal ↗"}</a>
    </div>
    ${depsHTML}
    ${detail ? `<div class="g-wf-detail g-wf-detail-${esc(detail.cls)}" title="${esc(detail.text)}">${esc(detail.text)}</div>` : ""}
  </article>`;
}

function renderPanel(items?: (GrimmWorkflowItem | null | undefined)[] | null): void {
  const panel = document.getElementById("g-workflows-panel");
  if (!panel) return;
  const list = (items || []).filter((x): x is GrimmWorkflowItem => Boolean(x));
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

  const active: GrimmWorkflowItem[] = [];
  const finished: GrimmWorkflowItem[] = [];
  for (const r of list) {
    if (isFinishedItem(r)) finished.push(r);
    else active.push(r);
  }
  active.sort((a, b) => (activeRank(a) - activeRank(b)) || (itemTime(b) - itemTime(a)));
  finished.sort((a, b) => itemTime(b) - itemTime(a));

  let waiting = 0, running = 0, queued = 0, pending = 0;
  for (const r of active) {
    if (r.run_id) {
      if (askingZach(r.run_status)) waiting++;
      else if (r.run_status === "queued") queued++;
      else running++;
    } else if (r.proposal_status === "pending") {
      pending++;
    }
  }
  if (summaryEl) {
    const parts: string[] = [];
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

function isEditingInside(node: Element): boolean {
  const activeEl = document.activeElement;
  if (!activeEl || !node.contains(activeEl)) return false;
  return activeEl.classList.contains("gw-reply-area")
    || activeEl.classList.contains("gw-secret-input")
    || activeEl.classList.contains("gw-deny-reason")
    || activeEl.classList.contains("gw-edit-input")
    || activeEl.classList.contains("gw-edit-area");
}

function update(items?: GrimmWorkflowItem[] | null): void {
  const list = items || [];
  // Each update is the session's whole list: a run it no longer shows (untracked) drops out.
  runsByProposal.clear();
  // Typed launch secrets outlive a rerender, not their proposal: drop them once it is decided.
  const stillPending = new Set(list.filter((r) => r && r.proposal_id && !r.run_id && r.proposal_status === "pending").map((r) => r.proposal_id || ""));
  for (const pid of [...launchSecretDrafts.keys()]) {
    if (!stillPending.has(pid)) launchSecretDrafts.delete(pid);
  }
  for (const r of list) {
    const k = itemKey(r);
    if (!k) continue;
    runsByProposal.set(k, r);
    if (r.link_id) {
      const steerNodes = typeof document.querySelectorAll === "function"
        ? document.querySelectorAll<HTMLElement>(`.gw-steer-card[data-link-id="${CSS.escape(String(r.link_id))}"]`)
        : [];
      for (const sn of steerNodes) populateSteerCard(sn, steerItemsByLink.get(String(r.link_id)), r);
    }
    if (r.proposal_id) {
      const node = document.querySelector<HTMLElement>(`.gw-card:not(.gw-ask-card):not(.gw-attach-card)[data-proposal-id="${CSS.escape(r.proposal_id)}"]`);
      if (node) {
        const ed = editState.get(r.proposal_id);
        const dn = denyState.get(r.proposal_id);
        if ((ed && ed.open && r.proposal_status === "pending") || (dn && dn.open && r.proposal_status === "pending")) {
          // Keep active proposal editor / deny box untouched while pending.
        } else if (isEditingInside(node) && (askingZach(r.run_status) || (!r.run_id && r.proposal_status === "pending"))) {
          // Do not clobber active typing in reply/secret fields.
        } else {
          populateCard(node, threadItemsByProposal.get(r.proposal_id), r);
        }
      }
    }
    // Ask cards key by their item: the proposal, else the run (a tracked run has no proposal).
    const askNodes = typeof document.querySelectorAll === "function"
      ? document.querySelectorAll<HTMLElement>(`.gw-ask-card[data-proposal-id="${CSS.escape(k)}"]`)
      : [];
    for (const askNode of askNodes) {
      if (isEditingInside(askNode) && askingZach(r.run_status)) continue;
      const key = askNode.dataset.askKey || "";
      populateAskCard(askNode, askItemsByKey.get(key), r);
    }
    const attachNodes = typeof document.querySelectorAll === "function"
      ? document.querySelectorAll<HTMLElement>(`.gw-attach-card[data-item-key="${CSS.escape(k)}"], .gw-attach-card[data-proposal-id="${CSS.escape(k)}"]`)
      : [];
    for (const attachNode of attachNodes) {
      if (isEditingInside(attachNode) && isNeedsYou(r)) continue;
      const key = attachNode.dataset.attachKey || "";
      populateAttachCard(attachNode, attachItemsByKey.get(key), r);
    }
  }
  syncAllMessageActions();
  renderTray();
  renderPanel(list);
  scheduleMapRefresh();
}

// ---------- workflow map ----------
// The header's Map button (and the Workflows panel's, and the ⋯ menu's) opens the account's
// workflow map (workflow_dag.ts) over the session: every unfinished run and pending proposal and
// what each waits on, this session's nodes marked. A node this session tracks jumps back to its
// card here; any other opens its run, proposal or own Grimm session.

const MAP_SCOPE_KEY = "grimm-map-scope";
const mapState: { ctl: DagController | null; open: boolean; opener: HTMLElement | null; timer: ReturnType<typeof setTimeout> | null } = {
  ctl: null, open: false, opener: null, timer: null,
};

// rowForNode is this session's row of a map node: its run, else its proposal.
function rowForNode(n: DagNode): GrimmWorkflowItem | null {
  for (const r of runsByProposal.values()) {
    if (n.kind === "run" ? r.run_id === n.id : r.proposal_id === n.id && !r.run_id) return r;
  }
  return null;
}

function cssAttr(v: string): string {
  return typeof CSS !== "undefined" && typeof CSS.escape === "function" ? CSS.escape(v) : v.replace(/["\\]/g, "\\$&");
}

// focusWorkflowItem scrolls to the card of a row in this session (the Needs you tray first, then
// the newest card in the thread, then the Workflows panel) and flashes it.
function focusWorkflowItem(r: GrimmWorkflowItem): boolean {
  const key = itemKey(r);
  if (!key) return false;
  const k = cssAttr(key);
  const tray = document.getElementById("g-needs-tray");
  const pick = (sel: string): HTMLElement | null => {
    const all = document.querySelectorAll<HTMLElement>(sel);
    return all.length ? all[all.length - 1] as HTMLElement : null;
  };
  let node = tray && !tray.hidden ? tray.querySelector<HTMLElement>(`.gw-tray-item[data-item-key="${k}"]`) : null;
  if (node && tray && tray.classList.contains("is-collapsed")) tray.querySelector<HTMLElement>(".gw-tray-toggle")?.click();
  node = node
    || pick(`#g-items .gw-ask-card[data-proposal-id="${k}"]`)
    || pick(`#g-items .gw-card[data-proposal-id="${k}"]`)
    || pick(`#g-items [data-item-key="${k}"]`)
    || document.querySelector<HTMLElement>(`#g-workflows-panel [data-wf-key="${cssAttr(r.run_id || r.proposal_id || "")}"]`);
  if (!node) return false;
  if (node.closest("#g-right") && isPhoneViewport()) document.querySelector<HTMLElement>('#g-tabs [data-tab="team"]')?.click();
  node.scrollIntoView({ block: "center", behavior: "smooth" });
  node.classList.add("g-jump-highlight");
  setTimeout(() => node?.classList.remove("g-jump-highlight"), 2500);
  const field = node.querySelector<HTMLElement>(".gw-reply-area, .gw-secret-input");
  if (field) setTimeout(() => field.focus({ preventScroll: true }), 350);
  return true;
}

function mapActions(n: DagNode): DagAction[] {
  const r = rowForNode(n);
  if (!r || isReleased(r)) return [];
  const needs = ["ask", "signoff", "secret", "proposal"].includes(n.state);
  return [{
    label: needs ? (n.kind === "proposal" ? "Review in this chat" : "Answer in this chat") : "Show in this chat",
    primary: true,
    run: () => {
      closeMap();
      focusWorkflowItem(r);
    },
  }];
}

function setMapScope(scope: "all" | "session"): void {
  for (const b of document.querySelectorAll<HTMLElement>("#g-map [data-map-scope]")) {
    b.setAttribute("aria-pressed", b.dataset.mapScope === scope ? "true" : "false");
  }
  mapState.ctl?.setScope(scope);
  try { localStorage.setItem(MAP_SCOPE_KEY, scope); } catch (_) { /* private mode */ }
}

function openMap(opener?: HTMLElement | null): void {
  const dlg = document.getElementById("g-map");
  if (!dlg || !mapState.ctl) return;
  mapState.open = true;
  mapState.opener = opener || (document.activeElement as HTMLElement | null);
  dlg.hidden = false;
  document.getElementById("g-map-btn")?.setAttribute("aria-expanded", "true");
  void mapState.ctl.refresh();
  setTimeout(() => {
    mapState.ctl?.fit(false);
    document.querySelector<HTMLElement>("#g-map .dag-stage")?.focus({ preventScroll: true });
  }, 0);
}

function closeMap(): void {
  const dlg = document.getElementById("g-map");
  if (!dlg || !mapState.open) return;
  mapState.open = false;
  dlg.hidden = true;
  document.getElementById("g-map-btn")?.setAttribute("aria-expanded", "false");
  const back = mapState.opener;
  mapState.opener = null;
  if (back && document.contains(back)) back.focus({ preventScroll: true });
}

// scheduleMapRefresh re-reads the map soon after the session's runs change, so it follows the
// same stream the cards do.
function scheduleMapRefresh(): void {
  if (!mapState.ctl) return;
  if (mapState.timer) clearTimeout(mapState.timer);
  mapState.timer = setTimeout(() => { mapState.timer = null; void mapState.ctl?.refresh(); }, 600);
}

function initWorkflowMap(): void {
  const host = document.getElementById("g-map-dag");
  const dag = window.workflowDag;
  if (!host || !dag || mapState.ctl) return;
  let scope: "all" | "session" = "all";
  try { if (localStorage.getItem(MAP_SCOPE_KEY) === "session") scope = "session"; } catch (_) { /* private mode */ }
  const count = document.getElementById("g-map-count");
  mapState.ctl = dag.mount(host, {
    currentSession: sessionID(),
    scope,
    wheelPan: true,
    pollMs: () => (mapState.open ? 5000 : 30000),
    actions: mapActions,
    sessionEmptyText: "Nothing unfinished is linked to this session.",
    onUpdate: (u) => {
      if (count) {
        count.hidden = u.count === 0;
        count.textContent = String(u.count);
        count.classList.toggle("is-waiting", u.needsYou > 0);
      }
      const btn = document.getElementById("g-map-btn");
      if (btn) btn.title = `Workflow map: ${u.count} unfinished${u.needsYou ? `, ${u.needsYou} need${u.needsYou === 1 ? "s" : ""} you` : ""}`;
      const more = document.getElementById("g-more-map-val");
      if (more) more.textContent = u.count ? String(u.count) : "";
      const nAll = document.getElementById("g-map-n-all");
      if (nAll) nAll.textContent = String(u.count);
      const nSes = document.getElementById("g-map-n-session");
      if (nSes) nSes.textContent = String(u.sessionCount);
    },
  });
  setMapScope(scope);
  const opener = (id: string, closeMenu?: boolean): void => {
    document.getElementById(id)?.addEventListener("click", (e) => {
      e.stopPropagation();
      if (closeMenu) {
        const pop = document.getElementById("g-more-pop");
        if (pop) pop.hidden = true;
        document.querySelector(".g-bar")?.classList.remove("is-expanded");
        document.getElementById("g-bar-toggle")?.setAttribute("aria-expanded", "false");
      }
      if (mapState.open) closeMap();
      else openMap(closeMenu ? document.getElementById("g-bar-toggle") : e.currentTarget as HTMLElement);
    });
  };
  opener("g-map-btn");
  opener("g-workflows-map");
  opener("g-more-map", true);
  document.getElementById("g-map-close")?.addEventListener("click", closeMap);
  const dlg = document.getElementById("g-map");
  dlg?.addEventListener("click", (e) => {
    const t = e.target as HTMLElement;
    if (t === dlg) { closeMap(); return; }
    const sc = t.closest<HTMLElement>("[data-map-scope]");
    if (sc) setMapScope(sc.dataset.mapScope === "session" ? "session" : "all");
    if (t.closest('[data-dag-scope="all"]')) setMapScope("all");
  });
  document.addEventListener("keydown", (e) => {
    if (!mapState.open || e.key !== "Escape") return;
    e.preventDefault();
    e.stopPropagation();
    if (mapState.ctl?.selected()) mapState.ctl.select(null);
    else closeMap();
  }, true);
}

try {
  if (typeof document !== "undefined" && typeof document.getElementById === "function") {
    if (document.readyState === "loading") document.addEventListener("DOMContentLoaded", initWorkflowMap);
    else initWorkflowMap();
  }
} catch (_) {
  // The map is an extra; a page or harness without it keeps every card working.
}

function devboxProviderLabel(name: string): string {
  if (name === "hetzner_auction") return "Hetzner Auction";
  if (name === "hetzner_cloud") return "Hetzner Cloud";
  return name || "Burst devbox";
}

function formatDevboxReposText(repos?: { repo: string; directory?: string }[] | null): string {
  if (!Array.isArray(repos) || repos.length === 0) return "";
  return repos.map((r) => (r.directory ? `${r.repo}:${r.directory}` : r.repo)).join("\n");
}

function parseDevboxReposText(raw: string): { repo: string; directory?: string }[] {
  const out: { repo: string; directory?: string }[] = [];
  for (const part of raw.split(/[\n,]+/)) {
    const trimmed = part.trim();
    if (!trimmed) continue;
    const colon = trimmed.indexOf(":");
    if (colon > 0 && !trimmed.startsWith("https://") && !trimmed.startsWith("http://") && !trimmed.startsWith("git@")) {
      const repo = trimmed.slice(0, colon).trim();
      const directory = trimmed.slice(colon + 1).trim();
      if (repo) out.push(directory ? { repo, directory } : { repo });
    } else {
      out.push({ repo: trimmed });
    }
  }
  return out;
}

function devboxDraftFor(p: DevboxProposal) {
  let d = devboxDrafts.get(p.id);
  if (!d) {
    d = {
      idleTimeoutMin: p.idle_timeout_min || 60,
      hardLifetimeMin: p.hard_lifetime_min || 480,
      spendCapUsd: p.spend_cap_usd || 2.5,
      reposText: formatDevboxReposText(p.repos),
    };
    devboxDrafts.set(p.id, d);
  }
  return d;
}

function devboxCostSummary(p: DevboxProposal, idleMin: number, hardMin: number, spendCap: number): string {
  const hourly = Number(p.hourly_usd || 0);
  const estHours = Math.min(3 + idleMin / 60, hardMin / 60);
  const estTotal = Math.round(estHours * hourly * 100) / 100;
  return `$${hourly.toFixed(2)}/h · est. ~$${estTotal.toFixed(2)} (${estHours.toFixed(1)}h) · cap $${spendCap.toFixed(2)}`;
}

function renderDevboxCardHTML(p: DevboxProposal, scopeKey: string, compact: boolean): string {
  const eff = p.effective_status || p.status || "pending";
  const pending = eff === "pending";
  const spec = p.spec_json || ({} as DevboxProposal["spec_json"]);
  const draft = devboxDraftFor(p);
  const idleMin = pending ? draft.idleTimeoutMin : p.idle_timeout_min;
  const hardMin = pending ? draft.hardLifetimeMin : p.hard_lifetime_min;
  const spendCap = pending ? draft.spendCapUsd : p.spend_cap_usd;

  let badge = "Needs you";
  let badgeCls = "waiting";
  if (eff === "approved") {
    badge = p.devbox_state ? `Approved · ${p.devbox_state}` : "Approved";
    badgeCls = "running";
  } else if (eff === "denied") {
    badge = "Denied";
    badgeCls = "canceled";
  } else if (eff === "expired") {
    badge = "Expired";
    badgeCls = "canceled";
  } else if (eff === "superseded") {
    badge = "Superseded";
    badgeCls = "canceled";
  }

  const specParts: string[] = [devboxProviderLabel(p.provider)];
  if (spec.cpus) specParts.push(`${spec.cpus}c`);
  if (spec.ramGiB) specParts.push(`${spec.ramGiB} GB RAM`);
  if (spec.diskGB) specParts.push(`${spec.diskGB} GB NVMe`);
  if (spec.location) specParts.push(spec.location.toUpperCase());
  if (spec.bootEstMin) specParts.push(`~${spec.bootEstMin}m boot`);

  const costText = devboxCostSummary(p, idleMin, hardMin, spendCap);
  const provisioning = eff === "approved" && (p.devbox_state === "provisioning" || p.devbox_state === "bootstrapping" || p.devbox_state === "verifying");
  const hostInfo = p.devbox_host_name ? `<div class="gw-devbox-meta">Host: <code>${esc(p.devbox_host_name)}</code>${p.devbox_error ? ` · <span class="gw-err">${esc(p.devbox_error)}</span>` : ""}</div>` : "";
  const provisionNote = provisioning
    ? p.devbox_state === "verifying"
      ? `<div class="gw-devbox-meta">Verifying end-to-end readiness (Paseo, providers, git credentials, repositories) before marking ready.</div>`
      : `<div class="gw-devbox-meta">Provisioning runs on the server (a Hetzner auction box takes about 20 minutes); closing this page does not stop it.</div>`
    : "";
  const decidedRepos = !pending && Array.isArray(p.repos) && p.repos.length > 0
    ? `<div class="gw-devbox-meta">Repos: ${p.repos.map((r) => `<code>${esc(r.directory ? `${r.repo} (${r.directory})` : r.repo)}</code>`).join(", ")}</div>`
    : "";
  const controls = pending
    ? `<div class="gw-devbox-caps">
        <label class="gw-devbox-field"><span>Idle (min)</span><input type="number" class="gw-devbox-idle" min="5" max="1440" step="5" value="${esc(String(idleMin))}"${draft.busy ? " disabled" : ""}></label>
        <label class="gw-devbox-field"><span>Hard cap (min)</span><input type="number" class="gw-devbox-hard" min="15" max="2880" step="15" value="${esc(String(hardMin))}"${draft.busy ? " disabled" : ""}></label>
        <label class="gw-devbox-field"><span>Spend cap ($)</span><input type="number" class="gw-devbox-cap" min="0.5" max="50" step="0.25" value="${esc(spendCap.toFixed(2))}"${draft.busy ? " disabled" : ""}></label>
      </div>
      <label class="gw-devbox-repos-field"><span>Repositories to clone (optional, one per line: <code>owner/repo</code> or <code>owner/repo:/path</code>)</span>
        <textarea class="gw-devbox-repos" rows="2" placeholder="owner/repo or owner/repo:/path"${draft.busy ? " disabled" : ""}>${esc(draft.reposText)}</textarea>
      </label>
      ${draft.error ? `<div class="gw-err">${esc(draft.error)}</div>` : ""}
      <div class="gw-actions">
        <button type="button" class="gw-btn gw-btn-primary gw-devbox-approve"${draft.busy ? " disabled" : ""}>${draft.busy === "approve" ? "Approving…" : "Approve &amp; provision"}</button>
        <button type="button" class="gw-btn gw-devbox-deny"${draft.busy ? " disabled" : ""}>${draft.busy === "deny" ? "Denying…" : "Deny"}</button>
      </div>`
    : `${decidedRepos}<div class="gw-devbox-meta">Caps: ${esc(String(idleMin))}m idle · ${esc(String(hardMin))}m hard · $${esc(spendCap.toFixed(2))} max${p.decided_by ? ` · by ${esc(p.decided_by)}` : ""}</div>`;

  return `<div class="gw-card gw-devbox-card${compact ? " gw-tray-item" : ""}" data-devbox-proposal-id="${esc(p.id)}" data-scope-key="${esc(scopeKey)}" data-item-key="devbox:${esc(p.id)}">
    <div class="gw-head">
      <span class="gw-badge gw-badge-${badgeCls}"><i></i>${esc(badge)}</span>
      <strong class="gw-title">Burst devbox</strong>
      <span class="gw-meta">${esc(specParts.join(" · "))}</span>
    </div>
    ${p.trigger_reason ? `<div class="gw-summary">${esc(p.trigger_reason)}</div>` : ""}
    <div class="gw-devbox-cost">${esc(costText)}</div>
    ${hostInfo}
    ${provisionNote}
    ${controls}
  </div>`;
}

function wireDevboxCard(node: HTMLElement, p: DevboxProposal, _scopeKey: string, rerender: () => void): void {
  const draft = devboxDraftFor(p);
  const idleInput = node.querySelector<HTMLInputElement>(".gw-devbox-idle");
  const hardInput = node.querySelector<HTMLInputElement>(".gw-devbox-hard");
  const capInput = node.querySelector<HTMLInputElement>(".gw-devbox-cap");
  const reposInput = node.querySelector<HTMLTextAreaElement>(".gw-devbox-repos");
  const costEl = node.querySelector<HTMLElement>(".gw-devbox-cost");

  const syncCost = (): void => {
    if (idleInput) {
      const v = Number.parseInt(idleInput.value, 10);
      if (Number.isFinite(v) && v > 0) draft.idleTimeoutMin = v;
    }
    if (hardInput) {
      const v = Number.parseInt(hardInput.value, 10);
      if (Number.isFinite(v) && v > 0) draft.hardLifetimeMin = v;
    }
    if (capInput) {
      const v = Number.parseFloat(capInput.value);
      if (Number.isFinite(v) && v > 0) draft.spendCapUsd = v;
    }
    if (costEl) costEl.textContent = devboxCostSummary(p, draft.idleTimeoutMin, draft.hardLifetimeMin, draft.spendCapUsd);
  };

  idleInput?.addEventListener("input", syncCost);
  hardInput?.addEventListener("input", syncCost);
  capInput?.addEventListener("input", syncCost);
  reposInput?.addEventListener("input", () => {
    draft.reposText = reposInput.value;
    draft.reposTouched = true;
  });

  const approveBtn = node.querySelector<HTMLButtonElement>(".gw-devbox-approve");
  approveBtn?.addEventListener("click", async () => {
    syncCost();
    if (reposInput && draft.reposTouched) {
      draft.reposText = reposInput.value;
    }
    draft.busy = "approve";
    draft.error = "";
    refreshAllDevboxCards();
    try {
      const approvePayload: {
        idleTimeoutMin: number;
        hardLifetimeMin: number;
        spendCapUsd: number;
        repos?: { repo: string; directory?: string }[];
      } = {
        idleTimeoutMin: draft.idleTimeoutMin,
        hardLifetimeMin: draft.hardLifetimeMin,
        spendCapUsd: draft.spendCapUsd,
      };
      if (draft.reposTouched) {
        approvePayload.repos = parseDevboxReposText(draft.reposText);
      }
      const resp = await approveDevboxProposal(p.id, approvePayload);
      devboxProposalsById.set(p.id, {
        ...p,
        status: "approved",
        effective_status: "approved",
        idle_timeout_min: resp.idleTimeoutMin,
        hard_lifetime_min: resp.hardLifetimeMin,
        spend_cap_usd: resp.spendCapUsd,
        devbox_id: resp.devboxId,
        devbox_host_name: resp.hostName,
        devbox_state: resp.state,
        repos: draft.reposTouched ? approvePayload.repos : p.repos,
      });
      draft.busy = undefined;
      draft.error = "";
    } catch (err) {
      draft.busy = undefined;
      draft.error = err instanceof Error ? err.message : String(err);
    }
    refreshAllDevboxCards();
    rerender();
    renderTray();
  });

  const denyBtn = node.querySelector<HTMLButtonElement>(".gw-devbox-deny");
  denyBtn?.addEventListener("click", async () => {
    draft.busy = "deny";
    draft.error = "";
    refreshAllDevboxCards();
    try {
      await denyDevboxProposal(p.id);
      devboxProposalsById.set(p.id, {
        ...p,
        status: "denied",
        effective_status: "denied",
      });
      draft.busy = undefined;
      draft.error = "";
    } catch (err) {
      draft.busy = undefined;
      draft.error = err instanceof Error ? err.message : String(err);
    }
    refreshAllDevboxCards();
    rerender();
    renderTray();
  });
}

function populateDevboxInlineNode(node: HTMLElement, pid: string, fallbackBody: string): void {
  node.dataset.devboxProposalId = pid;
  const p = devboxProposalsById.get(pid);
  if (!p) {
    node.innerHTML = `<div class="gw-card gw-devbox-card"><div class="gw-summary">${esc(fallbackBody || "Burst devbox proposal")}</div></div>`;
    return;
  }
  const scopeKey = `inline:devbox:${pid}`;
  node.innerHTML = renderDevboxCardHTML(p, scopeKey, false);
  const card = node.querySelector<HTMLElement>(`[data-scope-key="${CSS.escape(scopeKey)}"]`);
  if (card) wireDevboxCard(card, p, scopeKey, () => populateDevboxInlineNode(node, pid, fallbackBody));
}

function renderDevboxCard(it?: GrimmThreadItem | null): HTMLDivElement {
  const data = (it && it.data) || {};
  const pid = String(data.proposalId || "");
  const fallbackBody = (it && it.body) || "";
  const node = document.createElement("div");
  node.dataset.devboxFallback = fallbackBody;
  populateDevboxInlineNode(node, pid, fallbackBody);
  return node;
}

function refreshAllDevboxCards(): void {
  if (typeof document === "undefined") return;
  const nodes = document.querySelectorAll<HTMLElement>("[data-devbox-proposal-id]");
  for (const node of nodes) {
    if (node.closest("#g-needs-tray")) continue;
    if (node.classList.contains("gw-devbox-card")) continue;
    const pid = node.dataset.devboxProposalId || "";
    if (!pid) continue;
    const active = document.activeElement;
    if (active && node.contains(active) && (active.tagName === "INPUT" || active.tagName === "TEXTAREA")) continue;
    populateDevboxInlineNode(node, pid, node.dataset.devboxFallback || "");
  }
}

function updateDevboxProposals(items: DevboxProposal[]): void {
  devboxProposalsById.clear();
  for (const item of items || []) {
    if (item && item.id) devboxProposalsById.set(item.id, item);
  }
  refreshAllDevboxCards();
  renderTray();
}

// "Propose devbox" (atop the Team column, and in Fleet on a phone, when the server runs devboxes):
// quotes a burst devbox now, with no queue pressure needed. The proposal arrives as a card under
// Needs you through the stream. Every copy of the control shares one state.
function initDevboxPropose(): void {
  const btns = Array.from(document.querySelectorAll<HTMLButtonElement>(".g-devbox-propose-btn"));
  const statuses = Array.from(document.querySelectorAll<HTMLElement>(".g-devbox-propose-status"));
  if (!btns.length) return;
  const setStatus = (html: string): void => {
    for (const s of statuses) s.innerHTML = html;
  };
  const setBusy = (busy: boolean): void => {
    for (const b of btns) b.disabled = busy;
  };
  let busy = false;
  const propose = async (): Promise<void> => {
    if (busy) return;
    busy = true;
    setBusy(true);
    setStatus("Quoting…");
    const sessionId = document.getElementById("grimm")?.dataset.session || "";
    try {
      const p = await proposeDevbox(sessionId ? { sessionId } : {});
      const parts = [devboxProviderLabel(p.provider)];
      if (p.cpus) parts.push(`${p.cpus}c`);
      if (p.ramGiB) parts.push(`${p.ramGiB} GB`);
      parts.push(`$${Number(p.hourlyUsd || 0).toFixed(2)}/h`);
      setStatus(esc(`Proposed: ${parts.join(" · ")}. Approve or deny it under Needs you.`));
    } catch (err) {
      setStatus(`<span class="g-err">${esc(err instanceof Error ? err.message : String(err))}</span>`);
    } finally {
      busy = false;
      setBusy(false);
    }
  };
  for (const b of btns) b.addEventListener("click", () => void propose());
}

try {
  if (typeof document !== "undefined" && typeof document.getElementById === "function") {
    if (document.readyState === "loading") document.addEventListener("DOMContentLoaded", initDevboxPropose);
    else initDevboxPropose();
  }
} catch (_) {
  // Optional control; the cards work without it.
}

window.grimmRuns = {
  renderCard,
  renderAskCard,
  renderAttachCard,
  renderSteerCard,
  renderDevboxCard,
  updateDevboxProposals,
  setMessageAttachments,
  isPendingProposal,
  syncMessageActions,
  findMentionedPending,
  renderTray,
  openNeedsYou,
  update,
  renderPanel,
  openMap,
  closeMap,
};
