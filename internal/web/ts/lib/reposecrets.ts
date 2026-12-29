// Repository secrets (/proxy-secrets#repos): what each repository's .intelligence/environment.yaml
// asks for, where it stands, and the owner's grant of a static proxy secret to that repository.
// It reads /api/sql (repository_secret_requests, proxy_secret_repo_access, proxy_secret_policy) and
// changes grants only through POST and DELETE /api/proxy-secrets/{id}/repo-grants, each after a
// review whose review_digest the server checks again. GET /api/repository-access asks GitHub
// whether the App reaches a repository. It never handles a value.

import { fetchJSON, querySQLRows } from "../api/client";
import { esc } from "./format";
import {
  type BroaderGrant,
  type GrantForm,
  HOUR,
  MAX_GRANT_DAYS,
  type Policy,
  approvalText,
  enforcementText,
  errText,
  localInput,
  stricter,
  when,
} from "./proxysecrets";

/** A repository_secret_requests row. */
export interface RepoRequest {
  repo: string;
  name: string;
  why: string | null;
  declared: boolean;
  last_run_id: string | null;
  catalog_id: string | null;
  catalog_status: "eligible" | "ineligible" | "not_registered";
  ineligible_reason: string | null;
}

/** A proxy_secret_repo_access row. */
export interface RepoAccess {
  catalog_id: string;
  catalog_name: string;
  repo: string;
  declared: boolean;
  why: string | null;
  eligible: boolean;
  catalog_approval: string;
  grant_id: string | null;
  grant_approval: string | null;
  grant_delivery: string | null;
  grant_expires_at: string | null;
  state: "none" | "granted" | "expired" | "broader";
  other_grants: BroaderGrant[] | null;
  review_digest: string;
}

/** GET /api/repository-access. */
export interface AppAccess {
  repo: string;
  status: "allowed" | "denied" | "unconfigured";
  reason: string;
  settings_url: string;
}

export interface RepoState {
  requests: RepoRequest[];
  access: RepoAccess[];
  policies: Policy[];
}

const REPO = /^github\.com\/[a-z0-9][a-z0-9-]{0,38}\/[a-z0-9._-]{1,100}$/;

