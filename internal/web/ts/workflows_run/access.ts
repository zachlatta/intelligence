// The Access panel of a V2 run's page (/workflow-runs/{id}, #run-access): what access this run
// needs and how the owner acts on it, on the run's own page.
//
// Reads are /api/sql: secret_approval_status (the approvals it waits on and those decided before,
// with what it requested), ssh_targets (the account's enabled targets), ssh_grant_status and
// ssh_sessions (this run's grants and sessions; never a session's command). Writes are the
// existing owner-only, same-origin routes, from this signed-in browser session only:
// POST /api/secret-approvals/{id}/approve|deny, POST /api/ssh-grants and
// POST /api/ssh-grants/{id}/revoke. Nothing is granted or decided without the owner's click, and
// an unrestricted SSH grant needs a separate, deliberate choice. Notices and errors never repeat a
// command.

import { APIError, fetchJSON, querySQLRows } from "../api/client";
import { esc } from "../lib/format";

export interface AccessApproval {
  id: string;
  catalog_name: string;
  catalog_engine: string;
  scope: "per_run" | "per_use";
  why: string;
  cost_estimate: string;
  status: "pending" | "approved" | "denied";
  effective_status: "pending" | "approved" | "denied" | "run_ended";
  actionable: boolean;
  requested_at: string;
  decided_at: string | null;
  decided_by: string;
  used_at: string | null;
  requested_access: string | null;
  /** The run's request's delivery; null: the catalog's. */
  requested_delivery: string | null;
  request_source: string | null;
  catalog_delivery?: string;
  /** How many live grants could cover the run (the broker uses the most specific). */
  live_grants?: number;
  /** The distinct access each of those grants would give (write where none is pinned). */
  grant_accesses?: string[] | null;
  /** The distinct delivery each of those grants would give. */
  possible_deliveries?: string[] | null;
}

export interface SSHTargetRow {
  id: string;
  name: string;
  login: string;
  address: string;
  port: number;
  max_session_seconds: number;
}

export interface SSHGrantRow {
  id: string;
  target: string;
  login: string;
  address: string;
  port: number;
  command: string | null;
  reason: string;
  granted_by: string;
  granted_at: string;
  expires_at: string;
  revoked_at: string | null;
  revoked_by: string;
  revoke_reason: "" | "manual" | "run_ended" | "target_disabled";
  state: "live" | "expired" | "revoked";
  sessions: number;
  open_sessions: number;
  last_session_at: string | null;
}

export interface SSHSessionRow {
  id: string;
  target: string;
  command_match: "pinned" | "unpinned";
  command_bytes: number;
  started_at: string;
  expires_at: string;
  ended_at: string | null;
  end_reason: string;
  exit_status: number | null;
}

export interface AccessData {
  runStatus: string;
  v2: boolean;
  approvals: AccessApproval[];
  targets: SSHTargetRow[];
  grants: SSHGrantRow[];
  sessions: SSHSessionRow[];
}

/** The SSH grant being reviewed: what Grant will send, as the owner confirmed it. */
export interface GrantReview {
  target: SSHTargetRow;
  minutes: number;
  mode: "exact" | "any";
  command: string;
  reason: string;
}

export interface AccessState {
  run: string;
  title: string;
  data: AccessData | null;
  loaded: boolean;
  busy: boolean;
  notice: string;
  error: string;
  target: string;
  minutes: number;
  mode: "exact" | "any";
  command: string;
  reason: string;
  understood: boolean;
  review: GrantReview | null;
  revoking: string;
  /** Each collapsible section's open state as the owner left it, by id: a redraw keeps it. */
  open: Record<string, boolean>;
}

const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
/** The grant lengths offered: short, and each one explicit (the server allows at most 24 hours). */
export const DURATIONS = [5, 15, 30, 60, 120, 240];
export const DEFAULT_MINUTES = 30;
const MAX_COMMAND = 4096;

export const ended = (status: string): boolean => status === "succeeded" || status === "failed" || status === "canceled";

export function newAccessState(run: string, title: string): AccessState {
  return {
    run,
    title,
    data: null,
    loaded: false,
    busy: false,
    notice: "",
    error: "",
    target: "",
    minutes: DEFAULT_MINUTES,
    mode: "exact",
    command: "",
    reason: "",
    understood: false,
    review: null,
    revoking: "",
    open: {},
  };
}

const when = (iso: string | null | undefined): string => (iso ? new Date(iso).toLocaleString() : "");
const clock = (d: Date): string => d.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" });

/** A length of time in words: "5 minutes", "1 hour", "2 hours", "90 minutes". */
export function span(minutes: number): string {
  if (minutes >= 60 && minutes % 60 === 0) return minutes === 60 ? "1 hour" : `${minutes / 60} hours`;
  return minutes === 1 ? "1 minute" : `${minutes} minutes`;
}

