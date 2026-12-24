// The PDW access panel of a V2 workflow's editor (Trigger): what PDW access the workflow already
// has, read through /api/sql (workflow_pdw_access), and the owner's read-only grant until a time
// they choose, its renewal and its revocation (PUT and DELETE /api/workflows/{id}/pdw-access),
// with first-time setup when the account has no PDW catalog entry yet, and the approvals runs are
// waiting on (POST /api/secret-approvals/{id}/approve|deny).

import { fetchJSON, querySQLRows } from "../api/client";
import { esc } from "./format";

export interface BroaderPDWGrant {
  id: string;
  principal_kind: string;
  principal: string;
  access: string;
  approval: string | null;
  delivery: string | null;
  expires_at: string | null;
}

/** A workflow_pdw_access row. */
export interface PDWAccess {
  workflow_id: string;
  v2: boolean;
  declared_access: string;
  /** The fixed project's clone URL, or null when each run's repository is chosen per run. */
  fixed_repo: string | null;
  catalog_name: string;
  catalog_approval: string | null;
  catalog_delivery: string | null;
  grant_id: string | null;
  grant_access: string | null;
  grant_approval: string | null;
  grant_delivery: string | null;
  grant_expires_at: string | null;
  grant_granted_by: string | null;
  grant_granted_at: string | null;
  state: "not_v2" | "setup_needed" | "none" | "granted" | "expired";
  /** standing: standing read-only PDW for every V2 workflow (PDW settings). */
  covered_by: "workflow" | "account" | "repo" | "standing" | "none";
  broader_grants: BroaderPDWGrant[] | null;
  runs_get_pdw: boolean;
  /** Several grants of the fixed project's repository decide with different terms (see fallbackGrants). */
  coverage_ambiguous: boolean;
  /** null: the deciding grants differ (coverage_ambiguous). */
  effective_access: "read" | "write" | "none" | null;
  effective_approval: string | null;
  effective_delivery: string | null;
  pending_approvals: number;
  /** The V2 workflow names no PDW access, so its runs ask for read-only, the default (absent from an older server). */
  declared_by_default?: boolean;
  /** When its own grant was moved to standing read: it decides only for runs created before (absent from an older server). */
  grant_superseded_at?: string | null;
  /** The account has standing read-only PDW for V2 workflows on (absent from an older server). */
  standing_read?: boolean;
  /** Standing PDW is saved as full access; effective_access is write through it only while a secret broker enforces it. */
  standing_full?: boolean;
}

/** Standing PDW as it covers a workflow's new runs. */
const standingName = (a: PDWAccess): string => (a.standing_full ? "standing PDW" : "standing read-only PDW");

/** The link to PDW settings, where standing read-only PDW for every V2 workflow is chosen. */
export function standingLinkHTML(a: PDWAccess): string {
  const text = a.standing_read
    ? a.covered_by === "standing"
      ? `Standing ${a.standing_full ? "full PDW access" : "read-only PDW"} for every V2 workflow is saved as on and covers this workflow's new runs; PDW settings shows whether the secret broker enforces it yet.`
      : "Standing read-only PDW for every V2 workflow is saved as on; this workflow's runs follow the grant above instead."
    : "To let every V2 workflow, current and future, read PDW without approving each run, choose standing read-only access.";
  return `<p class="hint" id="pdw-standing-link">${esc(text)} <a href="/settings/pdw">PDW settings</a></p>`;
}

export interface PendingPDWApproval {
  id: string;
  runID: string;
  title: string;
  requestedAt: string;
}

interface PanelState {
  access: PDWAccess | null;
  pending: PendingPDWApproval[];
  notice: string;
  error: string;
  loaded: boolean;
  loading: boolean;
  root: HTMLElement | null;
  until: string;
  approval: string;
  setUp: boolean;
}

const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
const DAY = 24 * 3600 * 1000;
/** The furthest a grant may run (secretbroker.MaxWorkflowPDWGrant). */
export const MAX_DAYS = 90;

