// The Shells page (/shells). Reads are /api/sql: shell_approval_status (what each shell asked the owner
// for) and shell_sessions. Its one change is POST /api/secret-approvals/{id}/approve|deny, for one request
// of one shell.

import { APIError, fetchJSON, querySQLRows } from "../api/client";
import { esc } from "./format";

export interface ShellApproval {
  id: string;
  shell_id: string;
  host: string;
  repo_url: string;
  catalog_name: string;
  catalog_engine: string;
  proxy_host: string | null;
  proxy_path: string | null;
  proxy_methods: string[] | null;
  scope: string;
  requested_at: string;
  effective_status: string;
  actionable: boolean;
}

export interface ShellSession {
  id: string;
  host: string;
  repo_url: string;
  created_at: string;
}

interface PersonalBox {
  id: string;
  repo: string;
  host: string | null;
  phase: string;
  terminals: number;
  last_activity_at: string;
  idle_warned_at?: string;
  reminder_sent_at?: string;
  queue_reason?: string;
}

export interface ShellsData {
  boxes?: PersonalBox[];
  approvals: ShellApproval[];
  open: ShellSession[];
}

const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;

/** Names one shell among several: the start of its id, which its directory on the host has too. */
const shellName = (id: string, host: string, repo: string): string =>
  `Shell ${id.slice(0, 8)} on ${host}${repo ? `, in ${repo}` : ""}`;

const time = (at: string): string => `<time datetime="${esc(at)}" data-format="minute">${esc(at)}</time>`;

/** What a yes opens, in plain words. */
export function opens(a: ShellApproval): string {
  if (a.catalog_engine === "pdw") return "Read PDW. It cannot write, propose or notify.";
  const methods = a.proxy_methods?.length ? a.proxy_methods.join(", ") : "Any";
  return `${methods} requests to https://${a.proxy_host ?? "?"}${a.proxy_path ?? ""}, with the key added by the gateway. The key does not enter the shell.`;
}

const secretName = (a: ShellApproval): string => (a.catalog_engine === "pdw" ? "Read-only PDW" : a.catalog_name);

const statusWords: Record<string, string> = { approved: "approved", denied: "denied", pending: "waiting" };

export function shellsHTML(d: ShellsData, busy: boolean): string {
  const waiting = d.approvals.filter((a) => a.actionable);
  const off = busy ? " disabled" : "";
  const cards = waiting.map((a) => {
    const once = a.scope === "per_use";
    return `<li data-approval="${esc(a.id)}"><div class="shell-ask"><b>${esc(secretName(a))}</b> <span class="meta">asked ${time(a.requested_at)}</span>
<p>${esc(shellName(a.shell_id, a.host, a.repo_url))}</p><p>${esc(opens(a))}</p>
<p class="meta">${once ? "A yes is for one use." : "A yes is for this shell alone, and ends when it exits."} Every command and agent in the shell can use it.</p></div>
<div class="form-actions"><button type="button" class="btn primary" data-approve="${esc(a.id)}"${off}>Approve ${once ? "one use" : "for this shell"}</button> <button type="button" class="btn" data-deny="${esc(a.id)}"${off}>Deny</button></div></li>`;
  });
  const open = d.open.map((s) => {
    const has = d.approvals
      .filter((a) => a.shell_id === s.id && a.scope === "per_run")
      .map((a) => `${secretName(a)}: ${statusWords[a.effective_status] ?? a.effective_status}`);
    return `<li data-shell="${esc(s.id)}"><b>${esc(shellName(s.id, s.host, s.repo_url))}</b> <span class="meta">opened ${time(s.created_at)}</span>${has.length ? `<p class="meta">${esc(has.join(" · "))}</p>` : ""}</li>`;
  });
  const boxes = (d.boxes ?? []).map((b) => {
    const action = b.phase === "running" ? "attach" : b.phase === "stopped" ? "resume" : "status";
    const notice = b.reminder_sent_at ? "Stopped for 30 days or more. Files stay until you remove this box."
      : b.phase === "running" && b.idle_warned_at ? "Stops after 24 hours of inactivity. Files will be kept."
      : b.queue_reason;
    return `<li><b>${esc(b.repo || "Empty workspace")}</b> · ${esc(b.phase)}${b.host ? " on " + esc(b.host) : ""}
<p class="meta">${b.terminals} ${b.terminals === 1 ? "terminal" : "terminals"} · Last active ${time(b.last_activity_at)}</p>
${notice ? `<p>${esc(notice)}</p>` : ""}<code>intelligence shell ${action} ${esc(b.id)}</code></li>`;
  });
  return `<h2 class="section-title">Personal boxes</h2>
<ul class="card shell-list" id="personal-boxes">${boxes.join("") || `<li class="meta">Run <code>intelligence shell</code> from a connected computer to open a box.</li>`}</ul>
<h2 class="section-title">Waiting for you</h2>
<ul class="card shell-list" id="shells-waiting">${cards.join("") || `<li class="meta">No shell waits for an approval.</li>`}</ul>
<h2 class="section-title">Open shells</h2>
<ul class="card shell-list" id="shells-open">${open.join("") || `<li class="meta">No shell is open.</li>`}</ul>`;
}