/** How long from now until iso: "in 12 minutes", "3 hours ago". */
export function fromNow(iso: string, now: Date): string {
  const ms = new Date(iso).getTime() - now.getTime();
  const m = Math.max(1, Math.round(Math.abs(ms) / 60e3));
  const n = m >= 120 ? `${Math.round(m / 60)} hours` : m === 1 ? "1 minute" : `${m} minutes`;
  return ms >= 0 ? `in ${n}` : `${n} ago`;
}

const where = (t: { login: string; address: string; port: number }): string =>
  `${t.login} on ${t.address}${t.port && t.port !== 22 ? ` port ${t.port}` : ""}`;

const kindOf = (a: AccessApproval): string => (a.catalog_engine === "pdw" ? "PDW" : "Proxy secret");

/**
 * Whether PDW access is read-only whatever grant covers the run: the run asked for read-only
 * (no grant widens it), or every live grant that could cover it pins read.
 */
export function readOnlyGuaranteed(a: AccessApproval): boolean {
  if (a.requested_access === "read") return true;
  const g = a.grant_accesses ?? [];
  return (a.live_grants ?? 0) > 0 && g.length > 0 && g.every((x) => x === "read");
}

/** PDW access that may include write: neither the request nor every grant limits it to read. */
export const mayWrite = (a: AccessApproval): boolean => a.catalog_engine === "pdw" && !readOnlyGuaranteed(a) && (a.live_grants ?? 0) > 0;

/** The access in words, never claiming read-only unless it is guaranteed. */
export function accessText(a: AccessApproval): { text: string; warn: boolean } {
  if (a.catalog_engine !== "pdw") return { text: "calls to its API through the gateway", warn: false };
  if (a.requested_access === "read") return { text: "read-only: the run asked for read-only, and no grant widens it", warn: false };
  if (readOnlyGuaranteed(a)) return { text: "read-only: every live grant that could cover the run is read-only", warn: false };
  if (!(a.live_grants ?? 0)) return { text: "not decided: no live grant covers the run now, so its PDW requests are refused whatever you choose", warn: true };
  const asked = a.requested_access === "write" ? "The run asked for read and write" : "The run did not ask for read-only";
  return { text: `may include write. ${asked}, and a grant that could cover it allows write (PDW's own review still decides each change)`, warn: true };
}

const intoGuest = (d: string): boolean => d === "exec_env" || d === "tmpfs_file";

function oneDelivery(d: string): string {
  if (d === "proxy") return "proxy: through the gateway, the value never enters the container";
  if (d === "exec_env") return "exec_env: the value enters the container as an environment variable";
  if (d === "tmpfs_file") return "tmpfs_file: the value enters the container as a file in its memory";
  return d;
}

/**
 * The delivery in words: what every live grant that could cover the run would give. A grant may
 * pin one that differs from the request; when they differ, each is named, and a value that would
 * enter the container is flagged.
 */
export function deliveryText(a: AccessApproval): { text: string; warn: boolean } {
  const possible = a.possible_deliveries ?? [];
  const asked = a.requested_delivery ?? a.catalog_delivery ?? "";
  const warn = possible.some(intoGuest);
  if (possible.length === 1 && possible[0]) {
    const d = possible[0];
    const pinned = asked && d !== asked ? ` (the run asked for ${asked}; the grant gives ${d})` : "";
    return { text: `${oneDelivery(d)}${pinned}`, warn };
  }
  if (possible.length > 1) {
    return {
      text: `depends on which grant covers the run: ${possible.join(" or ")}${asked ? ` (the run asked for ${asked})` : ""}.${warn ? " With exec_env or tmpfs_file the value enters the container." : ""}`,
      warn,
    };
  }
  return { text: asked ? `${oneDelivery(asked)}, as asked; no live grant covers the run now` : "no live grant covers the run now", warn: intoGuest(asked) };
}

const scopeText = (a: AccessApproval): string =>
  a.scope === "per_use" ? "one use (asked again for every call)" : "this whole run";

/** The state an approval in the history is in, as a badge's class and words. */
export function approvalHistory(a: AccessApproval): { cls: string; label: string; detail: string } {
  if (a.effective_status === "run_ended") {
    return { cls: "", label: "ended", detail: "the run ended before anyone decided; nothing was approved" };
  }
  if (a.status === "denied") return { cls: "red", label: "denied", detail: `by ${a.decided_by} ${when(a.decided_at)}` };
  if (a.status === "approved" && a.scope === "per_use" && a.used_at) {
    return { cls: "green", label: "approved, used", detail: `by ${a.decided_by} ${when(a.decided_at)}; used ${when(a.used_at)}` };
  }
  if (a.status === "approved") return { cls: "green", label: "approved", detail: `by ${a.decided_by} ${when(a.decided_at)}` };
  return { cls: "orange", label: "waiting", detail: "" };
}