/** A Date as a datetime-local input's value, in the browser's own time zone. */
export function localInput(d: Date): string {
  const p = (n: number): string => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())}T${p(d.getHours())}:${p(d.getMinutes())}`;
}

const when = (iso: string | null | undefined): string => (iso ? new Date(iso).toLocaleString() : "");

/** How long from now until iso, roughly: "in 2 days", "in 5 hours", "3 days ago". */
export function relative(iso: string, now: Date): string {
  const ms = new Date(iso).getTime() - now.getTime();
  const abs = Math.abs(ms);
  const n = abs >= 2 * DAY ? `${Math.round(abs / DAY)} days` : abs >= 2 * 3600e3 ? `${Math.round(abs / 3600e3)} hours` : `${Math.max(1, Math.round(abs / 60e3))} minutes`;
  return ms >= 0 ? `in ${n}` : `${n} ago`;
}

const approvalText = (a: string | null | undefined): string =>
  a === "none" ? "no further approval" : a === "per_use" ? "approval for every use" : "PDW approved by you for each run";

/**
 * The broader grants that decide for the workflow's runs when it has no live grant of its own, as
 * the broker picks them: its fixed project's repository's, else the account's. With no fixed
 * project only the account's is certain (a repository grant reaches only runs in that repository).
 * A repository may have several, one per name (its URL, its last element, github.com/...): the
 * broker takes whichever it reads first, so all of them are returned, and none is promised.
 */
export function fallbackGrants(a: PDWAccess): BroaderPDWGrant[] {
  const broader = a.broader_grants || [];
  const repos = a.fixed_repo ? broader.filter((g) => g.principal_kind === "repo") : [];
  if (repos.length) return repos;
  return broader.filter((g) => g.principal_kind === "account_default");
}

const rank: Record<string, number> = { none: 0, per_run: 1, per_use: 2 };

/** What a run would get under g: its access and its approval, never below the catalog's. */
function terms(g: BroaderPDWGrant, a: PDWAccess): string {
  const cat = a.catalog_approval || "per_run";
  const approval = g.approval && (rank[g.approval] ?? 0) > (rank[cat] ?? 0) ? g.approval : cat;
  const access = g.access === "read" || a.declared_access === "read" ? "read-only" : "read and write";
  return `${access}, ${approval === "per_run" ? "PDW approved by you for each run" : approval === "none" ? "no further approval" : approvalText(approval)}${g.expires_at ? `, until ${when(g.expires_at)}` : ""}`;
}

/** Whether grants gs would give a run different terms. */
export function disagree(gs: BroaderPDWGrant[], a: PDWAccess): boolean {
  return new Set(gs.map((g) => terms(g, a).replace(/, until .*$/, ""))).size > 1;
}

function grantName(g: BroaderPDWGrant): string {
  return g.principal_kind === "account_default" ? "the account-wide grant" : `the grant of the repository ${g.principal}`;
}

/** The deciding grants by name, with their terms when they differ. */
function grantsName(gs: BroaderPDWGrant[], a: PDWAccess): string {
  if (gs.length === 1 && gs[0]) return grantName(gs[0]);
  if (!disagree(gs, a)) return `the ${gs.length} grants of this repository (${gs.map((g) => g.principal).join(", ")}), which agree`;
  return `one of the ${gs.length} grants of this repository, which differ: ${gs.map((g) => `${g.principal} (${terms(g, a)})`).join(" or ")}. The secret broker uses whichever it reads first, so which one applies is not fixed`;
}

const settle = "Revoke all but one of them, or give this workflow a grant of its own below, to make it certain.";

function broaderText(g: BroaderPDWGrant, fixed: boolean): string {
  const who =
    g.principal_kind === "account_default"
      ? "Every workflow of the account"
      : fixed
        ? `This workflow's repository (${g.principal})`
        : `Runs that work in the repository ${g.principal}`;
  const access = g.access === "read" ? "read-only" : "read and write";
  const ends = g.expires_at ? `until ${when(g.expires_at)}` : "no expiry";
  return `${who}: ${access}, ${ends}${g.approval ? `, ${approvalText(g.approval)}` : ""}`;
}

