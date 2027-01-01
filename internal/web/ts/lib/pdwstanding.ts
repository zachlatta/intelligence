// PDW settings' standing read-only access for V2 workflows: its status, the grants that keep
// deciding (exceptions) with the owner's choice of which read-only workflow grants to move to it,
// a deliberate confirmation, and its revocation. It reads pdw_standing_read and
// audit through /api/sql and writes with POST and DELETE /api/pdw/standing-read,
// naming the review it decided on (review_token) so a change since is refused as stale. While it is
// on, the owner may raise it to full access, or return it to read-only, the same way (access
// "full"; pdw_standing_full).

import { fetchJSON, querySQLRows } from "../api/client";
import { esc } from "./format";

export interface StandingException {
  id: string;
  principal_kind: "workflow" | "repo";
  principal: string;
  workflow_name: string | null;
  access: string;
  approval: string | null;
  effective_approval: string;
  delivery: string | null;
  expires_at: string | null;
  granted_by: string;
  granted_at: string | null;
  selectable: boolean;
  reason: string;
}

export interface SupersededGrant {
  id: string;
  principal: string;
  workflow_name: string | null;
  access: string;
  approval: string | null;
  expires_at: string | null;
  superseded_at: string | null;
  superseded_by: string;
}

/** A pdw_standing_read row. */
export interface StandingPDWRead {
  account_id: number;
  catalog_id: string;
  catalog_name: string;
  catalog_approval: string;
  state: "on" | "off";
  grant_id: string | null;
  granted_by: string | null;
  granted_at: string | null;
  blocked_reason: "" | "account_grant" | "catalog_per_use";
  account_grants: { id: string; access: string; approval: string | null; expires_at: string | null; granted_by: string }[];
  exceptions: StandingException[];
  superseded: SupersededGrant[];
  review_token: string;
  issuer_sealed: boolean;
  /** When the current issuer was sealed: the reach fields count only its children. */
  issuer_sealed_at?: string | null;
  last_child_minted_at: string | null;
  children_since_issuer?: number;
  /** Workflows the current issuer minted a child for without asserting them. */
  unasserted_workflows?: string[];
  broker_version?: string | null;
  broker_seen_at?: string | null;
  /** A broker that enforces standing read reported in within the last 5 minutes. */
  broker_enforces_standing?: boolean;
  repo_write_grants?: number;
  // pdw_standing_full: full access over standing read.
  full_state: "on" | "off";
  full_access_at: string | null;
  full_access_by: string | null;
  /** A broker that enforces full access reported in within the last 5 minutes. */
  broker_enforces_full: boolean;
  full_review_token: string;
  /** V2 workflows that name read themselves, so keep it. */
  read_workflows: string[];
}

export interface PolicyEvent {
  at: string;
  actor: string;
  /** audit.action without its "grant.". */
  action: string;
  scope: string;
}

export interface StandingState {
  row: StandingPDWRead | null;
  /** Grants the owner selected to move, by id. */
  selected: Set<string>;
  confirmed: boolean;
  fullConfirmed: boolean;
  events: PolicyEvent[];
}

const when = (iso: string | null | undefined): string => (iso ? new Date(iso).toLocaleString() : "");

const approvalText = (a: string | null | undefined): string =>
  a === "none" ? "no further approval" : a === "per_use" ? "approval of every use" : "your approval of each run";

function who(e: { principal_kind?: string; principal: string; workflow_name: string | null }): string {
  if (e.principal_kind === "repo") return `Runs in the repository ${e.principal}`;
  return e.workflow_name ? `Workflow ${e.workflow_name}` : `Workflow ${e.principal}`;
}

function terms(e: StandingException): string {
  const access = e.access === "read" ? "read-only" : "read and write";
  return `${access}, ${approvalText(e.effective_approval)}${e.expires_at ? `, until ${when(e.expires_at)}` : ", no expiry"}`;
}