/** The state a grant is in, as a badge's class and words. */
export function grantHistory(g: SSHGrantRow, now: Date): { cls: string; label: string; detail: string } {
  if (g.state === "live") return { cls: "green", label: "live", detail: `until ${when(g.expires_at)} (${fromNow(g.expires_at, now)})` };
  if (g.state === "expired") return { cls: "", label: "expired", detail: `ended ${when(g.expires_at)}` };
  if (g.revoke_reason === "run_ended") return { cls: "", label: "ended", detail: `with the run, ${when(g.revoked_at)}` };
  if (g.revoke_reason === "target_disabled") return { cls: "", label: "ended", detail: `the target was removed, ${when(g.revoked_at)}` };
  return { cls: "red", label: "revoked", detail: `revoked by ${g.revoked_by || "the owner"} ${when(g.revoked_at)}` };
}

const sessionEnd: Record<string, string> = {
  exit: "the command finished",
  expired: "its time ran out",
  revoked: "the grant was revoked or the run ended",
  drained: "the gateway restarted",
  error: "an error",
  client_gone: "the agent went away",
  lost: "the gateway lost it",
};

/** The panel's markup for s at now. */
export function accessHTML(s: AccessState, now: Date): string {
  const msgs = `${s.error ? `<p class="banner" role="alert" id="run-access-error">${esc(s.error)}</p>` : ""}${
    s.notice ? `<p class="meta" role="status" id="run-access-status">${esc(s.notice)}</p>` : ""
  }`;
  if (!s.loaded || !s.data) return `${msgs}<p class="meta">Loading this run's access…</p>`;
  const d = s.data;
  if (!d.v2) return `${msgs}<p class="meta">This is a V1 run: its agents use their host's own access.</p>`;
  const over = ended(d.runStatus);
  const parts: string[] = [];
  parts.push(
    `<div class="ra-bar"><span class="meta">${over ? "This run has ended: nothing waits on you, and no access can be granted to it. Its history stays below." : "Nothing here is granted or decided until you choose."}</span><span class="grow"></span><button type="button" class="btn sm ghost" id="run-access-refresh"${s.busy ? " disabled" : ""}>Refresh</button></div>`,
  );
  parts.push(msgs);

  // Approvals this run waits on.
  const waiting = d.approvals.filter((a) => a.actionable);
  const decided = d.approvals.filter((a) => !a.actionable);
  parts.push(`<h3 class="ra-h">Waiting for your approval</h3>`);
  if (!waiting.length) {
    parts.push(`<p class="meta" id="run-access-none-waiting">${over ? "Nothing: the run has ended." : "No PDW or proxy secret approval is waiting."}</p>`);
  } else {
    parts.push(
      `<ul class="ra-list" id="run-access-waiting">${waiting
        .map(
          (a) => `<li class="ra-item" data-approval="${esc(a.id)}">
  <div class="ra-line"><span class="badge orange">waiting</span><span class="badge">${esc(kindOf(a))}</span><b class="mono">${esc(a.catalog_name)}</b><span class="meta">asked ${esc(when(a.requested_at))}</span></div>
  <dl class="ra-facts">
    <dt>Run</dt><dd>${esc(s.title || s.run)} <span class="meta mono">${esc(s.run.slice(0, 8))}</span></dd>
    <dt>Scope</dt><dd>${esc(scopeText(a))}</dd>
    <dt>Access</dt><dd${accessText(a).warn ? ' class="ra-warn"' : ""}>${esc(accessText(a).text)}</dd>
    <dt>Delivery</dt><dd${deliveryText(a).warn ? ' class="ra-warn"' : ""}>${esc(deliveryText(a).text)}</dd>
    ${a.why ? `<dt>Why</dt><dd>${esc(a.why)}</dd>` : ""}
    ${a.cost_estimate ? `<dt>Cost</dt><dd>${esc(a.cost_estimate)}</dd>` : ""}
  </dl>
  <div class="ra-actions"><button type="button" class="btn sm primary" data-approve="${esc(a.id)}"${s.busy ? " disabled" : ""}>${a.scope === "per_use" ? "Approve one use" : mayWrite(a) ? "Approve PDW for this run (may include write)" : `Approve ${esc(kindOf(a))} for this run`}</button><button type="button" class="btn sm ghost" data-deny="${esc(a.id)}"${s.busy ? " disabled" : ""}>Deny</button></div>
</li>`,
        )
        .join("")}</ul><p class="hint">After you approve, the agent may need to retry the request that was refused.</p>`,
    );
  }

  // SSH.
  parts.push(`<h3 class="ra-h">SSH</h3>`);
  const live = d.grants.filter((g) => g.state === "live");
  if (live.length) {
    parts.push(
      `<ul class="ra-list" id="run-access-live-grants">${live
        .map((g) => {
          const h = grantHistory(g, now);
          const confirming = s.revoking === g.id;
          return `<li class="ra-item" data-grant="${esc(g.id)}">
  <div class="ra-line"><span class="badge ${h.cls}">${esc(h.label)}</span><b class="mono">${esc(g.target)}</b><span class="meta">${esc(h.detail)}</span></div>
  <dl class="ra-facts">
    <dt>Where</dt><dd class="mono">${esc(where(g))}</dd>
    <dt>Command</dt><dd>${g.command ? `exactly <code class="ra-cmd">${esc(g.command)}</code>` : `<b>any command</b> (unrestricted)`}</dd>
    <dt>Sessions</dt><dd>${g.sessions} so far${g.open_sessions ? `, <b>${g.open_sessions} open</b>` : ""}</dd>
    <dt>Granted</dt><dd>by ${esc(g.granted_by)} ${esc(when(g.granted_at))}${g.reason ? ` · ${esc(g.reason)}` : ""}</dd>
  </dl>
  ${
    confirming
      ? `<div class="ra-confirm" role="group" aria-label="Confirm revocation"><p>Revoke this grant now? Its open sessions end at once, and the run's next <code>intelligence ssh ${esc(g.target)}</code> is refused.</p><div class="ra-actions"><button type="button" class="btn sm danger" data-revoke-confirm="${esc(g.id)}"${s.busy ? " disabled" : ""}>Revoke access</button><button type="button" class="btn sm ghost" data-revoke-cancel>Keep it</button></div></div>`
      : over
        ? ""
        : `<div class="ra-actions"><button type="button" class="btn sm" data-revoke="${esc(g.id)}"${s.busy ? " disabled" : ""}>Revoke</button></div>`
  }
</li>`;
        })
        .join("")}</ul>`,
    );
  } else {
    parts.push(`<p class="meta" id="run-access-no-live-grant">This run has no live SSH grant.</p>`);
  }
  if (!over) parts.push(grantFormHTML(s, d, now));

  // History.
  const pastGrants = d.grants.filter((g) => g.state !== "live");
  if (decided.length || pastGrants.length || d.sessions.length) {
    parts.push(`<details class="ra-history" id="run-access-history"${over ? " open" : ""}><summary><h3 class="ra-h">History</h3><span class="meta">${decided.length + pastGrants.length} decisions and grants, ${d.sessions.length} SSH sessions</span></summary>`);
    if (decided.length) {
      parts.push(
        `<ul class="ra-list ra-past">${decided
          .map((a) => {
            const h = approvalHistory(a);
            return `<li data-approval="${esc(a.id)}"><span class="badge ${h.cls}">${esc(h.label)}</span> <span class="badge">${esc(kindOf(a))}</span> <b class="mono">${esc(a.catalog_name)}</b> <span class="meta">${esc(a.scope === "per_use" ? "one use" : "this run")} · ${esc(h.detail)}</span></li>`;
          })
          .join("")}</ul>`,
      );
    }
    if (pastGrants.length) {
      parts.push(
        `<ul class="ra-list ra-past">${pastGrants
          .map((g) => {
            const h = grantHistory(g, now);
            return `<li data-grant="${esc(g.id)}"><span class="badge ${h.cls}">${esc(h.label)}</span> <span class="badge">SSH</span> <b class="mono">${esc(g.target)}</b> <span class="meta">${g.command ? "one exact command" : "any command"} · granted by ${esc(g.granted_by)} ${esc(when(g.granted_at))} · ${esc(h.detail)} · ${g.sessions} sessions</span></li>`;
          })
          .join("")}</ul>`,
      );
    }
    if (d.sessions.length) {
      parts.push(
        `<p class="meta" style="margin:.5rem 0 .2rem">SSH sessions (never their commands, input or output):</p><ul class="ra-list ra-past" id="run-access-sessions">${d.sessions
          .map(
            (x) =>
              `<li><span class="badge ${x.ended_at ? "" : "green"}">${x.ended_at ? "ended" : "open"}</span> <b class="mono">${esc(x.target)}</b> <span class="meta">started ${esc(when(x.started_at))} · ${x.command_match === "pinned" ? "the grant's command" : "an unpinned command"}, ${x.command_bytes} bytes${
                x.ended_at ? ` · ended ${esc(when(x.ended_at))}: ${esc(sessionEnd[x.end_reason] ?? x.end_reason)}${x.exit_status !== null ? `, exit ${x.exit_status}` : ""}` : ` · ends by ${esc(when(x.expires_at))}`
              }</span></li>`,
          )
          .join("")}</ul>`,
      );
    }
    parts.push(`</details>`);
  }
  parts.push(helpHTML());
  return parts.join("");
}