/** What happens when the workflow's own grant ends: its runs fall back to a broader grant, or lose PDW. */
export function afterText(a: PDWAccess): string {
  const fb = fallbackGrants(a);
  const own = a.state === "granted" ? "When its own grant ends or you revoke it" : "Without a grant of its own";
  if (fb.length > 1 && disagree(fb, a)) {
    return `${own}, its runs fall back to ${grantsName(fb, a)}. ${settle} None of these grants is changed here.`;
  }
  if (fb.length) {
    const one = fb[0] as BroaderPDWGrant;
    return `${own}, its runs fall back to ${grantsName(fb, a)} (${terms(one, a)}), which this page never changes: they keep PDW through it.`;
  }
  if (!a.fixed_repo && (a.broader_grants || []).some((g) => g.principal_kind === "repo")) {
    return `${own}, only runs that work in a repository granted above keep PDW; the rest ${a.standing_read ? `follow ${standingName(a)} (PDW settings)` : "get none"}.`;
  }
  if (a.standing_read) {
    return `${own}, its new runs follow ${standingName(a)} for every V2 workflow (PDW settings): ${a.standing_full && (a.declared_by_default || a.declared_access !== "read") ? "full access where the secret broker enforces it" : "read-only"}, no further approval.`;
  }
  return a.state === "granted"
    ? "It covers runs that asked for PDW as they started. When it ends or you revoke it, no other grant covers them: their next PDW request is refused."
    : "No other grant covers its runs.";
}

