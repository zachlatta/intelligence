// Broken logins: every page loads this with its stylesheet. It reads login_alerts through the
// read-only SQL API: each login a host's agents could not use (an expired or revoked Claude or Codex
// sign-in), and each whose sign-in ends within 5 days. Each shows as a note under the top bar that
// says which login on which host, what it broke and what Intelligence did about it, and how to fix
// it: the steps, the command to copy (login_alerts.command: for a login cswap manages, the whole
// safe sequence, which signs in inside a throwaway CLAUDE_CONFIG_DIR and imports into cswap, never
// over the live login; otherwise only the first step, labelled so), and Mark fixed
// (POST /api/login-incidents/{id}/resolve) for when the host's meter cannot tell that it works again.
// Dismiss only hides the note, in this browser: the login stays as it is. On the Plans page it also
// fills the history of interrupted agents (#login-history) from agent_interruptions.

import { querySQLRowsOrNull, resolveLoginIncident } from "./api/client";

interface LoginAlert {
  kind: string;
  incident_id: string | number | null;
  host: string;
  provider: string;
  login: string;
  label: string;
  reason: string;
  message: string | null;
  fix: string;
  command: string | null;
  first_step: boolean;
  source: string;
  since: string;
  expires_at: string;
  interrupted: number;
  waiting: number;
  recovered: number;
  stuck: number;
}

const sql = (query: string): Promise<any[][] | null> => querySQLRowsOrNull(query);

const el = <K extends keyof HTMLElementTagNameMap>(tag: K, cls?: string, text?: string): HTMLElementTagNameMap[K] => {
  const e = document.createElement(tag);
  if (cls) e.className = cls;
  if (text !== undefined) e.textContent = text;
  return e;
};

const when = (iso: string): string => {
  const d = new Date(iso);
  return isNaN(d) ? "" : d.toLocaleString([], { month: "short", day: "numeric", hour: "numeric", minute: "2-digit" });
};

// What Dismiss hid in this browser: a JSON array of alert keys.
const DISMISSED = "login-alerts-dismissed";

// The same alert keeps its key from page to page; a new incident or a new end of the sign-in gets
// another. since is no part of it: each meter read, and each refresh the broker fails, moves it. The
// end counts to the hour, as a refresh can move it by seconds.
function alertKey(a: LoginAlert): string {
  const ends = Math.round(Date.parse(a.expires_at) / 3600000);
  return JSON.stringify([a.kind, a.host, a.provider, a.login, a.incident_id ? "incident " + a.incident_id : "ends " + (ends || "")]);
}

// Storage can be off or full. Then Dismiss hides the note on this page alone.
function dismissed(): string[] {
  try {
    const kept: unknown = JSON.parse(localStorage.getItem(DISMISSED) ?? "[]");
    return Array.isArray(kept) ? kept.filter((k) => typeof k === "string") : [];
  } catch {
    return [];
  }
}

function keepDismissed(keys: string[]): void {
  try { localStorage.setItem(DISMISSED, JSON.stringify(keys)); } catch { /* storage off or full */ }
}

const plural = (n: number, one: string, many: string): string => n + " " + (n === 1 ? one : many);

const providerNames: Record<string, string> = { claude: "Claude", codex: "Codex", muse: "Muse", antigravity: "Antigravity" };
const providerName = (p: string): string => providerNames[p] || p;

// What the agents went through, in a sentence.
function story(a: LoginAlert): string {
  if (!a.interrupted) return a.source === "meter" ? "The host's meter says it has no working sign-in; no agent has hit it yet." : "";
  const parts: string[] = [];
  if (a.recovered) parts.push(a.recovered + " resumed on a working login");
  if (a.waiting) parts.push(a.waiting + " waiting for a working login");
  if (a.stuck) parts.push(a.stuck + " left for you to resume");
  return plural(a.interrupted, "agent turn", "agent turns") + " failed on it" + (parts.length ? ": " + parts.join(", ") + "." : ".");
}