function grantFormHTML(s: AccessState, d: AccessData, now: Date): string {
  if (!d.targets.length) {
    return `<p class="hint" id="run-access-no-targets">No SSH target is set up for this account, so there is nothing to grant. An operator adds one first (README, SSH access (V2)).</p>`;
  }
  if (s.review) {
    const r = s.review;
    const until = new Date(now.getTime() + r.minutes * 60e3);
    const session = Math.round(r.target.max_session_seconds / 60);
    return `<div class="ra-review" id="run-access-review" role="group" aria-labelledby="run-access-review-h">
  <h4 id="run-access-review-h">Confirm this SSH grant</h4>
  <dl class="ra-facts">
    <dt>Who</dt><dd>this run, <b>${esc(s.title || s.run)}</b> <span class="meta mono">${esc(s.run.slice(0, 8))}</span>: its agents, through the gateway. No key enters its container.</dd>
    <dt>Where</dt><dd><b class="mono">${esc(r.target.name)}</b>, <span class="mono">${esc(where(r.target))}</span></dd>
    <dt>Duration</dt><dd>${esc(span(r.minutes))}, until about ${esc(clock(until))} (counted from when you grant); each session at most ${esc(span(session))}. It ends sooner if you revoke it or the run ends.</dd>
    <dt>Command</dt><dd>${r.mode === "exact" ? `exactly <code class="ra-cmd">${esc(r.command)}</code>, nothing else` : `<b class="ra-warn">any command</b> (unrestricted)`}</dd>
    ${r.reason ? `<dt>Reason</dt><dd>${esc(r.reason)}</dd>` : ""}
  </dl>
  ${r.mode === "any" ? `<p class="banner" id="run-access-any-warning"><b>Unrestricted.</b> Until it ends, this run's agents can run any command as <span class="mono">${esc(r.target.login)}</span> on ${esc(r.target.name)}, and what a command starts outside its session can outlast it.</p>` : ""}
  <div class="ra-actions"><button type="button" class="btn sm primary" id="run-access-grant"${s.busy ? " disabled" : ""}>Grant SSH access</button><button type="button" class="btn sm ghost" id="run-access-back"${s.busy ? " disabled" : ""}>Back</button></div>
</div>`;
  }
  const options = d.targets
    .map((t) => `<option value="${esc(t.id)}"${t.id === s.target ? " selected" : ""}>${esc(t.name)} (${esc(where(t))})</option>`)
    .join("");
  const durations = DURATIONS.map((m) => `<option value="${m}"${m === s.minutes ? " selected" : ""}>${esc(span(m))}</option>`).join("");
  return `<details class="ra-grant" id="run-access-grant-form"${s.target || s.command || s.mode === "any" ? " open" : ""}><summary>Grant SSH access to this run</summary>
  <p class="meta" style="margin:.4rem 0">Enabled targets: ${d.targets.map((t) => `<span class="mono">${esc(t.name)}</span>`).join(", ")}.</p>
  <div class="fields ra-fields">
    <div><label for="run-access-target">Target</label><select id="run-access-target"><option value="">Choose a target</option>${options}</select></div>
    <div><label for="run-access-minutes">For</label><select id="run-access-minutes">${durations}</select></div>
  </div>
  <fieldset class="ra-mode"><legend>Command</legend>
    <label class="check"><input type="radio" name="run-access-mode" value="exact" id="run-access-mode-exact"${s.mode === "exact" ? " checked" : ""}> One exact command (recommended)</label>
    ${s.mode === "exact" ? `<input type="text" id="run-access-command" class="mono" maxlength="${MAX_COMMAND}" autocomplete="off" spellcheck="false" placeholder="the exact command the agent asked for" value="${esc(s.command)}"><p class="hint">The agent can run this command and nothing else. Never put a secret in it: the agent passes values on stdin.</p>` : ""}
    <label class="check"><input type="radio" name="run-access-mode" value="any" id="run-access-mode-any"${s.mode === "any" ? " checked" : ""}> Any command (unrestricted)</label>
    ${s.mode === "any" ? `<div class="banner" id="run-access-any-choice"><p style="margin:0 0 .3rem"><b>Unrestricted access is a separate choice.</b> The run's agents could run any command on the target until the grant ends.</p><label class="check"><input type="checkbox" id="run-access-understood"${s.understood ? " checked" : ""}> I understand, and want to allow any command</label></div>` : ""}
  </fieldset>
  <div><label for="run-access-reason">Reason (optional, shown on the grant)</label><input type="text" id="run-access-reason" maxlength="500" autocomplete="off" value="${esc(s.reason)}"></div>
  <div class="ra-actions"><button type="button" class="btn sm primary" id="run-access-review-btn"${s.busy ? " disabled" : ""}>Review grant</button></div>
</details>`;
}

function helpHTML(): string {
  return `<details class="ra-help" id="run-access-help"><summary>How an agent asks for access</summary><div class="md">
  <p><b>PDW.</b> A V2 run asks for PDW as it starts, as its workflow says (by default read-only, or full access while PDW settings give it). Where your grant wants an approval for each run, it waits above; its agents use the <code>pdw</code> CLI as usual and retry after you approve. The token stays in the secret broker.</p>
  <p><b>Proxy secrets.</b> Its workflow declares them (<code>secrets</code>). An agent calls the API through <code>$INTELLIGENCE_SECRETS_URL/&lt;name&gt;/&lt;path&gt;</code> (a <code>/</code> in the name as <code>%2F</code>); the gateway adds the value, which never enters the container. An approval for each use waits above with the agent's reason.</p>
  <p><b>SSH.</b> An agent asks you with <code>intelligence workflow ask</code>, naming the target, the exact command and why. You grant it here; then it runs <code>intelligence ssh &lt;target&gt; -- &lt;command&gt; [args...]</code>. It never handles a key: the gateway signs a short-lived certificate for each session. A value the command needs goes on stdin, never in its arguments.</p>
</div></details>`;
}

/** Why an action failed, in words, never repeating command (the grant's, if any). */
export function failure(e: unknown, action: "decide" | "grant" | "revoke", command = ""): string {
  let msg: string;
  if (e instanceof APIError) {
    switch (e.status) {
      case 401:
        msg = "You are signed out. Sign in again, then refresh this page.";
        break;
      case 403:
        msg = "This change must come from your own signed-in browser session on this site.";
        break;
      case 404:
        msg =
          action === "decide"
            ? "That approval was already decided (perhaps in another tab), or is not yours. The panel now shows where it stands."
            : action === "revoke"
              ? "That grant had already ended or been revoked. The panel now shows where it stands."
              : "Nothing was granted: the target you reviewed was removed or replaced since, or the run is not this account's. Review the grant again.";
        break;
      case 409:
        msg = "The run has ended, so there is nothing left to decide.";
        break;
      case 400:
        msg = `Not changed: ${e.message}`;
        break;
      default:
        msg = `The change failed (${e.status}). The panel now shows what took effect.`;
    }
  } else {
    msg = "The change failed: the server could not be reached. The panel now shows what took effect.";
  }
  if (command) msg = msg.split(command).join("…");
  return msg;
}

const rowsOf = <T>(rows: unknown[][]): T[] =>
  rows
    .map((r) => r[0])
    .map((raw) => (typeof raw === "string" ? (JSON.parse(raw) as T) : (raw as T)))
    .filter((x): x is T => !!x && typeof x === "object");

/** Reads the run's access through /api/sql. */
export async function loadAccess(run: string): Promise<AccessData | null> {
  if (!UUID.test(run)) return null;
  const [runRows, approvals, targets, grants, sessions] = await Promise.all([
    querySQLRows(`SELECT status, runtime FROM workflow_runs WHERE id = '${run}'`),
    querySQLRows(
      `SELECT to_jsonb(a) FROM (SELECT id::text, catalog_name, catalog_engine, scope, why, cost_estimate, status, effective_status, actionable, requested_at, decided_at, decided_by, used_at, requested_access, requested_delivery, request_source, catalog_delivery, live_grants, grant_accesses, possible_deliveries FROM secret_approval_status WHERE run_id = '${run}' ORDER BY actionable DESC, requested_at DESC LIMIT 50) a`,
    ),
    querySQLRows(
      `SELECT to_jsonb(t) FROM (SELECT id::text, name, login, address, port, extract(epoch FROM max_session)::int AS max_session_seconds FROM ssh_targets WHERE disabled_at IS NULL ORDER BY name LIMIT 100) t`,
    ),
    querySQLRows(
      `SELECT to_jsonb(g) FROM (SELECT id::text, target, login, address, port, command, reason, granted_by, granted_at, expires_at, revoked_at, revoked_by, revoke_reason, state, sessions, open_sessions, last_session_at FROM ssh_grant_status WHERE run_id = '${run}' ORDER BY granted_at DESC LIMIT 50) g`,
    ),
    querySQLRows(
      `SELECT to_jsonb(s) FROM (SELECT s.id::text, t.name AS target, s.command_match, s.command_bytes, s.started_at, s.expires_at, s.ended_at, s.end_reason, s.exit_status FROM ssh_sessions s JOIN ssh_targets t ON t.id = s.target_id WHERE s.run_id = '${run}' ORDER BY s.started_at DESC LIMIT 50) s`,
    ),
  ]);
  const r = runRows[0];
  if (!r) return null;
  return {
    runStatus: String(r[0] ?? ""),
    v2: r[1] === "container",
    approvals: rowsOf<AccessApproval>(approvals),
    targets: rowsOf<SSHTargetRow>(targets),
    grants: rowsOf<SSHGrantRow>(grants),
    sessions: rowsOf<SSHSessionRow>(sessions),
  };
}

export interface AccessPanel {
  /** Reads the run's access again and redraws (after the run changes). */
  reload: () => Promise<void>;
  state: AccessState;
}

/** Mounts the panel in section (#run-access) and reads the run's access. */
export function mountAccess(section: HTMLElement, now: () => Date = () => new Date()): AccessPanel | null {
  const run = section.dataset.runAccess ?? "";
  const body = section.querySelector<HTMLElement>("#run-access-body");
  if (!UUID.test(run) || !body) return null;
  const s = newAccessState(run, section.dataset.runTitle ?? "");
  let version = 0;

  const draw = (): void => {
    // Keep the field being typed in, and where its caret is, across a redraw.
    const active = document.activeElement;
    const focusID = active instanceof HTMLElement && body.contains(active) ? active.id : "";
    const caret = active instanceof HTMLInputElement && active.type === "text" ? active.selectionStart : null;
    body.innerHTML = accessHTML(s, now());
    // Keep each section as the owner left it (open or closed): the markup's default applies only
    // to one they have not touched. A toggle event is queued, so the one a restore causes records
    // the same value.
    body.querySelectorAll<HTMLDetailsElement>("details[id]").forEach((d) => {
      const was = s.open[d.id];
      if (was !== undefined) d.open = was;
      d.addEventListener("toggle", () => (s.open[d.id] = d.open));
    });
    wire();
    if (focusID) {
      const el = document.getElementById(focusID);
      if (el instanceof HTMLElement) {
        el.focus();
        if (el instanceof HTMLInputElement && caret !== null) el.setSelectionRange(caret, caret);
      }
    }
  };

  const reload = async (): Promise<void> => {
    const mine = ++version;
    try {
      const data = await loadAccess(run);
      if (mine !== version) return;
      s.data = data;
      if (s.data && !s.data.targets.some((t) => t.id === s.target)) s.target = "";
      // A reviewed target that was removed (or replaced under its name) is no longer the one the
      // owner confirmed: the review is dropped, and they review again.
      const reviewed = s.review?.target.id;
      if (s.review && (!s.data || ended(s.data.runStatus) || !s.data.targets.some((t) => t.id === reviewed))) {
        if (s.data && !ended(s.data.runStatus)) s.error = "The target you reviewed was removed or replaced. Choose a target and review the grant again.";
        s.review = null;
      }
      if (s.revoking && !s.data?.grants.some((g) => g.id === s.revoking && g.state === "live")) s.revoking = "";
    } catch (e) {
      if (mine !== version) return;
      s.error = e instanceof APIError && e.status === 401 ? "You are signed out. Sign in again, then refresh this page." : "Could not read this run's access. Press Refresh to try again.";
    }
    s.loaded = true;
    draw();
  };

  const act = async (fn: () => Promise<unknown>, done: string, action: "decide" | "grant" | "revoke", command = ""): Promise<void> => {
    if (s.busy) return;
    s.busy = true;
    s.error = "";
    s.notice = "";
    draw();
    let ok = false;
    try {
      await fn();
      ok = true;
    } catch (e) {
      s.error = failure(e, action, command);
    }
    s.busy = false;
    if (ok) s.notice = done;
    await reload();
  };

  const wire = (): void => {
    const $ = <T extends HTMLElement>(id: string): T | null => body.querySelector<T>(`#${id}`);
    const refresh = $<HTMLButtonElement>("run-access-refresh");
    if (refresh) {
      refresh.onclick = () => {
        s.error = "";
        s.notice = "";
        void reload().then(() => {
          if (!s.error) {
            s.notice = `Refreshed at ${now().toLocaleTimeString()}.`;
            draw();
          }
        });
      };
    }
    body.querySelectorAll<HTMLButtonElement>("[data-approve],[data-deny]").forEach((b) => {
      b.onclick = () => {
        const approve = b.dataset.approve !== undefined;
        const id = (approve ? b.dataset.approve : b.dataset.deny) ?? "";
        const a = s.data?.approvals.find((x) => x.id === id);
        if (!UUID.test(id) || !a) return;
        const what = `${kindOf(a)} ${a.catalog_name}`;
        void act(
          () => fetchJSON("POST", `/api/secret-approvals/${id}/${approve ? "approve" : "deny"}`, {}),
          approve ? `Approved ${what} ${a.scope === "per_use" ? "for one use" : "for this run"}.` : `Denied ${what}.`,
          "decide",
        );
      };
    });
    const target = $<HTMLSelectElement>("run-access-target");
    if (target) target.onchange = () => (s.target = target.value);
    const minutes = $<HTMLSelectElement>("run-access-minutes");
    if (minutes) minutes.onchange = () => (s.minutes = Number(minutes.value) || DEFAULT_MINUTES);
    const command = $<HTMLInputElement>("run-access-command");
    if (command) command.oninput = () => (s.command = command.value);
    const reason = $<HTMLInputElement>("run-access-reason");
    if (reason) reason.oninput = () => (s.reason = reason.value);
    const understood = $<HTMLInputElement>("run-access-understood");
    if (understood) understood.onchange = () => (s.understood = understood.checked);
    body.querySelectorAll<HTMLInputElement>('input[name="run-access-mode"]').forEach((r) => {
      r.onchange = () => {
        s.mode = r.value === "any" ? "any" : "exact";
        s.understood = false;
        s.error = "";
        draw();
      };
    });
    const review = $<HTMLButtonElement>("run-access-review-btn");
    if (review) {
      review.onclick = () => {
        s.error = "";
        s.notice = "";
        const t = s.data?.targets.find((x) => x.id === s.target);
        const cmd = s.command.trim();
        if (!t) s.error = "Choose a target.";
        else if (!DURATIONS.includes(s.minutes)) s.error = "Choose how long the grant lasts.";
        else if (s.mode === "exact" && !cmd) s.error = "Enter the exact command, or choose Any command.";
        else if (s.mode === "exact" && new TextEncoder().encode(cmd).length > MAX_COMMAND) s.error = `The command is longer than ${MAX_COMMAND} bytes.`;
        else if (s.mode === "any" && !s.understood) s.error = "Tick I understand to allow any command, or choose One exact command.";
        else if (s.reason.length > 500) s.error = "The reason is longer than 500 characters.";
        if (s.error || !t) {
          draw();
          return;
        }
        s.review = { target: t, minutes: s.minutes, mode: s.mode, command: s.mode === "exact" ? cmd : "", reason: s.reason.trim() };
        draw();
      };
    }
    const back = $<HTMLButtonElement>("run-access-back");
    if (back) {
      back.onclick = () => {
        s.review = null;
        draw();
      };
    }
    const grant = $<HTMLButtonElement>("run-access-grant");
    if (grant) {
      grant.onclick = () => {
        const r = s.review;
        if (!r) return;
        // The end counts from this click, so the duration the owner confirmed is what it gets.
        const until = new Date(now().getTime() + r.minutes * 60e3);
        void act(
          async () => {
            await fetchJSON("POST", "/api/ssh-grants", { run_id: run, target: r.target.name, target_id: r.target.id, command: r.command, reason: r.reason, expires_at: until.toISOString() });
            s.review = null;
            s.command = "";
            s.reason = "";
            s.mode = "exact";
            s.understood = false;
          },
          `Granted ${r.target.name} to this run, ${r.mode === "exact" ? "for one exact command" : "for any command"}, until ${clock(until)}.`,
          "grant",
          r.command,
        );
      };
    }
    body.querySelectorAll<HTMLButtonElement>("[data-revoke]").forEach((b) => {
      b.onclick = () => {
        s.revoking = b.dataset.revoke ?? "";
        s.error = "";
        s.notice = "";
        draw();
      };
    });
    body.querySelectorAll<HTMLButtonElement>("[data-revoke-cancel]").forEach((b) => {
      b.onclick = () => {
        s.revoking = "";
        draw();
      };
    });
    body.querySelectorAll<HTMLButtonElement>("[data-revoke-confirm]").forEach((b) => {
      b.onclick = () => {
        const id = b.dataset.revokeConfirm ?? "";
        const g = s.data?.grants.find((x) => x.id === id);
        if (!UUID.test(id) || !g) return;
        void act(
          async () => {
            await fetchJSON("POST", `/api/ssh-grants/${id}/revoke`, {});
            s.revoking = "";
          },
          `Revoked the SSH grant to ${g.target}. Its open sessions are ending.`,
          "revoke",
        );
      };
    });
  };

  draw();
  void reload();
  return { reload, state: s };
}