const actionText: Record<string, string> = {
  standing_read_enabled: "Turned standing read-only PDW on",
  standing_read_revoked: "Revoked standing read-only PDW",
  superseded: "Moved a workflow grant to standing read",
  restored: "Restored a workflow grant",
  standing_full_enabled: "Allowed full PDW access",
  standing_full_revoked: "Returned standing PDW to read-only",
};

/** The audit list's markup. */
export function auditHTML(events: PolicyEvent[]): string {
  if (!events.length) return `<p class="meta" id="pdw-audit-empty">No changes yet.</p>`;
  return `<ul class="pdw-list" id="pdw-audit-list">${events
    .map((e) => `<li><b>${esc(actionText[e.action] || e.action)}</b><span class="meta">${esc(when(e.at))} by ${esc(e.actor)}</span><span class="pdw-why">${esc(e.scope)}</span></li>`)
    .join("")}</ul>`;
}

/**
 * What is saved, what the running secret broker enforces and how far the current issuer reaches,
 * each said apart: a saved choice is not enforced until a broker that knows it reports in, and an
 * issuer's reach is known only from the children it has minted.
 */
export function statusHTML(r: StandingPDWRead): string {
  const saved = r.state !== "on" ? "off" : r.blocked_reason ? "on (saved), but not in effect: see below" : "on (saved)";
  let broker: string;
  if (r.broker_enforces_standing) {
    broker = `enforced: a secret broker that knows standing read (${esc(r.broker_version || "unknown version")}) reported in ${esc(when(r.broker_seen_at))}. A broker of an older release that still serves runs does not report, and keeps asking for approval of each run.`;
  } else if (r.broker_seen_at) {
    broker = `not confirmed: the secret broker last reported in ${esc(when(r.broker_seen_at))}${r.broker_version ? ` (${esc(r.broker_version)})` : ""} without enforcing it now. Until one does, runs keep asking for approval of each run, as before.`;
  } else {
    broker = "not confirmed: no secret broker has reported that it enforces standing read. An older broker ignores it, so runs keep asking for approval of each run, as before.";
  }
  let issuer: string;
  if (!r.issuer_sealed) {
    issuer = "none: the secret broker holds no PDW issuer for this account, so no run can get a PDW token even where access is allowed.";
  } else {
    const n = r.children_since_issuer ?? 0;
    issuer = `sealed ${esc(when(r.issuer_sealed_at))}. Since then it minted ${n} run token${n === 1 ? "" : "s"}${r.last_child_minted_at ? `, the last ${esc(when(r.last_child_minted_at))}` : ""}. Whether it can mint for a given workflow is known only when one of its runs asks: PDW decides which workflows the issuer may act for.`;
    const un = r.unasserted_workflows || [];
    issuer += " Where PDW declines to let it assert a workflow, the run still gets an ordinary agent token, with the run's own access, so this is not a limit on which workflows reach PDW.";
    if (un.length) issuer += ` It minted without asserting ${un.map((w) => esc(w)).join(", ")}: those runs reach PDW as plain agent tokens.`;
  }
  return `<dl class="pdw-facts" id="pdw-standing-status-grid" style="margin:.2rem 0 .5rem"><dt><b>Saved policy</b></dt><dd id="pdw-saved">${saved}</dd><dt><b>Secret broker</b></dt><dd id="pdw-broker">${broker}</dd><dt><b>PDW issuer</b></dt><dd id="pdw-issuer">${issuer}</dd></dl>`;
}

const approvalRank: Record<string, number> = { none: 0, per_run: 1, per_use: 2 };

/**
 * Standing read saved as on but not in effect: an account-wide grant decides for every run (it
 * ranks above standing read), or the account's PDW policy asks for approval of every use (never
 * lowered). Says what runs get instead.
 */