const objects = <T>(rows: unknown[][]): T[] => rows.map((r) => (typeof r[0] === "string" ? JSON.parse(r[0]) : r[0]) as T);

export async function loadShells(): Promise<ShellsData> {
  const [approvals, open, boxes] = await Promise.all([
    // What waits comes first, so no number of decided ones hides it. Then the oldest: a request that comes as
    // the owner reads goes below the one they are about to answer. Of those decided the page shows what a
    // shell has for its life, the newest first; single uses are in the view for who looks.
    querySQLRows(
      `SELECT to_jsonb(a) FROM (SELECT id::text, shell_id::text, host, repo_url, catalog_name, catalog_engine, proxy_host, proxy_path, proxy_methods, scope, requested_at, effective_status, actionable FROM shell_approval_status WHERE shell_ended_at IS NULL AND (actionable OR scope = 'per_run') ORDER BY actionable DESC, CASE WHEN actionable THEN requested_at END, decided_at DESC, id LIMIT 200) a`,
    ),
    querySQLRows(
      `SELECT to_jsonb(s) FROM (SELECT id::text, host, repo_url, created_at FROM shell_sessions WHERE ended_at IS NULL AND box_id IS NULL ORDER BY created_at DESC LIMIT 100) s`,
    ),
    querySQLRows(
      `SELECT to_jsonb(x) FROM (SELECT b.id::text, b.repo, b.phase, b.last_activity_at, b.idle_warned_at, b.reminder_sent_at, p.host, p.queue_reason,
        (SELECT count(*) FROM box_terminals t WHERE t.box_id=b.id AND t.generation=b.generation AND t.state <> 'exited') AS terminals
        FROM boxes b JOIN box_placements p ON p.box_id=b.id WHERE b.owner_kind='personal' AND b.deleted_at IS NULL ORDER BY b.last_activity_at DESC LIMIT 100) x`,
    ),
  ]);
  return { boxes: objects<PersonalBox>(boxes), approvals: objects<ShellApproval>(approvals), open: objects<ShellSession>(open) };
}

function failure(e: unknown): string {
  if (!(e instanceof APIError)) return "Nothing changed: the server could not be reached. Try again.";
  if (e.status === 401) return "You are signed out. Sign in again, then reload this page.";
  if (e.status === 409) return "That shell has ended, so nothing was approved or denied.";
  if (e.status === 404) return "That request was already decided. The list now shows what is left.";
  return `The change failed (${e.status}). The list shows what took effect.`;
}

/** Shows the page in root. reload reads it again, and redraws only what changed. */
export function mountShells(root: HTMLElement): { reload: () => Promise<void> } {
  const note = document.getElementById("shells-note");
  let drawn = "";
  let data: ShellsData | null = null;
  let busy = false;
  let version = 0;

  const say = (text: string, warn = false): void => {
    if (!note) return;
    note.textContent = text;
    note.className = warn ? "progress warn" : "progress meta";
  };
  const draw = (): void => {
    if (!data) return;
    const html = shellsHTML(data, busy);
    if (html === drawn) return;
    drawn = html;
    root.innerHTML = html;
    globalThis.localTime?.scan(root);
  };
  const reload = async (): Promise<void> => {
    const mine = ++version;
    try {
      const d = await loadShells();
      if (mine !== version) return;
      data = d;
      draw();
    } catch (e) {
      if (mine !== version) return;
      if (!data || (e instanceof APIError && e.status === 401)) say(e instanceof APIError && e.status === 401 ? failure(e) : "Could not read the shells. Trying again.", true);
    }
  };
  root.addEventListener("click", (e) => {
    const b = e.target instanceof Element ? e.target.closest<HTMLButtonElement>("[data-approve],[data-deny]") : null;
    if (!b || busy) return;
    const approve = b.dataset.approve !== undefined;
    const id = b.dataset.approve ?? b.dataset.deny ?? "";
    const a = data?.approvals.find((x) => x.id === id);
    if (!a || !UUID.test(id)) return;
    busy = true;
    draw();
    void (async () => {
      try {
        await fetchJSON("POST", `/api/secret-approvals/${id}/${approve ? "approve" : "deny"}`, {});
        say(`${approve ? "Approved" : "Denied"} ${secretName(a)} for shell ${a.shell_id.slice(0, 8)}.`);
      } catch (err) {
        say(failure(err), true);
      }
      busy = false;
      await reload();
      draw();
    })();
  });
  void reload();
  return { reload };
}