/** The panel's markup for state s at now. */
export function pdwAccessHTML(s: PanelState, now: Date): string {
  const a = s.access;
  const head = `<h3 style="margin:0 0 .35rem;font-size:.95rem">PDW access</h3>`;
  const wrap = (body: string): string =>
    `<div style="margin-top:1rem;padding-top:.8rem;border-top:1px solid var(--line)" id="pdw-access-section">${head}${body}${
      s.error ? `<p class="banner" role="alert" id="pdw-access-error">${esc(s.error)}</p>` : ""
    }${s.notice ? `<p class="meta" role="status" id="pdw-access-status">${esc(s.notice)}</p>` : ""}</div>`;
  if (!s.loaded) return wrap(`<p class="meta">Loading what PDW access this workflow has…</p>`);
  if (!a || !a.v2) return wrap(`<p class="hint">Save this workflow as a V2 workflow to give its runs PDW through the proxy.</p>`);

  const parts: string[] = [];
  // What it has now.
  if (a.state === "setup_needed") {
    parts.push(`<p class="banner note" id="pdw-setup-needed"><b>PDW is not set up for this account yet.</b> Granting access below sets it up first: it adds PDW to the account's secret catalog (sensitivity high, delivered only through the gateway's /pdw/ proxy). <b>Account policy:</b> the choice under Before each run becomes the account's PDW approval policy, for every workflow granted PDW from now on, and later grants can only make it stricter. <b>This workflow only:</b> read-only access and the end date. Nothing else changes.</p>`);
  } else if (a.state === "granted" && a.grant_superseded_at) {
    parts.push(`<p id="pdw-grant-now"><span class="badge">moved to standing read</span> Its own read-only grant was moved to standing read ${esc(when(a.grant_superseded_at))}: it decides only for runs that started before. Revoking standing read in PDW settings restores it.</p>`);
  } else if (a.state === "granted" && a.grant_expires_at) {
    parts.push(`<p id="pdw-grant-now"><span class="status st-done">${a.grant_access === "read" ? "read-only" : "read and write"}</span> until <b>${esc(when(a.grant_expires_at))}</b> (${esc(relative(a.grant_expires_at, now))})${a.grant_granted_by ? `, granted by ${esc(a.grant_granted_by)}` : ""}${a.grant_granted_at ? ` on ${esc(when(a.grant_granted_at))}` : ""}.</p>`);
  } else if (a.state === "granted") {
    parts.push(`<p id="pdw-grant-now"><span class="status st-done">${a.grant_access === "read" ? "read-only" : "read and write"}</span> with no expiry${a.grant_granted_by ? `, granted by ${esc(a.grant_granted_by)}` : ""}.</p>`);
  } else if (a.state === "expired") {
    parts.push(`<p id="pdw-grant-now"><span class="badge">expired</span> Its read-only grant ended ${esc(when(a.grant_expires_at))} (${esc(relative(a.grant_expires_at || "", now))}). Renew it below.</p>`);
  } else {
    parts.push(`<p id="pdw-grant-now" class="meta">This workflow has no PDW grant of its own.</p>`);
  }
  const broader = a.broader_grants || [];
  if (broader.length) {
    parts.push(`<div class="meta" id="pdw-broader"><p style="margin:.3rem 0">Broader grants that also reach it (granting or revoking here never changes them${a.covered_by === "workflow" ? "; while this workflow's own grant lasts, it decides for its runs" : ""}):</p><ul style="margin:.2rem 0 .4rem 1.1rem;padding:0">${broader
      .map((g) => `<li>${esc(broaderText(g, !!a.fixed_repo))}</li>`)
      .join("")}</ul></div>`);
  }

  // What its runs get, and what each waits on.
  const scope =
    a.effective_access === "read"
      ? "read-only PDW: PDW's read tools (sql, search, context and the like) through the gateway's /pdw/ proxy; writes, proposals and notifications are refused"
      : a.effective_access === "write"
        ? "read and write PDW through the gateway's /pdw/ proxy (PDW's own review still decides every change)"
        : "";
  const fallback = fallbackGrants(a);
  const through =
    a.covered_by === "workflow"
      ? "this workflow's own grant"
      : a.covered_by === "standing"
        ? `${standingName(a)} for every V2 workflow (PDW settings)`
        : fallback.length
          ? grantsName(fallback, a)
          : "a broader grant";
  const delivery =
    a.effective_delivery === "proxy"
      ? `Delivery: proxy, only through the gateway's /pdw/ route (${a.covered_by === "workflow" && a.grant_delivery ? "pinned on the grant" : "the account's PDW policy"}).`
      : a.effective_delivery
        ? `Delivery: ${a.effective_delivery}.`
        : "";
  const before =
    a.effective_approval === "per_run"
      ? "the run starts, but its PDW requests are refused until you approve PDW for it here; its agent may need to retry them after"
      : a.effective_approval === "none"
        ? "no further approval; it gets PDW as it starts"
        : a.effective_approval
          ? esc(approvalText(a.effective_approval))
          : "depends on which of the grants above applies";
  const runs = a.coverage_ambiguous
    ? `<p class="banner note" id="pdw-runs"><b>Coverage is ambiguous.</b> Runs get PDW through ${esc(through)}. ${scope ? `Either way: ${esc(scope)}. ` : ""}${esc(delivery)} <b>Before each run:</b> ${before}. ${esc(settle)}</p>`
    : a.runs_get_pdw
    ? `<p id="pdw-runs"><b>Runs get</b> ${esc(scope)}, through ${esc(through)}. Each run has its own short-lived PDW token, kept in the secret broker; none enters its container. ${esc(delivery)} <b>Before each run:</b> ${before}.</p>`
    : a.covered_by === "repo"
      ? `<p id="pdw-runs">Runs get PDW only when they work in a repository granted above.</p>`
      : `<p id="pdw-runs"><b>Runs get no PDW</b>${a.state === "expired" ? " since the grant expired" : ""}.</p>`;
  parts.push(runs);
  if (a.declared_access !== "read" && a.declared_access !== "write") {
    parts.push(`<p class="banner note" id="pdw-undeclared">This workflow opts out of PDW (No PDW under Runs ask for PDW above), so its runs ask for none and no grant gives them any. To give them PDW wherever a grant allows it, choose <b>Default (as PDW settings say)</b> there and save.</p>`);
  } else if (a.standing_full && a.declared_access === "read" && !a.declared_by_default) {
    parts.push(`<p class="hint" id="pdw-own-read">This workflow says read-only itself, so standing full access does not change it. To let its new runs follow PDW settings, choose <b>Default (as PDW settings say)</b> under Runs ask for PDW above and save.</p>`);
  } else if (a.declared_by_default && a.effective_access === "write") {
    parts.push(`<p class="hint" id="pdw-default">It names no PDW access, so its new runs get the full access PDW settings gives. To keep them read-only, choose <b>Read-only</b> under Runs ask for PDW above and save.</p>`);
  } else if (a.declared_by_default) {
    parts.push(`<p class="hint" id="pdw-default">Its runs ask for read-only PDW by default, as every V2 workflow's do, and their agents read the start-here skill through it at startup; they get it only where a grant here allows it. To opt out, choose <b>No PDW</b> under Runs ask for PDW above and save.</p>`);
  } else if (a.declared_access === "write" && a.effective_access === "read") {
    parts.push(`<p class="hint">The workflow asks for read and write; the grant keeps it read-only.</p>`);
  }
  parts.push(`<p class="hint" id="pdw-after">${esc(afterText(a))}</p>`);
  parts.push(standingLinkHTML(a));

  // Approvals runs are waiting on. A run that starts while the page is open shows after Refresh.
  const refreshRow = `<div style="display:flex;gap:.4rem;align-items:center;flex-wrap:wrap;margin:.4rem 0 .2rem"><b>PDW waiting for your approval</b><span class="grow"></span><button type="button" class="btn sm ghost" id="pdw-refresh">Refresh</button></div>`;
  const refreshHint = `<p class="hint" id="pdw-refresh-hint">This list does not update by itself: press Refresh to see runs that asked since the page loaded.</p>`;
  if (!s.pending.length && (a.effective_approval === "per_run" || a.effective_approval === null || a.pending_approvals > 0)) {
    parts.push(`<div id="pdw-pending">${refreshRow}<p class="meta" style="margin:.2rem 0">No run is waiting.</p>${refreshHint}</div>`);
  }
  if (s.pending.length) {
    parts.push(`<div id="pdw-pending">${refreshRow}<p class="hint" style="margin:.2rem 0">These runs are already running; their PDW requests are refused until you approve. After you approve, an agent may need to retry its PDW request.</p><ul style="list-style:none;margin:0;padding:0">${s.pending
      .map(
        (p) => `<li style="display:flex;gap:.4rem;align-items:center;flex-wrap:wrap;padding:.3rem 0;border-top:1px solid var(--line)"><a href="/workflow-runs/${esc(p.runID)}">${esc(p.title || p.runID)}</a><span class="meta">asked ${esc(when(p.requestedAt))}</span><span class="grow"></span><button type="button" class="btn sm primary" data-pdw-approve="${esc(p.id)}">Approve PDW for this run</button><button type="button" class="btn sm ghost" data-pdw-deny="${esc(p.id)}">Deny</button></li>`,
      )
      .join("")}</ul>${refreshHint}</div>`);
  }

  // The owner's decision.
  const catalogStrict = a.catalog_approval === "per_run" && a.state !== "setup_needed";
  const verb = a.state === "granted" ? "Renew until" : a.state === "expired" ? "Renew" : a.state === "setup_needed" ? "Set up PDW and grant read-only" : "Grant read-only";
  const max = localInput(new Date(now.getTime() + MAX_DAYS * DAY));
  const min = localInput(new Date(now.getTime() + 5 * 60e3));
  const blocked = a.state === "granted" && (a.grant_access !== "read" || !a.grant_expires_at);
  parts.push(
    blocked
      ? `<p class="hint" id="pdw-broader-own">This workflow's own grant already allows more than read-only until a date. Revoke it first to replace it with a read-only grant.</p>`
      : `<div class="fields" id="pdw-grant-form" style="margin-top:.5rem">
    <div><label for="pdw-until">Read-only until</label><input type="datetime-local" id="pdw-until" value="${esc(s.until)}" min="${esc(min)}" max="${esc(max)}"></div>
    <div><label for="pdw-approval">Before each run${a.state === "setup_needed" ? " (becomes the account's PDW policy)" : ""}</label><select id="pdw-approval">
      <option value="per_run"${s.approval === "per_run" ? " selected" : ""}>Ask me to approve PDW for each run</option>
      <option value="none"${s.approval === "none" ? " selected" : ""}${catalogStrict ? " disabled" : ""}>No further approval</option>
    </select></div></div>
    ${catalogStrict ? `<p class="hint">The account's PDW policy asks for approval of each run; a grant never lowers it. Approval does not hold a run back: it starts, and only its PDW requests are refused until you approve.</p>` : `<p class="hint">A stricter approval already set on a grant this replaces, or on a broader grant, still applies.</p>`}
    ${a.state === "setup_needed" ? `<label class="check" style="margin-top:.4rem"><input type="checkbox" id="pdw-setup"${s.setUp ? " checked" : ""}> Set up PDW for this account (first time)</label>` : ""}
    <p class="hint">Up to ${MAX_DAYS} days; renew it after. Nothing is issued now: each run gets its token when it first reaches PDW.</p>`,
  );
  const buttons = [
    blocked ? "" : `<button type="button" class="btn sm primary" id="pdw-grant">${esc(verb)}</button>`,
    a.grant_id ? `<button type="button" class="btn sm ghost" id="pdw-revoke">Revoke</button>` : "",
  ].join("");
  parts.push(`<div style="display:flex;gap:.4rem;margin-top:.5rem">${buttons}</div>`);
  return wrap(parts.join(""));
}

const states = new Map<string, PanelState>();

function stateOf(workflowID: string, now: Date): PanelState {
  let s = states.get(workflowID);
  if (!s) {
    s = { access: null, pending: [], notice: "", error: "", loaded: false, loading: false, root: null, until: localInput(new Date(now.getTime() + 7 * DAY)), approval: "per_run", setUp: false };
    states.set(workflowID, s);
  }
  return s;
}

/** Makes the next mount read the workflow's PDW access again (after the workflow is saved). */
export function rereadPDWAccess(workflowID: string): void {
  const s = states.get(workflowID);
  if (s) s.loaded = false;
}

/** Reads the workflow's PDW access and the PDW approvals its runs wait on, through /api/sql. */
export async function loadPDWAccess(workflowID: string): Promise<{ access: PDWAccess | null; pending: PendingPDWApproval[] }> {
  if (!UUID.test(workflowID)) return { access: null, pending: [] };
  const [rows, pending] = await Promise.all([
    querySQLRows(`SELECT to_jsonb(a) FROM workflow_pdw_access a WHERE workflow_id = '${workflowID}'`),
    querySQLRows(
      // Only approvals the owner can still decide: a run that has ended waits on nothing (run_ended).
      `SELECT id::text, run_id::text, run_title, requested_at FROM secret_approval_status WHERE workflow_id = '${workflowID}' AND catalog_engine = 'pdw' AND actionable ORDER BY requested_at DESC LIMIT 20`,
    ),
  ]);
  const raw = rows[0]?.[0];
  const access = raw && typeof raw === "object" ? (raw as PDWAccess) : typeof raw === "string" ? (JSON.parse(raw) as PDWAccess) : null;
  return {
    access,
    pending: pending.map((r) => ({ id: String(r[0]), runID: String(r[1]), title: String(r[2] ?? ""), requestedAt: String(r[3] ?? "") })),
  };
}

/**
 * Shows the workflow's PDW access in root and wires its buttons. The editor calls it each time it
 * renders its inspector: what was read stays, and it reads once per page (and after each change).
 */
export function mountPDWAccess(root: HTMLElement | null, workflowID: string, now: () => Date = () => new Date()): void {
  if (!root) return;
  const s = stateOf(workflowID, now());
  s.root = root;
  const draw = (): void => {
    const el = s.root;
    if (!el) return;
    el.innerHTML = pdwAccessHTML(s, now());
    wire(el);
  };
  const refresh = async (): Promise<void> => {
    s.loading = true;
    try {
      const got = await loadPDWAccess(workflowID);
      s.access = got.access;
      s.pending = got.pending;
      if (s.access?.grant_approval === "per_run" || s.access?.catalog_approval === "per_run") s.approval = "per_run";
      else if (s.access?.catalog_approval === "none" && !s.access.grant_approval) s.approval = "none";
    } catch (e) {
      s.error = e instanceof Error ? e.message : String(e);
    }
    s.loading = false;
    s.loaded = true;
    draw();
  };
  // done is the notice after a change, worded from the access as it then is.
  const act = async (fn: () => Promise<unknown>, done: string | (() => string)): Promise<void> => {
    s.error = "";
    s.notice = "";
    let ok = false;
    try {
      await fn();
      ok = true;
    } catch (e) {
      s.error = e instanceof Error ? e.message : String(e);
    }
    s.loaded = false;
    await refresh();
    if (ok) {
      s.notice = typeof done === "string" ? done : done();
      draw();
    }
  };
  const wire = (root: HTMLElement): void => {
    const until = root.querySelector<HTMLInputElement>("#pdw-until");
    if (until) until.onchange = () => (s.until = until.value);
    const approval = root.querySelector<HTMLSelectElement>("#pdw-approval");
    if (approval) approval.onchange = () => (s.approval = approval.value);
    const setUp = root.querySelector<HTMLInputElement>("#pdw-setup");
    if (setUp) setUp.onchange = () => (s.setUp = setUp.checked);
    const grant = root.querySelector<HTMLButtonElement>("#pdw-grant");
    if (grant) {
      grant.onclick = () => {
        const at = new Date(s.until);
        if (!s.until || Number.isNaN(at.getTime())) {
          s.error = "Choose when the grant ends.";
          draw();
          return;
        }
        if (s.access?.state === "setup_needed" && !s.setUp) {
          s.error = "Tick Set up PDW for this account to set it up first.";
          draw();
          return;
        }
        grant.disabled = true;
        const renew = s.access?.state === "granted" || s.access?.state === "expired";
        void act(
          () =>
            fetchJSON("PUT", `/api/workflows/${workflowID}/pdw-access`, {
              expires_at: at.toISOString(),
              approval: s.approval,
              set_up: s.access?.state === "setup_needed" && s.setUp,
            }),
          `${renew ? "Renewed" : "Granted"}: read-only PDW until ${at.toLocaleString()}.`,
        );
      };
    }
    const reload = root.querySelector<HTMLButtonElement>("#pdw-refresh");
    if (reload) {
      reload.onclick = () => {
        reload.disabled = true;
        s.error = "";
        s.notice = "";
        void refresh().then(() => {
          s.notice = `Refreshed at ${now().toLocaleTimeString()}.`;
          draw();
        });
      };
    }
    const revoke = root.querySelector<HTMLButtonElement>("#pdw-revoke");
    if (revoke) {
      revoke.onclick = () => {
        const fb = s.access ? fallbackGrants(s.access) : [];
        if (!confirm(`Revoke this workflow's PDW grant? ${s.access && fb.length ? `Its runs fall back to ${grantsName(fb, s.access)}. Those grants stay as they are.` : "Its runs' next PDW request is refused. Broader grants stay as they are."}`)) return;
        revoke.disabled = true;
        void act(() => fetchJSON("DELETE", `/api/workflows/${workflowID}/pdw-access`), () => {
          const a = s.access;
          const fb = a?.runs_get_pdw ? fallbackGrants(a) : [];
          return a && fb.length
            ? `Revoked this workflow's own PDW grant. Its runs still get PDW through ${grantsName(fb, a)}.${a.coverage_ambiguous ? ` ${settle}` : " It stays as it is."}`
            : "Revoked this workflow's own PDW grant. No other grant covers its runs: their next PDW request is refused.";
        });
      };
    }
    root.querySelectorAll<HTMLButtonElement>("[data-pdw-approve],[data-pdw-deny]").forEach((b) => {
      b.onclick = () => {
        const approve = b.dataset.pdwApprove !== undefined;
        const id = approve ? b.dataset.pdwApprove : b.dataset.pdwDeny;
        if (!id || !UUID.test(id)) return;
        b.disabled = true;
        void act(() => fetchJSON("POST", `/api/secret-approvals/${id}/${approve ? "approve" : "deny"}`, {}), approve ? "Approved PDW for that run." : "Denied PDW for that run.");
      };
    });
  };
  draw();
  if (!s.loaded && !s.loading) void refresh();
}