export function overrideHTML(r: StandingPDWRead): string {
  const head = `<p id="pdw-standing-status"><span class="badge">on, not in effect</span> Standing read is saved (turned on by ${esc(r.granted_by || "")} ${esc(when(r.granted_at))}), but runs do not get it now.`;
  if (r.blocked_reason === "account_grant") {
    const grants = r.account_grants || [];
    const items = grants
      .map((g) => {
        const approval = g.approval && (approvalRank[g.approval] ?? 0) > (approvalRank[r.catalog_approval] ?? 0) ? g.approval : r.catalog_approval;
        return `<li data-account-grant="${esc(g.id)}">Every run of the account: ${g.access === "read" ? "read-only" : "read and write (no access limit set on the grant; a workflow that asks for read still gets read)"}, ${esc(approvalText(approval))}, ${g.expires_at ? `until ${esc(when(g.expires_at))}` : "no expiry"}, granted by ${esc(g.granted_by)}</li>`;
      })
      .join("");
    return `${head} An account-wide PDW grant decides for every run instead, and it ranks above standing read:</p><ul class="pdw-list" id="pdw-standing-override">${items}</ul><p class="hint">Standing read takes effect again for new runs once that grant ends or is revoked (it is not changed here).</p>`;
  }
  return `${head} The account's PDW policy asks for approval of every use, which standing read never lowers, and one PDW token cannot be approved per use: runs get no PDW through it.</p><p class="hint" id="pdw-standing-override">Standing read takes effect again once the account's PDW policy asks for approval per run or none.</p>`;
}

/**
 * Full access over standing read, once that is on and in effect: what it gives, to whom, and whether
 * a secret broker enforces it, for the owner to review and confirm; then its return to read-only,
 * which stays while standing read is not in effect, since full access applies again when it is.
 */
export function fullHTML(s: StandingState): string {
  const r = s.row;
  if (!r || r.state !== "on") return "";
  const back = `<button type="button" class="btn sm" id="pdw-full-revoke">Return to read-only</button></div>`;
  if (r.blocked_reason) {
    if (r.full_state !== "on") return "";
    const decides = r.blocked_reason === "account_grant" ? "the account-wide grant above decides for every run" : "the account's PDW policy asks for approval of every use";
    return `<div id="pdw-full"><p id="pdw-full-status"><span class="badge">full access on, not in effect</span> Full access is saved (turned on by ${esc(r.full_access_by || "")} ${esc(when(r.full_access_at))}), but no run gets it while ${decides}. It applies again, to V2 runs that started since then, once standing read is in effect again.</p>
    ${back}`;
  }
  const broker = r.broker_enforces_full
    ? "The secret broker enforces it."
    : "<b>Not confirmed:</b> no secret broker that enforces full access has reported in the last 5 minutes. Until one does, runs get read-only.";
  const keep = r.read_workflows.length ? ` These workflows say read-only themselves and keep it: ${r.read_workflows.map((w) => esc(w)).join(", ")}.` : "";
  if (r.full_state === "on") {
    return `<div id="pdw-full"><p id="pdw-full-status"><span class="status st-done">full access saved</span> V2 runs that started since ${esc(when(r.full_access_at))} have the same PDW tools as V1 runs, unless a grant above decides for them or their workflow says read-only. Turned on by ${esc(r.full_access_by || "")}. <span id="pdw-full-broker">${broker}</span>${keep}</p>
    ${back}`;
  }
  const moved = r.superseded.length ? ` So do the workflows whose own read-only grants you moved to standing read: ${r.superseded.map((g) => esc(g.workflow_name || g.principal)).join(", ")}.` : "";
  return `<div id="pdw-full"><p id="pdw-full-status" style="margin:.8rem 0 .3rem"><b>Full access, the same as V1 runs</b> <span class="badge">off</span></p>
    <div id="pdw-full-review" class="banner note"><b>You are about to allow</b> full PDW access for V2 runs that start from now on: every PDW tool and every connected tool, writes and proposals included. PDW's own review and approval rules decide each mutation, as they do for V1 runs; a connected tool that writes without PDW's review acts at once.
    <p style="margin:.4rem 0 0">Workflows whose Runs ask for PDW is Default or Read and write get it.${moved}${keep} Grants above keep deciding for their runs, and runs already started stay read-only. No run can approve a mutation, manage tokens or use another run's access. <span id="pdw-full-broker">${broker}</span></p></div>
    <label class="check" style="margin-top:.5rem"><input type="checkbox" id="pdw-full-confirm"${s.fullConfirmed ? " checked" : ""}> I understand that new V2 runs can use every PDW tool, writes included, without asking me first.</label>
    <div style="margin-top:.5rem"><button type="button" class="btn sm primary" id="pdw-full-enable"${s.fullConfirmed ? "" : " disabled"}>Allow full PDW access</button></div></div>`;
}