/** raw as github.com/<owner>/<repo>, or "" when it names no GitHub repository. */
export function normalizeRepo(raw: string): string {
  const r = raw
    .trim()
    .toLowerCase()
    .replace(/^git@github\.com:/, "github.com/")
    .replace(/^https?:\/\//, "")
    .replace(/\/+$/, "")
    .replace(/\.git$/, "");
  return REPO.test(r) && !/\/\.{1,2}$/.test(r) ? r : "";
}

function aliasGrants(a: RepoAccess): BroaderGrant[] {
  return (a.other_grants || []).filter((g) => g.principal_kind === "repo");
}

function hasRepoGrant(a: RepoAccess): boolean {
  return !!a.grant_id || aliasGrants(a).length > 0;
}

/** The repositories to show: chosen first, then those that ask for a secret or have a grant. */
export function repoList(s: RepoState, chosen: string): string[] {
  const names = new Set([...s.requests.map((r) => r.repo), ...s.access.filter(hasRepoGrant).map((a) => a.repo)]);
  names.delete(chosen);
  return [...(chosen ? [chosen] : []), ...[...names].sort()];
}

/** Why a cannot be granted from here, or "". */
export function repoGrantBlocked(e: Policy, a: RepoAccess): string {
  if (!e.eligible) return `This secret cannot be granted here: ${e.ineligible_reason || "its policy is broader than this page allows"}.`;
  if (a.state === "broader") return "This repository already has a broader grant of this secret (no expiry, or a delivery other than proxy). Revoke it first.";
  const other = aliasGrants(a)[0];
  if (other) return `This repository already has a grant of this secret under another of its names, ${other.principal}. Revoke it first.`;
  return "";
}

/** The approval a new grant gets: the strictest of what was asked, the entry's, and the grants it joins or replaces. */
export function repoGrantApproval(a: RepoAccess, f: GrantForm): string {
  let ap = stricter(a.catalog_approval, f.approval || null);
  if (a.state === "granted") ap = stricter(ap, a.grant_approval);
  for (const g of a.other_grants || []) ap = stricter(ap, g.approval);
  return ap;
}

/** The review of a grant of e to a's repository: every change, then what it means. */
export function repoGrantReviewHTML(e: Policy, a: RepoAccess, f: GrantForm, now: Date, brokerConfigured: boolean): string {
  const hours = Math.max(1, Math.round((f.until.getTime() - now.getTime()) / HOUR));
  const changes = [
    ...(a.grant_id ? [`Ends its current grant (${a.state === "granted" ? `until ${esc(when(a.grant_expires_at))}` : "expired"}) and replaces it.`] : []),
    `Grants <b>${esc(e.name)}</b> to the repository <b>${esc(a.repo)}</b> until <b>${esc(when(f.until.toISOString()))}</b> (about ${hours} hours).`,
    `Each run waits for approval: ${esc(approvalText(repoGrantApproval(a, f)))}.`,
    `Delivered by proxy only: requests to https://${esc(e.host || "")}${esc(e.path_prefix)} with ${esc(e.methods.join(", "))}. The value never enters a run.`,
  ];
  const notes = [
    "It reaches every V2 run that works in this repository and asks for this secret, whichever workflow started it. A workflow with a grant of its own keeps that one.",
    a.declared
      ? "The repository asks for it in the environment.yaml its newest run started with. Whoever can change that file on the default branch decides whether runs ask, never what is granted."
      : "The repository's environment.yaml does not ask for it, as far as its runs show: until it does, or a workflow does, this grant reaches nothing.",
    ...((a.other_grants || []).length ? ["The account-wide grant of this secret stays as it is; while this one lasts, it decides for this repository."] : []),
    esc(enforcementText(e.max_lease_seconds)),
    ...(brokerConfigured ? [] : ["This server sends no secret requests to a secret broker (BROKER_SOCKET is unset), so no run gets this secret until it is set up."]),
  ];
  return `<p><b>What will change</b></p><ul class="ps-changes">${changes.map((c) => `<li>${c}</li>`).join("")}</ul>
<p><b>What it means</b></p><ul class="ps-notes">${notes.map((n) => `<li>${n}</li>`).join("")}</ul>`;
}

function stateBadges(q: RepoRequest | undefined, a: RepoAccess | undefined): string {
  const badge = (cls: string, text: string): string => `<span class="badge${cls ? ` ${cls}` : ""}">${esc(text)}</span>`;
  if (q?.catalog_status === "not_registered") return badge("orange", "not registered yet");
  if (q?.catalog_status === "ineligible" || (a && !a.eligible)) return badge("orange", "not grantable here");
  if (a && (a.state === "none" || a.state === "expired")) {
    if (aliasGrants(a).length) return badge("orange", "grant under another repository name");
    const wide = (a.other_grants || []).find((g) => g.principal_kind === "account_default" && (g.delivery || "proxy") === "proxy");
    if (wide) return badge("green", "granted to the whole account");
  }
  if (!a || a.state === "none") return badge("orange", "not granted");
  if (a.state === "expired") return badge("orange", "grant expired");
  if (a.state === "broader") return badge("green", "granted, broader");
  return badge("green", `granted until ${when(a.grant_expires_at)}`);
}

function grantForm(e: Policy, a: RepoAccess, now: Date): string {
  const max = new Date(now.getTime() + MAX_GRANT_DAYS * 24 * HOUR);
  return `<div class="ps-grant" role="group" aria-label="Grant ${esc(e.name)} to ${esc(a.repo)}" data-repo-grant>
<label>Until <input type="datetime-local" data-field="until" autocomplete="off" required value="${localInput(new Date(now.getTime() + 24 * HOUR))}" min="${localInput(now)}" max="${localInput(max)}"></label>
<label>Approval <select data-field="approval" autocomplete="off"><option value="">${esc(approvalText(e.approval))} (the secret's)</option><option value="per_use">you approve every request</option></select></label>
<button type="button" class="btn sm" data-repo-review>${a.state === "none" ? "Review grant…" : "Review renewal…"}</button>
<div class="ps-review" hidden></div>
</div>`;
}

function secretHTML(name: string, q: RepoRequest | undefined, a: RepoAccess | undefined, e: Policy | undefined, now: Date): string {
  const why = q?.why || a?.why;
  const asked = q ? (q.declared ? "" : ` <span class="meta">(its newest run no longer asks for it)</span>`) : ` <span class="meta">(not asked for in its environment.yaml)</span>`;
  const reason = q?.catalog_status === "ineligible" ? q.ineligible_reason : a && !a.eligible ? e?.ineligible_reason : "";
  const notRegistered = q?.catalog_status === "not_registered" ? `<p class="meta">No secret has this name yet. <a href="#ps-register-card" data-repo-register="${esc(name)}">Register it</a>, then grant it here.</p>` : "";
  const other = a ? aliasGrants(a) : [];
  const revoke = [
    ...(a?.grant_id ? [{ id: a.grant_id, label: "Revoke…" }] : []),
    ...other.map((g) => ({ id: g.id, label: `Revoke the grant to ${g.principal}…` })),
  ]
    .map((g) => `<button type="button" class="btn ghost sm" data-repo-revoke="${esc(g.id)}">${esc(g.label)}</button>`)
    .join(" ");
  const form = a && e && !repoGrantBlocked(e, a) ? grantForm(e, a, now) : "";
  const blocked = a && e && e.eligible && !form ? `<p class="meta">${esc(repoGrantBlocked(e, a))}</p>` : "";
  return `<li class="ps-repo-secret" data-secret="${esc(name)}" data-catalog="${esc(a?.catalog_id || "")}">
<div class="ps-repo-line"><b class="mono">${esc(name)}</b> ${stateBadges(q, a)}${asked}<span class="grow"></span>${revoke}</div>
${why ? `<p class="ps-why">${esc(why)}</p>` : ""}${reason ? `<p class="meta">It cannot be granted here: ${esc(reason)}.</p>` : ""}${notRegistered}${blocked}${form}</li>`;
}

/** One repository's card body: the secrets it asks for or has, and any other it can be granted. */
export function repoHTML(repo: string, s: RepoState, chosen: boolean, now: Date): string {
  const requests = s.requests.filter((r) => r.repo === repo);
  const access = s.access.filter((a) => a.repo === repo);
  const policy = (id: string | undefined): Policy | undefined => s.policies.find((p) => p.catalog_id === id);
  const names = [...new Set([...requests.map((r) => r.name), ...access.filter(hasRepoGrant).map((a) => a.catalog_name)])];
  const items = names
    .map((n) => {
      const a = access.find((x) => x.catalog_name === n);
      return secretHTML(n, requests.find((r) => r.name === n), a, policy(a?.catalog_id), now);
    })
    .join("");
  const rest = access.filter((a) => a.eligible && !names.includes(a.catalog_name));
  const more = rest.length
    ? `<details class="ps-repo-more"><summary>Grant a secret it does not ask for yet (${rest.length})</summary><ul class="ps-repo-secrets">${rest
        .map((a) => secretHTML(a.catalog_name, undefined, a, policy(a.catalog_id), now))
        .join("")}</ul></details>`
    : "";
  const none = names.length ? "" : `<p class="meta">Its environment.yaml asks for no secret, as far as its runs show.</p>`;
  const unknown =
    chosen && !requests.length && !access.length && s.policies.length
      ? `<p class="meta">No V2 run of yours has worked in this repository, so nothing can be granted to it yet. Start Set up a repository for it on <a href="/workflows">Workflows</a>.</p>`
      : "";
  return `${unknown || none}${items ? `<ul class="ps-repo-secrets">${items}</ul>` : ""}${more}
<div class="ps-repo-access"><button type="button" class="btn ghost sm" data-check-access>Check GitHub access</button> <span class="meta" role="status" data-access-result></span></div>`;
}

/** What the App check says, with the page that changes it. */
export function appAccessHTML(a: AppAccess): string {
  if (a.status === "allowed") return "The GitHub App can reach this repository.";
  const link = /^https:\/\/github\.com\//.test(a.settings_url) ? ` <a href="${esc(a.settings_url)}" target="_blank" rel="noopener noreferrer">Open the App's installation settings</a>` : "";
  return `<span class="ps-error">The GitHub App cannot reach it.</span> ${esc(a.reason)}${link}`;
}

async function load(chosen: string): Promise<RepoState> {
  const rows = (q: string): Promise<unknown[][]> => querySQLRows(q, { limit: 5000, redirectOnUnauthorized: true });
  // chosen is a normalizeRepo name: letters, digits and . _ / - only.
  const [r, a, p] = await Promise.all([
    rows("SELECT to_jsonb(x) FROM repository_secret_requests x ORDER BY repo, declared DESC, name"),
    rows(`SELECT to_jsonb(x) FROM proxy_secret_repo_access x
          WHERE why IS NOT NULL OR state <> 'none' OR repo = '${chosen}'
             OR other_grants @> '[{"principal_kind":"repo"}]'::jsonb
          ORDER BY repo, catalog_name`),
    rows("SELECT to_jsonb(x) FROM proxy_secret_policy x ORDER BY name"),
  ]);
  return { requests: r.map((x) => x[0] as RepoRequest), access: a.map((x) => x[0] as RepoAccess), policies: p.map((x) => x[0] as Policy) };
}

export interface RepoSecretsOptions {
  repo: string; // the repository the link named, "" for none
  broker: boolean;
  now?: () => Date;
  changed?: () => void; // after a grant or a revoke
}

/** Mounts the Repositories section under root. */
export function mountRepoSecrets(root: HTMLElement, o: RepoSecretsOptions): { reload: () => Promise<void> } {
  const now = o.now ?? ((): Date => new Date());
  const list = root.querySelector<HTMLElement>("#ps-repo-list");
  const status = root.querySelector<HTMLElement>("#ps-repo-status");
  const pick = root.querySelector<HTMLInputElement>("#ps-repo-pick");
  let chosen = normalizeRepo(o.repo);
  let state: RepoState = { requests: [], access: [], policies: [] };
  let reviewed: { box: HTMLElement; access: RepoAccess; form: GrantForm } | null = null;
  if (pick) pick.value = chosen;

  const say = (msg: string, error = false): void => {
    if (!status) return;
    status.textContent = msg;
    status.classList.toggle("ps-error", error);
  };
  const render = (): void => {
    if (!list) return;
    reviewed = null;
    const repos = repoList(state, chosen);
    list.innerHTML = repos.length
      ? repos
          .map(
            (r) =>
              `<section class="card ps-repo" data-repo="${esc(r)}"><div class="card-head"><h3 class="mono">${esc(r)}</h3></div><div class="card-body">${repoHTML(r, state, r === chosen, now())}</div></section>`,
          )
          .join("")
      : `<p class="meta" id="ps-repos-empty">No repository asks for a secret yet. One does by listing it under <span class="mono">secrets</span> in its <span class="mono">.intelligence/environment.yaml</span>.</p>`;
  };
  const reload = async (): Promise<void> => {
    try {
      state = await load(chosen);
      render();
    } catch (err) {
      say(`Could not load repository secrets: ${errText(err)}`, true);
    }
  };
  const show = (): void => {
    const repo = normalizeRepo(pick?.value || "");
    if (!repo) {
      say("Name a GitHub repository, like github.com/example/demo.", true);
      return;
    }
    say("");
    chosen = repo;
    void reload();
  };
  root.querySelector("#ps-repo-show")?.addEventListener("click", show);
  pick?.addEventListener("keydown", (ev) => {
    if (ev.key === "Enter") show();
  });

  const review = (item: HTMLElement, a: RepoAccess, e: Policy): void => {
    const box = item.querySelector<HTMLElement>("[data-repo-grant] .ps-review");
    const raw = item.querySelector<HTMLInputElement>('[data-field="until"]')?.value || "";
    if (!box) return;
    const f: GrantForm = { until: new Date(raw), approval: item.querySelector<HTMLSelectElement>('[data-field="approval"]')?.value || "" };
    const t = now();
    let problem = "";
    if (!raw || isNaN(f.until.getTime()) || f.until <= t) problem = "Choose when the grant ends, in the future.";
    else if (f.until.getTime() - t.getTime() > MAX_GRANT_DAYS * 24 * HOUR) problem = `A grant from here lasts at most ${MAX_GRANT_DAYS} days; renew it after.`;
    if (reviewed) reviewed.box.hidden = true;
    reviewed = problem ? null : { box, access: a, form: f };
    box.innerHTML = problem
      ? `<p class="banner" role="alert">${esc(problem)}</p>`
      : `${repoGrantReviewHTML(e, a, f, t, o.broker)}<div class="form-actions"><button type="button" class="btn primary sm" data-repo-confirm>Confirm grant</button> <button type="button" class="btn ghost sm" data-repo-cancel>Back</button></div>`;
    box.hidden = false;
  };
  const after = async (): Promise<void> => {
    await reload();
    o.changed?.();
  };
  list?.addEventListener("input", (ev) => {
    const box = (ev.target as HTMLElement).closest("[data-repo-grant]")?.querySelector<HTMLElement>(".ps-review");
    if (!box) return;
    box.hidden = true;
    if (reviewed?.box === box) reviewed = null;
  });
  list?.addEventListener("click", async (ev) => {
    const t = ev.target as HTMLElement;
    const card = t.closest<HTMLElement>("[data-repo]");
    const item = t.closest<HTMLElement>("[data-secret]");
    const repo = card?.dataset.repo || "";
    const catalog = item?.dataset.catalog || "";
    if (t.closest("[data-check-access]")) {
      const out = card?.querySelector<HTMLElement>("[data-access-result]");
      if (!out) return;
      out.textContent = "Asking GitHub…";
      try {
        out.innerHTML = appAccessHTML(await fetchJSON<AppAccess>("GET", `/api/repository-access?repo=${encodeURIComponent(repo)}`));
      } catch (err) {
        out.textContent = errText(err);
      }
      return;
    }
    const register = t.closest<HTMLElement>("[data-repo-register]");
    if (register) {
      const name = document.querySelector<HTMLInputElement>('#ps-register [data-field="name"]');
      if (name) name.value = register.dataset.repoRegister || "";
      return;
    }
    if (!item) return;
    const a = state.access.find((x) => x.repo === repo && x.catalog_id === catalog);
    const e = state.policies.find((p) => p.catalog_id === catalog);
    if (t.closest("[data-repo-review]")) {
      if (a && e) review(item, a, e);
      return;
    }
    if (t.closest("[data-repo-cancel]")) {
      const box = t.closest<HTMLElement>(".ps-review");
      if (box) box.hidden = true;
      reviewed = null;
      return;
    }
    if (t.closest("[data-repo-confirm]")) {
      const r = reviewed;
      if (!r) return;
      reviewed = null;
      try {
        await fetchJSON("POST", `/api/proxy-secrets/${encodeURIComponent(catalog)}/repo-grants`, {
          repo: r.access.repo,
          expires_at: r.form.until.toISOString(),
          approval: r.form.approval,
          review_digest: r.access.review_digest,
        });
        say(`Granted ${r.access.catalog_name} to ${r.access.repo}.`);
      } catch (err) {
        say(`Not granted: ${errText(err)}`, true);
      }
      await after();
      return;
    }
    const revoke = t.closest<HTMLElement>("[data-repo-revoke]");
    if (revoke) {
      const principal = a && aliasGrants(a).find((g) => g.id === revoke.dataset.repoRevoke)?.principal;
      item.querySelector("[data-revoke-review]")?.remove();
      const box = document.createElement("div");
      box.className = "ps-review";
      box.dataset.revokeReview = "";
      box.innerHTML = `<p>Ends the grant of <b>${esc(item.dataset.secret)}</b> to <b>${esc(principal || repo)}</b> for every run that matches that name. Other grants still apply. ${esc(enforcementText(e?.max_lease_seconds ?? 3600))}</p>
<div class="form-actions"><button type="button" class="btn danger sm" data-repo-revoke-confirm="${esc(revoke.dataset.repoRevoke)}">Confirm revoke</button> <button type="button" class="btn ghost sm" data-repo-revoke-cancel>Back</button></div>`;
      item.appendChild(box);
      return;
    }
    if (t.closest("[data-repo-revoke-cancel]")) {
      t.closest(".ps-review")?.remove();
      return;
    }
    const confirm = t.closest<HTMLElement>("[data-repo-revoke-confirm]");
    if (confirm) {
      try {
        await fetchJSON("DELETE", `/api/proxy-secrets/${encodeURIComponent(catalog)}/repo-grants/${encodeURIComponent(confirm.dataset.repoRevokeConfirm || "")}`);
        say(`Revoked the grant of ${item.dataset.secret} to ${repo}.`);
      } catch (err) {
        say(`Not revoked: ${errText(err)}`, true);
      }
      await after();
    }
  });
  window.addEventListener("pageshow", (ev) => {
    if ((ev as PageTransitionEvent).persisted) void reload();
  });
  void reload().then(() => {
    // The section had no height when the browser looked for #repos.
    if (location.hash === "#repos") root.scrollIntoView();
  });
  return { reload };
}