function repair(a: LoginAlert, title: string): HTMLDetailsElement {
  const how = el("details", "fix");
  how.append(el("summary", "", title), el("p", "", a.fix));
  if (a.command) {
    const pre = el("pre", "cmd");
    pre.append(el("code", "", a.command));
    how.append(pre);
  }
  if (a.kind === "broken" && a.message) how.append(el("p", "said", (a.source === "meter" ? "The host's meter said: " : "The provider said: ") + a.message));
  return how;
}

function note(a: LoginAlert): HTMLDivElement {
  const broken = a.kind === "broken";
  const box = el("div", "login-alert " + (broken ? "broken" : "expiring"));
  box.setAttribute("role", broken ? "alert" : "status");
  const what = el("div", "what");
  // the subscription broker's own logins (devboxes lease them) are on no host
  const where = a.host === "broker" && a.source === "broker" ? " held by the subscription broker" : " on " + a.host;
  const head = el("b", "", broken
    ? providerName(a.provider) + " login " + a.label + where + " stopped working"
    : providerName(a.provider) + " login " + a.label + where + " ends " + when(a.expires_at));
  what.append(head);
  if (broken) what.append(" since " + when(a.since) + ": " + (a.reason === "login_expired" ? "its sign-in expired." : a.reason === "logged_out" ? "the host is signed out of it." : "the provider refused it."));
  else what.append(". Renew it before then, or every agent using it stops.");
  const s = broken ? story(a) : "";
  if (s) what.append(el("span", "story", " " + s));
  what.append(repair(a, "How to fix"));
  box.append(what);
  const cmd = a.command;
  if (cmd) {
    const label = a.first_step ? "Copy first step" : "Copy command";
    const copy = el("button", "btn sm", label);
    if (a.first_step) copy.title = "Only the first step: see How to fix";
    copy.type = "button";
    copy.addEventListener("click", async () => {
      try { await navigator.clipboard.writeText(cmd); copy.textContent = "Copied"; } catch { copy.textContent = cmd; }
    });
    box.append(copy);
  }
  if (broken && a.incident_id) {
    const incidentId = a.incident_id;
    const fixed = el("button", "btn sm ghost", "Mark fixed");
    fixed.type = "button";
    fixed.title = "You signed it in again: resume what waited for it";
    fixed.addEventListener("click", async () => {
      fixed.disabled = true;
      try {
        await resolveLoginIncident(incidentId, "marked fixed from " + location.pathname);
        if (document.getElementById("login-history")) location.reload();
        box.remove();
      } catch {
        fixed.disabled = false;
        fixed.textContent = "Mark fixed (failed, try again)";
      }
    });
    box.append(fixed);
  }
  const dismiss = el("button", "btn sm ghost", "Dismiss");
  dismiss.type = "button";
  dismiss.title = "Hide this note in this browser. The login is not changed; a new problem with it shows again.";
  dismiss.addEventListener("click", () => {
    const key = alertKey(a);
    keepDismissed([...dismissed().filter((k) => k !== key), key]);
    const wrap = box.parentElement;
    box.remove();
    if (!wrap?.querySelector(".login-alert.broken") && document.title.startsWith(BROKEN_TITLE)) {
      document.title = document.title.slice(BROKEN_TITLE.length);
    }
    if (!wrap?.childElementCount) wrap?.remove();
  });
  box.append(dismiss);
  return box;
}

const BROKEN_TITLE = "⚠ Login broken · ";

function unavailable(message: string): void {
  document.getElementById("login-history")?.closest("main")?.prepend(el("p", "banner", message));
}