/** The standing read section's markup for state s. */
export function standingHTML(s: StandingState): string {
  const r = s.row;
  if (!r) {
    return `<p class="banner note" id="pdw-standing-setup">PDW is not set up for this account yet. Give a V2 workflow PDW access from its page (Trigger, PDW access) first; that adds PDW to the account's secret catalog.</p>`;
  }
  const parts: string[] = [];
  parts.push(statusHTML(r));

  if (r.state === "on" && r.blocked_reason) {
    parts.push(overrideHTML(r));
  } else if (r.state === "on") {
    parts.push(`<p id="pdw-standing-status"><span class="status st-done">on</span> Saved: every V2 workflow's runs that started since ${esc(when(r.granted_at))} read PDW with no further approval, unless a grant below decides for them. Turned on by ${esc(r.granted_by || "")}.</p>`);
  } else {
    parts.push(`<p id="pdw-standing-status"><span class="badge">off</span> V2 runs get PDW only where a workflow, repository or account-wide grant allows it. The account's PDW policy asks for ${esc(approvalText(r.catalog_approval))}.</p>`);
  }

  // Exceptions: grants that keep deciding for their runs.
  if (r.exceptions.length) {
    const choose = r.state === "off" && !r.blocked_reason;
    parts.push(`<div id="pdw-exceptions"><p style="margin:.5rem 0 .2rem"><b>Grants that keep deciding for their runs</b> (${r.state === "on" ? "exceptions to standing read" : "they stay as they are unless you move one below"}):</p><ul class="pdw-list">${r.exceptions
      .map((e) => {
        const label = `${esc(who(e))}: ${esc(terms(e))}`;
        if (!choose) return `<li data-grant="${esc(e.id)}">${label}</li>`;
        if (!e.selectable) return `<li data-grant="${esc(e.id)}">${label}<span class="pdw-why">Stays: ${esc(e.reason)}.</span></li>`;
        return `<li data-grant="${esc(e.id)}"><label class="check"><input type="checkbox" data-move="${esc(e.id)}"${s.selected.has(e.id) ? " checked" : ""}> Move to standing read: ${label}</label><span class="pdw-why">Unticked, it keeps deciding for its runs. Ticked, its runs that start after you confirm read with no further approval; earlier runs keep this grant.</span></li>`;
      })
      .join("")}</ul></div>`);
  }
  if (r.superseded.length) {
    parts.push(`<div id="pdw-superseded"><p style="margin:.5rem 0 .2rem"><b>Workflow grants moved to standing read</b> (they still decide for runs that started before; revoking standing read restores them):</p><ul class="pdw-list">${r.superseded
      .map((g) => `<li>${esc(who(g))}: ${g.access === "read" ? "read-only" : "read and write"}, ${esc(approvalText(g.approval))}, moved ${esc(when(g.superseded_at))} by ${esc(g.superseded_by)}</li>`)
      .join("")}</ul></div>`);
  }

  if (r.state === "on") {
    parts.push(fullHTML(s));
    parts.push(`<div style="display:flex;gap:.4rem;margin-top:.6rem"><button type="button" class="btn sm" id="pdw-standing-revoke">Revoke standing read</button></div>`);
    return parts.join("");
  }
  if (r.blocked_reason === "account_grant") {
    parts.push(`<p class="banner note" id="pdw-standing-blocked">An account-wide PDW grant already decides for every run, so standing read would never apply. Revoke it first (it is not changed here), then come back.</p>`);
    return parts.join("");
  }
  if (r.blocked_reason) {
    parts.push(`<p class="banner note" id="pdw-standing-blocked">The account's PDW policy asks for approval of every use, so standing read cannot apply.</p>`);
    return parts.join("");
  }
  const moving = r.exceptions.filter((e) => s.selected.has(e.id));
  parts.push(`<div id="pdw-standing-review" class="banner note" style="margin-top:.6rem"><b>You are about to allow</b> read-only PDW, with no further approval, for every V2 workflow of this account, now and later, for runs that start from now on.
    ${moving.length ? `It also moves ${moving.length === 1 ? "this grant" : `these ${moving.length} grants`} to standing read: ${moving.map((e) => esc(who(e))).join(", ")}.` : "No grant is moved."}
    ${r.exceptions.length - moving.length ? ` ${r.exceptions.length - moving.length} other grant${r.exceptions.length - moving.length === 1 ? " keeps" : "s keep"} deciding for their runs.` : ""}
    Write access, other secrets, SSH and runs already started are not changed.
    <p style="margin:.4rem 0 0" id="pdw-standing-assertion"><b>The issuer does not limit which workflows read.</b> When PDW declines to let the issuer assert a workflow's identity, the secret broker still mints that run an ordinary agent token (without the workflow's identity, and read-only by the proxy), so the issuer's list of workflows it may act for is not a project or workflow access restriction: every V2 workflow covered here can read. What limits it is this choice, the read-only proxy and the grants above.</p></div>
    <label class="check" style="margin-top:.5rem"><input type="checkbox" id="pdw-standing-confirm"${s.confirmed ? " checked" : ""}> I understand that every current and future V2 workflow's new runs can read my PDW data without asking me first.</label>
    <div style="display:flex;gap:.4rem;margin-top:.5rem"><button type="button" class="btn sm primary" id="pdw-standing-enable"${s.confirmed ? "" : " disabled"}>Allow standing read-only PDW</button></div>`);
  return parts.join("");
}

/** Reads the account's standing read and its last changes through /api/sql. */
export async function loadStanding(): Promise<{ row: StandingPDWRead | null; events: PolicyEvent[] }> {
  const [rows, events] = await Promise.all([
    querySQLRows(`SELECT to_jsonb(s) || to_jsonb(f) FROM pdw_standing_read s JOIN pdw_standing_full f USING (account_id)`),
    querySQLRows(`SELECT at, data->>'actor', substr(action, 7), data->>'scope' FROM audit WHERE object_kind = 'secret_policy' ORDER BY at DESC, id DESC LIMIT 50`),
  ]);
  const raw = rows[0]?.[0];
  const row = raw && typeof raw === "object" ? (raw as StandingPDWRead) : typeof raw === "string" ? (JSON.parse(raw) as StandingPDWRead) : null;
  return { row, events: events.map((e) => ({ at: String(e[0] ?? ""), actor: String(e[1] ?? ""), action: String(e[2] ?? ""), scope: String(e[3] ?? "") })) };
}

/** Shows standing read in root and the audit in audit, and wires the controls. */
export function mountStanding(root: HTMLElement, audit: HTMLElement | null, progress: HTMLElement | null): void {
  const s: StandingState = { row: null, selected: new Set(), confirmed: false, fullConfirmed: false, events: [] };
  const say = (text: string, warn = false): void => {
    if (!progress) return;
    progress.textContent = text;
    progress.className = warn ? "progress warn" : "meta";
  };
  const draw = (): void => {
    root.innerHTML = standingHTML(s);
    if (audit) audit.innerHTML = auditHTML(s.events);
    wire();
  };
  const reload = async (): Promise<void> => {
    try {
      const got = await loadStanding();
      s.row = got.row;
      s.events = got.events;
      const ids = new Set((s.row?.exceptions || []).map((e) => e.id));
      s.selected = new Set([...s.selected].filter((id) => ids.has(id)));
    } catch (e) {
      say(e instanceof Error ? e.message : String(e), true);
    }
    s.confirmed = false;
    s.fullConfirmed = false;
    draw();
  };
  /** Saves one decision about full access, then shows what is saved. */
  const saveFull = async (button: HTMLButtonElement, method: "POST" | "DELETE", body: object, done: string): Promise<void> => {
    button.disabled = true;
    say("Saving…");
    try {
      await fetchJSON(method, "/api/pdw/standing-read", { access: "full", ...body });
      say(done);
    } catch (e) {
      say(`${e instanceof Error ? e.message : String(e)} Nothing was changed.`, true);
    }
    await reload();
  };
  const wire = (): void => {
    root.querySelectorAll<HTMLInputElement>("[data-move]").forEach((box) => {
      box.onchange = () => {
        const id = box.dataset.move || "";
        if (box.checked) s.selected.add(id);
        else s.selected.delete(id);
        s.confirmed = false; // a changed decision is confirmed again
        draw();
      };
    });
    const confirmBox = root.querySelector<HTMLInputElement>("#pdw-standing-confirm");
    if (confirmBox) {
      confirmBox.onchange = () => {
        s.confirmed = confirmBox.checked;
        draw();
      };
    }
    const enable = root.querySelector<HTMLButtonElement>("#pdw-standing-enable");
    if (enable && s.row) {
      const row = s.row;
      enable.onclick = async () => {
        if (!s.confirmed) return;
        enable.disabled = true;
        say("Saving…");
        try {
          await fetchJSON("POST", "/api/pdw/standing-read", {
            confirm: true,
            review_token: row.review_token,
            transition_grant_ids: [...s.selected],
          });
          s.selected.clear();
          say("Standing read-only PDW is on for V2 runs that start from now on.");
        } catch (e) {
          say(`${e instanceof Error ? e.message : String(e)} Nothing was changed.`, true);
        }
        await reload();
      };
    }
    const fullBox = root.querySelector<HTMLInputElement>("#pdw-full-confirm");
    if (fullBox) {
      fullBox.onchange = () => {
        s.fullConfirmed = fullBox.checked;
        draw();
      };
    }
    const allowFull = root.querySelector<HTMLButtonElement>("#pdw-full-enable");
    if (allowFull) {
      allowFull.onclick = async () => {
        if (s.fullConfirmed) await saveFull(allowFull, "POST", { confirm: true, review_token: s.row?.full_review_token || "" }, "Full PDW access is saved for V2 runs that start from now on.");
      };
    }
    const endFull = root.querySelector<HTMLButtonElement>("#pdw-full-revoke");
    if (endFull) {
      endFull.onclick = () => saveFull(endFull, "DELETE", { grant_id: s.row?.grant_id || "" }, "Standing PDW is read-only again, from each run's next request.");
    }
    const revoke = root.querySelector<HTMLButtonElement>("#pdw-standing-revoke");
    if (revoke) {
      revoke.onclick = async () => {
        if (!confirm("Revoke standing read-only PDW? The next PDW request of every run it covered is refused, and the workflow grants moved to it come back as they were.")) return;
        revoke.disabled = true;
        say("Revoking…");
        try {
          await fetchJSON("DELETE", "/api/pdw/standing-read", { grant_id: s.row?.grant_id || "" });
          say("Revoked standing read-only PDW.");
        } catch (e) {
          say(e instanceof Error ? e.message : String(e), true);
        }
        await reload();
      };
    }
  };
  void reload();
}