async function alerts(): Promise<void> {
  const rows = await sql(`SELECT kind, incident_id::text, host, provider, login, label, reason, message, fix, command, first_step, source,
    since, expires_at, interrupted, waiting, recovered, stuck FROM login_alerts ORDER BY kind, since`);
  if (!rows) return unavailable("Login alerts unavailable.");
  const keys = ["kind", "incident_id", "host", "provider", "login", "label", "reason", "message", "fix", "command", "first_step",
    "source", "since", "expires_at", "interrupted", "waiting", "recovered", "stuck"];
  const all = rows.map((row) => Object.fromEntries(keys.map((k, i) => [k, row[i]])) as unknown as LoginAlert);
  // Dismissing a banner doesn't repair the login. Keep host-specific
  // instructions on its card, even after the banner has been hidden.
  for (const card of document.querySelectorAll<HTMLElement>(".plan-card")) {
    // An incident without a login applies only where plan_host_auth
    // attached it. Keep bigint IDs as text through SQL, JSON and the DOM.
    const incidents = new Set(Array.from(card.querySelectorAll<HTMLElement>("[data-incident-id]"), (h) => h.dataset.incidentId));
    for (const a of all) {
      if (a.source === "broker" || a.provider !== card.dataset.provider) continue;
      if (a.login ? a.login === card.dataset.account : a.incident_id != null && incidents.has(String(a.incident_id))) {
        card.querySelector(".repairs")?.append(repair(a, "How to fix the login on " + a.host));
      }
    }
  }
  // An alert that ended is forgotten, so the same login failing again shows again.
  const kept = dismissed();
  const current = new Set(all.map(alertKey));
  const hidden = kept.filter((k) => current.has(k));
  if (hidden.length < kept.length) keepDismissed(hidden);
  const shown = all.filter((a) => !hidden.includes(alertKey(a)));
  if (!shown.length) return;
  const top = document.querySelector("header.topbar");
  if (!top || document.querySelector(".login-alerts")) return;
  const wrap = el("div", "container login-alerts");
  wrap.append(...shown.map(note));
  top.after(wrap);
  if (shown.some((a) => a.kind === "broken") && !document.title.startsWith("⚠")) document.title = BROKEN_TITLE + document.title;
}

const statusWords: Record<string, string> = { waiting: "Waiting for a working login", resumed: "Resumed", parent_notified: "Handed to its parent",
  superseded: "Carried on by itself", gone: "Agent gone", gave_up: "Gave up: resume it by hand", expired: "Gave up after a day" };

async function history(): Promise<void> {
  const table = document.getElementById("login-history");
  if (!table) return;
  const rows = await sql(`SELECT x.at, x.host, x.provider, coalesce(nullif(i.login, ''), '?'), coalesce(nullif(x.title, ''), x.agent_id),
    x.model, x.status, x.outcome, x.run_id::text, x.agent_id, i.resolved_at
    FROM agent_interruptions x LEFT JOIN login_incidents i ON i.id = x.incident_id ORDER BY x.at DESC LIMIT 50`);
  if (!rows) return unavailable("Agent history unavailable.");
  if (!rows.length) return;
  const body = table.querySelector("tbody") as HTMLTableSectionElement;
  for (const [at, host, provider, login, who, model, status, outcome, run, agent, fixed] of rows) {
    const tr = el("tr");
    const agentCell = el("td");
    const link = el("a", "", who);
    link.href = run ? "/workflow-runs/" + encodeURIComponent(run) : "/hosts/" + encodeURIComponent(host) + "/agents/" + encodeURIComponent(agent);
    agentCell.append(link);
    if (model) agentCell.append(el("span", "muted", " " + provider + "/" + model));
    const st = el("td");
    st.append(el("span", "badge " + (status === "waiting" ? "orange" : status === "gave_up" || status === "expired" ? "red" : ""), statusWords[status] || status));
    if (outcome) st.title = outcome;
    tr.append(el("td", "", when(at)), el("td", "", host), el("td", "mono", login + (fixed ? "" : " (broken)")), agentCell, st);
    for (const cell of tr.cells) cell.dataset.label = body.closest("table")?.tHead?.rows[0]?.cells[cell.cellIndex]?.textContent ?? "";
    body.append(tr);
  }
  (table.closest("section") as HTMLElement).hidden = false;
}

async function run(): Promise<void> {
  await Promise.all([
    alerts().catch(() => unavailable("Login alerts unavailable.")),
    history().catch(() => unavailable("Agent history unavailable.")),
  ]);
}

if (document.readyState === "loading") document.addEventListener("DOMContentLoaded", run);
else run();
