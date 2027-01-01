// Workflow visual/JSON editor page (/workflows/{id}).

import { setLinkedText } from "./lib/linktext";
import { mountPDWAccess, rereadPDWAccess } from "./lib/pdwaccess";

interface ProjectRoute {
  slug?: string;
  directory: string;
  keys: string[];
}

interface TreeSource {
  directory: string;
  path: string;
}

interface ProjectConfig {
  mode: string;
  directory?: string;
  modelGroup?: string; // match: a model group's token, instead of provider, model, thinking and serviceTier
  provider?: string;
  model?: string;
  thinking?: string;
  serviceTier?: string;
  instructions?: string;
  routes?: ProjectRoute[];
  treeSource?: TreeSource;
  [key: string]: unknown;
}

interface AgentConfig {
  modelGroup?: string; // a model group's token, instead of provider, model, thinking and serviceTier
  provider?: string;
  model?: string;
  thinking?: string;
  serviceTier?: string;
  instructions?: string;
  [key: string]: unknown;
}

interface EmailFilter {
  from?: string[];
  to?: string;
  subject?: string;
  words?: string;
  without?: string;
  attachment?: boolean;
  replies?: string;
  [key: string]: unknown;
}

interface VoiceMemoFilter {
  title?: string;
  words?: string;
  without?: string;
  [key: string]: string | undefined;
}

interface WorkflowStep {
  id: string;
  kind: "step" | "gate" | "signoff";
  title: string;
  instructions: string;
  requireHumanSignoff?: boolean;
  [key: string]: unknown;
}

// What a V2 workflow's run containers ask for; a part left out takes the pool scheduler's default.
interface ContainerResources {
  cpus?: number;
  memoryMB?: number;
  diskGB?: number;
}

interface WorkflowDefinition {
  trigger: string;
  apiTrigger?: boolean;
  priority?: string;
  // "v2": every run in its own container (finder, orchestrator, sub-agents); absent or "v1": the host's Paseo.
  runtime?: string;
  // A V2 workflow's sign-off policy: "" or "risk" (the default), "none" or "always".
  signoff?: string;
  // A V2 workflow's PDW access its runs ask for: "" (read, the default), "read", "write" or "none" (opted out); granted on its own.
  pdw?: string;
  // The size of a V2 workflow's run containers.
  resources?: ContainerResources;
  host?: string;
  project: ProjectConfig;
  orchestrator: AgentConfig;
  steps: WorkflowStep[];
  email?: EmailFilter;
  voiceMemo?: VoiceMemoFilter;
  [key: string]: unknown;
}

interface WorkflowRecord {
  id: string;
  name: string;
  description: string;
  version: number;
  variantOf?: string;
  variantOfName?: string;
  definition: WorkflowDefinition;
}

interface RepoInfo {
  project?: string;
  directory: string;
  hosts: string[];
}

interface RecentEmail {
  name?: string;
  from: string;
  to?: string[];
  subject?: string;
  body?: string;
  bulk?: boolean;
  verified?: boolean;
  attachments?: unknown[];
}

interface OtherEmailWorkflow {
  name: string;
  definition: { email?: EmailFilter };
}

interface APIKeyInfo {
  id: string;
  name: string;
  prefix: string;
  createdAt: string;
  lastUsedAt?: string | null;
  revokedAt?: string | null;
}

interface RevealedAPIKey {
  id: string;
  name: string;
  key: string;
}

interface ModelGroup {
  token: string;
  name: string;
  token_aliases?: string[]; // tokens it had before, which still name it
}

interface WorkflowEditorData {
  workflow: WorkflowRecord;
  repos: RepoInfo[];
  hosts: string[];
  emailOn: boolean;
  mailbox: string;
  emails: RecentEmail[];
  others: OtherEmailWorkflow[];
  providers: string[];
  modelGroups: ModelGroup[] | null;
  apiKeys: APIKeyInfo[] | null;
  resourceDefaults: Required<ContainerResources>;
}

const dataEl = document.getElementById("workflow-editor-data");
const data = JSON.parse(dataEl?.textContent || "{}") as WorkflowEditorData;

const saved: WorkflowRecord = data.workflow;
// the repositories the account's hosts reported: a fixed project is picked from those on the workflow's host
const allRepos: RepoInfo[] = data.repos || [];
const hosts: string[] = data.hosts || [];
// email triggers: the mailbox, its recent email (the preview matches it), and the other workflows email starts
const emailOn: boolean = !!data.emailOn;
const mailbox: string = data.mailbox || "";
const recentEmail: RecentEmail[] = data.emails || [];
const otherEmailWorkflows: OtherEmailWorkflow[] = data.others || [];
const providers: string[] = data.providers || []; // workflow.Providers: each runs its agents without asking
let apiKeys: APIKeyInfo[] = data.apiKeys || [];
let revealedAPIKey: RevealedAPIKey | null = null;
let apiKeyNotice = "";
let typingDir = false; // "Another directory…" chosen: the directory is typed

const repoLabel = (r: RepoInfo): string => `${r.project || r.directory.split("/").pop()} · ${r.directory}`;
let wf: WorkflowRecord = structuredClone(saved);
let sel = "__trigger";
let json = false;
let dirty = false;

const $ = <T extends Element = HTMLElement>(s: string, el: ParentNode = document): T | null => el.querySelector<T>(s);
const $$ = <T extends Element = HTMLElement>(s: string, el: ParentNode = document): T[] => [...el.querySelectorAll<T>(s)];
const escMap: Record<string, string> = { "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" };
const esc = (s: unknown): string => String(s ?? "").replace(/[&<>"']/g, (c) => escMap[c] ?? c);
const vars = (s: string): string =>
  esc(s).replace(/\{\{(input|repo|branch|run|[a-z][a-z0-9_]*_model)\}\}/g, (m) => `<span class="var">${m}</span>`);

// V is a variable as instructions write it ({{input}}).
const V = (n: string): string => "{{" + n + "}}";

function modelTokenChips(groups: ModelGroup[]): string {
  return `<div class="model-token-chips" data-model-token-chips><p class="meta">Model groups · <button type="button" class="btn sm" data-model-groups-open>Edit groups</button></p><div class="vars">${groups.map((g) => `<button type="button" data-var="${esc(V(g.token))}" title="${esc(g.name)}">${esc(V(g.token))}</button>`).join("")}</div></div>`;
}

// modelGroups are the account's model groups: as the group editor on this page last read them, else as
// the page came with them.
function modelGroups(): ModelGroup[] {
  const live = (window.modelGroups?.groups() as ModelGroup[] | undefined) || [];
  return live.length ? live : data.modelGroups || [];
}

// agentModel is what an agent starts on, in words.
function groupNamed(token: string, groups: ModelGroup[]): ModelGroup | undefined {
  return groups.find((g) => g.token === token || g.token_aliases?.includes(token));
}

function agentModel(o: AgentConfig, groups: ModelGroup[]): string {
  if (o.modelGroup) return `model group ${groupNamed(o.modelGroup, groups)?.name || o.modelGroup}`;
  return [o.provider, o.model, o.thinking, o.serviceTier].filter(Boolean).join(" · ");
}

// setAgentModel puts an agent on the model group token, or with "" back on a fixed model: one replaces
// the other.
function setAgentModel(o: AgentConfig, token: string): void {
  delete o.modelGroup;
  delete o.model;
  delete o.thinking;
  delete o.serviceTier;
  o.provider = token ? "" : "claude";
  if (token) o.modelGroup = token;
}

// agentModelSelect chooses between a fixed model and each model group.
function agentModelSelect(o: AgentConfig, pre: string, groups: ModelGroup[]): string {
  const list: [string, string][] = [["", "A fixed model"], ...groups.map((g): [string, string] => [g.token, `Model group: ${g.name}`])];
  const chosen = o.modelGroup && groupNamed(o.modelGroup, groups);
  if (o.modelGroup && !chosen) list.push([o.modelGroup, `${o.modelGroup} (no such group)`]);
  return `<label>Runs on</label><select data-agent-model="${pre}">${opts(list, chosen ? chosen.token : o.modelGroup || "")}</select>${
    o.modelGroup
      ? `<p class="hint">Each time it starts, it gets the group's best model with quota on the run's host. With none, the run waits and starts by itself when quota returns. <button type="button" class="btn sm" data-model-groups-open>Edit groups</button></p>`
      : ""
  }`;
}

const KIND: Record<string, string> = { step: "Step", gate: "Gate", signoff: "Sign-off" };
const KIND_DESC: Record<string, string> = {
  step: "Instructions to the orchestrator. It moves on when it decides the step is done.",
  gate: "Instructions for deciding whether to move on or send the work back.",
  signoff: "The orchestrator may write Zach a note and wait for his reply.",
};
const THINKING = ["", "low", "medium", "high", "xhigh", "max"];
// codex speeds: Paseo's service_tier feature, set when the agent is made and kept for every turn
const TIERS: [string, string][] = [
  ["", "Normal"],
  ["priority", "Fast"],
  ["ultrafast", "Ultrafast"],
];
const isCodex = (o: AgentConfig): boolean => (o.provider || "").trim() === "codex";
const opts = (list: [string, string][], cur: string): string =>
  list.map(([v, l]) => `<option value="${esc(v)}"${v === cur ? " selected" : ""}>${esc(l)}</option>`).join("");
/** The PDW access a V2 workflow's runs ask for: naming none follows PDW settings, read never does. */
const pdwOpts = (pdw: string | undefined): string =>
  opts(
    [
      ["", "Default (as PDW settings say)"],
      ["read", "Read-only"],
      ["write", "Read and write"],
      ["none", "No PDW"],
    ],
    pdw || "",
  );
const tierSelect = (o: AgentConfig): string =>
  isCodex(o) ? opts(TIERS, o.serviceTier || "") : `<option value="">codex only</option>`;

const RESOURCES: { key: keyof ContainerResources; label: string; min: number; step: string }[] = [
  { key: "cpus", label: "CPUs", min: 0.25, step: "any" },
  { key: "memoryMB", label: "Memory (MB)", min: 512, step: "1" },
  { key: "diskGB", label: "Disk (GB)", min: 1, step: "1" },
];

function resourceFields(r: ContainerResources | undefined, defaults: Required<ContainerResources>): string {
  return `<div class="fields" id="container-resources" style="row-gap:.6rem">${RESOURCES.map(
    (f) =>
      `<div><label for="resource-${f.key}">${f.label}</label><input id="resource-${f.key}" data-r="${f.key}" type="number" min="${f.min}" step="${f.step}" value="${esc(r?.[f.key])}" placeholder="${esc(defaults[f.key])} (default)"></div>`,
  ).join("")}</div>`;
}

// setResource keeps value for one part of d's resources; blank drops it, and the last one dropped
// drops resources, so a workflow on the defaults saves none.
function setResource(d: { resources?: ContainerResources }, key: keyof ContainerResources, value: string): void {
  const r = { ...d.resources };
  if (value.trim() === "") delete r[key];
  else r[key] = Number(value);
  if (Object.keys(r).length) d.resources = r;
  else delete d.resources;
}

const err = (m: string): void => {
  const e = $("#error");
  if (!e) return;
  e.hidden = !m;
  e.textContent = m || "";
};
const def = (): WorkflowDefinition => wf.definition;

function markDirty(re: boolean): void {
  dirty = true;
  const saveBtn = $<HTMLButtonElement>("#save");
  const discardBtn = $<HTMLButtonElement>("#discard");
  const savedEl = $("#saved");
  if (saveBtn) saveBtn.disabled = false;
  if (discardBtn) discardBtn.disabled = false;
  if (savedEl) {
    savedEl.textContent = "Unsaved changes";
    savedEl.style.color = "var(--orange)";
  }
  if (re) render();
}

function head(): void {
  const nameEl = $<HTMLInputElement>("#wf-name");
  const descEl = $<HTMLInputElement>("#wf-desc");
  const savedEl = $("#saved");
  const saveBtn = $<HTMLButtonElement>("#save");
  const discardBtn = $<HTMLButtonElement>("#discard");
  if (nameEl) nameEl.value = wf.name;
  if (descEl) descEl.value = wf.description;
  if (savedEl) {
    savedEl.textContent = dirty ? "Unsaved changes" : `v${wf.version} · saved`;
    savedEl.style.color = dirty ? "var(--orange)" : "";
  }
  if (saveBtn) saveBtn.disabled = !dirty;
  if (discardBtn) discardBtn.disabled = !dirty;
  $("#v-vis")?.classList.toggle("on", !json);
  $("#v-json")?.classList.toggle("on", json);
}

function fixedCards(): string {
  const d = def();
  const p = d.project;
  const o = d.orchestrator;
  const card = (id: string, kind: string, ttl: string, body: string): string =>
    `<div class="node fixed click${sel === id ? " sel" : ""}" data-id="${id}"><div class="nh"><div><div class="kind">${kind}</div><div class="ttl">${ttl}</div></div></div><div class="nb">${body}</div></div>`;
  return (
    card(
      "__trigger",
      "Trigger",
      (d.trigger === "task"
        ? "Task in Intelligence"
        : d.trigger === "email"
          ? "Email"
          : d.trigger === "voice_memo"
            ? "Voice memo"
            : "By hand") + (d.apiTrigger ? " + API" : ""),
      (d.trigger === "task"
        ? "A task submitted on the Workflows page. It becomes " + V("input") + "."
        : d.trigger === "email"
          ? esc(emailSummary(d.email)) +
            (mailbox ? ` to <b>${esc(mailbox)}</b>` : "") +
            ". The email becomes " +
            V("input") +
            "."
          : d.trigger === "voice_memo"
            ? "A new PDW recording matching the filter. The first 1000 transcript characters become " +
              V("input") +
              " with instructions for fetching the full transcript."
            : "Someone presses Run and types what it should do.") +
        (d.apiTrigger ? " Also starts via <code>POST /api/workflow-api/runs</code>." : "") +
        (isV2(d)
          ? ` Runs in its own V2 container on <b class="mono">${esc(d.host || "any container host")}</b>.`
          : ` Runs on <b class="mono">${esc(d.host || "no host yet")}</b>.`) +
        ` Priority: <b>${esc(d.priority || "automatic (" + (d.trigger === "email" || d.trigger === "voice_memo" ? "immediate" : "normal") + ")")}</b>.`,
    ) +
    `<div class="link"></div>` +
    card(
      "__project",
      "Before the orchestrator",
      "Find the project",
      p.mode === "fixed"
        ? `Always ${esc(allRepos.find((r) => r.directory === p.directory)?.project || "")} <span class="mono">${esc(p.directory)}</span>.`
        : p.mode === "map"
          ? `Mapped from input keys (${(p.routes || []).length} ${(p.routes || []).length === 1 ? "route" : "routes"}${p.treeSource?.directory ? " · Git-verified tree" : ""}). Fails closed on unmapped or mixed keys.`
          : `An agent (${esc(agentModel(p, modelGroups()))}) picks one of the host's repositories, or none. Then the worktree is made.`,
    ) +
    `<div class="link"></div>` +
    card(
      "__orch",
      "In the worktree",
      "Orchestrator",
      `Runs on ${esc(agentModel(o, modelGroups()))}. ` +
        "Does no work itself: it gets the steps one at a time, starts sub-agents, and decides when to move on.",
    ) +
    `<div class="link"><button class="add" data-insert="0" title="Add a step here">+</button></div>`
  );
}

function stepCards(): string {
  return (
    def()
      .steps.map(
        (s, i) => `<div class="node click k-${s.kind}${sel === s.id ? " sel" : ""}" data-id="${esc(s.id)}" draggable="true">
      <div class="nh"><span class="grip" title="Drag to reorder">⋮⋮</span><div style="min-width:0"><div class="kind">${KIND[s.kind] || s.kind} ${i + 1}</div><div class="ttl">${esc(s.title)}</div></div>
      <span class="grow-r"><button class="btn ghost sm" data-del="${esc(s.id)}" title="Remove">✕</button></span></div>
      <div class="nb"><div class="instr">${vars(s.instructions)}</div></div></div>
    ${i < def().steps.length - 1 ? `<div class="link"><button class="add" data-insert="${i + 1}" title="Add a step here">+</button></div>` : ""}`,
      )
      .join("") +
    `<p class="hint" style="margin:.8rem 0 0 .2rem">After the last step, <code>next</code> finishes the run.</p>
    <div style="margin-top:.6rem;display:flex;gap:.4rem">${Object.keys(KIND)
      .map((k) => `<button class="btn sm ghost" data-append="${k}">+ ${KIND[k]}</button>`)
      .join("")}</div>`
  );
}

// repoPicker is the repositories as a dropdown, with the one saved (if no host reports it) and
// "Another directory…", which shows a field to type it.
// isV2 says whether the workflow's runs run in V2 run containers (runtime "v2").
function isV2(d: WorkflowDefinition): boolean {
  return d.runtime === "v2" || d.runtime === "container";
}

function repoPicker(p: ProjectConfig): string {
  if (isV2(def())) {
    return `<label>The repository's URL</label><input data-p="directory" value="${esc(p.directory)}" placeholder="https://github.com/owner/repo">
    <p class="hint">A V2 run clones it in its own container, on the run's branch.</p>`;
  }
  const host = def().host ?? "";
  const repos = allRepos.filter((r) => r.hosts.includes(host));
  const known = repos.some((r) => r.directory === p.directory);
  const other = typingDir || Boolean(p.directory && !known);
  const options: [string, string][] = repos.map((r) => [r.directory, repoLabel(r)]);
  if (!repos.length) {
    return `<label>Its main checkout on the host</label><input data-p="directory" value="${esc(p.directory)}" placeholder="/path/to/the/repository">
    <p class="hint">${esc(host || "This workflow's host")} has not reported a repository yet: type its directory.</p>`;
  }
  return `<label>The repository</label><select id="repo-pick">
      ${!p.directory && !other ? `<option value="" selected disabled>Pick a repository</option>` : ""}
      ${opts(options, other ? "" : p.directory || "")}<option value="__other"${other ? " selected" : ""}>Another directory…</option></select>
    ${other ? `<label>Its main checkout on the host</label><input data-p="directory" value="${esc(p.directory)}" placeholder="/path/to/the/repository">` : ""}
    <p class="hint">The repositories ${esc(host)} reported. Each run makes a worktree of it there.</p>`;
}

// projectRoutesPanel edits project.routes and optional Git treeSource for mode: "map".
function projectRoutesPanel(p: ProjectConfig): string {
  const routes = Array.isArray(p.routes) ? p.routes : [];
  const ts = p.treeSource || { directory: "", path: "" };
  const host = def().host ?? "";
  // A V2 run clones its route's repository in its own container: a route names its URL, not a
  // host's directory. Its Git outline, if any, is a checkout on any host of the account's, read
  // there before the run starts; it never reaches the container.
  const v2 = isV2(def());
  const hostRepos = v2 ? allRepos : allRepos.filter((r) => r.hosts.includes(host));
  const dl = `<datalist id="host-repos-list">${hostRepos.map((r) => `<option value="${esc(r.directory)}">${esc(repoLabel(r))}</option>`).join("")}</datalist>`;
  const dirField = v2
    ? (rt: ProjectRoute, i: number) => `<label>The repository's URL</label>
      <input class="mono" data-route-i="${i}" data-route-f="directory" value="${esc(rt.directory || "")}" placeholder="https://github.com/owner/repo">`
    : (rt: ProjectRoute, i: number) => `<label>Repository directory on host</label>
      <input class="mono" data-route-i="${i}" data-route-f="directory" value="${esc(rt.directory || "")}" placeholder="/path/to/repo" list="host-repos-list">`;
  const rows = routes
    .map(
      (rt, i) => `<div style="border:1px solid var(--line);border-radius:var(--radius);padding:.6rem .7rem;margin-top:.55rem;background:var(--bg-subtle)" data-route-card="${i}">
      <div style="display:flex;align-items:center;gap:.4rem;margin-bottom:.35rem">
        <b style="font-size:12.5px">Route ${i + 1}</b>
        <span class="grow"></span>
        <button type="button" class="btn ghost sm" data-route-del="${i}" title="Remove route">✕</button>
      </div>
      <label style="margin-top:.2rem">Repository label (optional)</label>
      <input data-route-i="${i}" data-route-f="slug" value="${esc(rt.slug || "")}" placeholder="org/repo">
      ${dirField(rt, i)}
      <label>Keys (comma or newline separated)</label>
      <textarea class="mono" data-route-i="${i}" data-route-f="keys" style="min-height:4rem;font-size:12px" placeholder="key-uuid-1, key-uuid-2">${esc((rt.keys || []).join(", "))}</textarea>
    </div>`,
    )
    .join("");
  const treeHint = v2
    ? `When set, runs must include <code>contract_tree</code> and <code>outline_commit_sha</code>. Before a V2 run starts, Intelligence reads the outline on a host of yours with this checkout (the workflow's host when it has one), checks that it matches the current tip of origin's default branch, verifies every node and parent link, and pins the repository the tree routes to on the run. The outline and its checkout never reach the run's container. A run that waits on others is routed when it is released. When unset, only direct keys in <code>routes</code> match. Two spellings of one repository are one repository.`
    : `When set, runs must include <code>contract_tree</code> and <code>outline_commit_sha</code>; Intelligence checks via the host (without changing the checkout; refreshes the origin tracking ref) that the outline at <code>outline_commit_sha</code> matches the current tip of origin's default branch and verifies every node and parent link before routing. When unset, only direct keys in <code>routes</code> match (no hierarchy is trusted).`;
  const treeBox = `<div style="border:1px solid var(--line);border-radius:var(--radius);padding:.6rem .7rem;margin-top:.7rem;background:var(--bg-subtle)" id="tree-source-box">
      <b style="font-size:12.5px">Git tree verification (optional)</b>
      <label style="margin-top:.35rem">${v2 ? "Outline repository directory on a host" : "Outline repository directory on host"}</label>
      <input class="mono" data-ts="directory" value="${esc(ts.directory || "")}" placeholder="/path/to/demo-contracts" list="host-repos-list">
      <label>Outline file path (repo-relative)</label>
      <input class="mono" data-ts="path" value="${esc(ts.path || "")}" placeholder="outliner/outline.md">
      <p class="hint">${treeHint}</p>
    </div>`;
  return `${dl}${rows || `<p class="hint">No routes yet. Add at least one route below.</p>`}
    <div style="margin-top:.6rem"><button type="button" class="btn sm" id="add-project-route">+ Add route</button></div>
    ${treeBox}
    <p class="hint">Refuses unmapped keys, multi-repository batches, unverified ancestor chains, and caller-supplied repository fields (HTTP 400) before creating a run.</p>`;
}

// --- email triggers: the filter (as workflow.EmailFilter), and a preview against recent email ---
function emailSummary(f: EmailFilter | undefined): string {
  if (!f) return "Email";
  const p: string[] = [];
  if (f.from?.length) p.push("from " + f.from.join(", "));
  if (f.to) p.push("to " + f.to);
  if (f.subject) p.push(`subject has “${f.subject}”`);
  if (f.words) p.push(`has “${f.words}”`);
  if (f.without) p.push(`without “${f.without}”`);
  if (f.attachment) p.push("with an attachment");
  return "Email " + (p.join(", ") || "(nothing chosen yet)");
}

const lower = (s: unknown): string => String(s || "").trim().toLowerCase();
const senders = (f: EmailFilter): string[] => (f.from || []).map(lower).filter(Boolean);

// matchEmail is workflow.EmailFilter.Match, and a newsletter never starts a run
function matchEmail(f: EmailFilter | undefined, m: RecentEmail): [boolean, string] {
  if (!f) return [false, "choose a sender, a To address or words"];
  const has = (h: unknown, n: string): boolean => String(h || "").toLowerCase().includes(n.toLowerCase());
  const from = lower(m.from);
  const list = senders(f);
  const dom = from.slice(from.lastIndexOf("@"));
  if (m.bulk) return [false, "a newsletter: never starts a run"];
  if (list.length && !list.includes(from) && !list.includes(dom)) return [false, "not from these senders"];
  if (list.length && !m.verified) return [false, "forged sender: Gmail could not verify it"];
  if (lower(f.to) && !(m.to || []).includes(lower(f.to))) return [false, "not sent to " + lower(f.to)];
  if (f.subject?.trim() && !has(m.subject, f.subject.trim())) return [false, `subject doesn't have “${f.subject.trim()}”`];
  if (f.words?.trim() && !has((m.subject || "") + "\n" + (m.body || ""), f.words.trim())) {
    return [false, `doesn't have “${f.words.trim()}”`];
  }
  if (f.without?.trim() && has((m.subject || "") + "\n" + (m.body || ""), f.without.trim())) {
    return [false, `has “${f.without.trim()}”`];
  }
  if (f.attachment && !(m.attachments || []).length) return [false, "no attachment"];
  if (!list.length && !lower(f.to) && !f.subject?.trim() && !f.words?.trim()) {
    return [false, "choose a sender, a To address or words"];
  }
  return [true, ""];
}

// score is workflow.EmailFilter.Score: the higher starts when two match
function score(f: EmailFilter | undefined, m: RecentEmail): number {
  if (!f) return 0;
  const n = [senders(f).length, lower(f.to), f.subject?.trim(), f.words?.trim(), f.without?.trim(), f.attachment].filter(
    Boolean,
  ).length;
  return n + (senders(f).includes(lower(m.from)) ? 1 : 0);
}

let showAll = false;
function previewHTML(f: EmailFilter | undefined): string {
  if (!emailOn) {
    return `<p class="hint">Email triggers are off on this server: it needs GOOGLE_OAUTH_CLIENT_JSON and CONNECTIONS_KEY.</p>`;
  }
  if (!mailbox) {
    return `<p class="hint">No mailbox is connected yet. <a href="/workflows/email">Connect Gmail</a>, and its last 30 days of email show here.</p>`;
  }
  if (!recentEmail.length) return `<p class="hint">No email from ${esc(mailbox)} yet.</p>`;
  const rows = recentEmail.map((m) => {
    const [ok, why] = matchEmail(f, m);
    const other = ok
      ? otherEmailWorkflows.find((o) => matchEmail(o.definition.email, m)[0])
      : undefined;
    let clash = "";
    if (other) {
      const mine = score(f, m);
      const theirs = score(other.definition.email, m);
      clash =
        mine > theirs
          ? `also matches “${esc(other.name)}”; this one is narrower, so it starts`
          : mine < theirs
            ? `goes to “${esc(other.name)}”, which is narrower`
            : `also matches “${esc(other.name)}”: add a field to tell them apart`;
    }
    return { m, ok: ok && !(other && score(f, m) < score(other.definition.email, m)), why, clash };
  });
  const n = rows.filter((r) => r.ok).length;
  const list = rows
    .filter((r) => showAll || r.ok || r.clash)
    .slice(0, 60)
    .map(
      ({ m, ok, why, clash }) => `<li class="${ok ? "" : "no"}">
      <span class="ic">${ok ? "✓" : "–"}</span><div style="min-width:0"><div><b>${esc(m.name || m.from)}</b> <span class="meta">${esc(m.from)}</span></div>
      <div class="subj">${esc(m.subject || "(no subject)")}${(m.attachments || []).length ? " 📎" : ""}</div>
      ${!ok && why ? `<div class="meta">${esc(why)}</div>` : ""}${clash ? `<div style="color:var(--orange)">${clash}</div>` : ""}</div></li>`,
    )
    .join("");
  return `<div class="preview"><div class="ph"><b>${n} ${n === 1 ? "email matches" : "emails match"}</b><span class="meta">of ${recentEmail.length} recent</span>
      <span class="grow"></span><a href="#" id="preview-all">${showAll ? "Only matches" : "Show all"}</a></div>
    <ul>${list || `<li class="no"><span></span><span class="meta">None of the recent email matches.</span></li>`}</ul></div>
    <p class="hint">Recent email to ${esc(mailbox)}, matched as you type. Replies in a run's thread go to that run instead.</p>`;
}

function voiceMemoPanel(f: VoiceMemoFilter = {}): string {
  const statusHTML = $("#voice-poll-status")?.innerHTML ?? "";
  return `${statusHTML}<p class="hint">Matches every field, ignoring case. Leave all fields empty for every new recording. Most filled fields wins; ties use the oldest workflow. Only the first 1000 transcript characters enter a run.</p>${(
    [
      ["title", "Title contains"],
      ["words", "Title or transcript contains"],
      ["without", "Does not contain"],
    ] as const
  )
    .map(([k, l]) => `<label>${l}</label><input data-vm="${k}" value="${esc(f[k] || "")}">`)
    .join("")}`;
}

function emailPanel(f: EmailFilter): string {
  return `${mailbox ? `<p class="hint">Email to <b>${esc(mailbox)}</b> that matches every field you fill in starts a run.</p>` : ""}
    <label>From</label><input data-e="from" value="${esc((f.from || []).join(", "))}" placeholder="christina@example.com, @example.org">
    <p class="hint">Any of these, separated by commas. <code>@domain</code> is anyone there. Forged senders never match.</p>
    <label>To</label><input data-e="to" value="${esc(f.to || "")}" placeholder="bot+receipts@example.com">
    <p class="hint">An address with a <code>+tag</code> lets you choose this workflow when you send.</p>
    <div class="fields">
      <div><label>Subject has</label><input data-e="subject" value="${esc(f.subject || "")}"></div>
      <div><label>Has the words</label><input data-e="words" value="${esc(f.words || "")}"></div>
      <div><label>Doesn't have</label><input data-e="without" value="${esc(f.without || "")}"></div></div>
    <label class="check" style="margin-top:.8rem"><input type="checkbox" data-e="attachment"${f.attachment ? " checked" : ""}> Has an attachment</label>
    <label>Replies in the same thread</label><select data-e="replies">${opts(
      [
        ["run", "go to the run the thread started"],
        ["new", "start a new run"],
        ["ignore", "are ignored"],
      ],
      f.replies || "run",
    )}</select>
    <p class="hint">When the run asks you a question, your emailed reply is the answer. A reply after the run is over starts a new run.</p>
    <label>Which email this takes</label><div id="preview">${previewHTML(f)}</div>`;
}

function apiKeysPanel(enabled: boolean): string {
  const fmtTime = (iso: string | null | undefined): string => (iso ? esc(new Date(iso).toLocaleString()) : "never");
  const rows = apiKeys.length
    ? apiKeys
        .map(
          (k) => `<li data-api-key-id="${esc(k.id)}" style="padding:.55rem 0;border-top:1px solid var(--line);display:flex;flex-direction:column;gap:.2rem">
    <div style="display:flex;align-items:center;gap:.45rem;flex-wrap:wrap">
      <b>${esc(k.name)}</b>
      ${k.revokedAt ? `<span class="badge">revoked</span>` : `<span class="status st-done">active</span>`}
      <span class="grow"></span>
      ${k.revokedAt ? "" : `<button type="button" class="btn ghost sm" data-revoke-api-key="${esc(k.id)}">Revoke</button>`}
    </div>
    <div class="meta" style="display:flex;flex-wrap:wrap;gap:.2rem .7rem">
      <span class="mono">${esc(k.prefix)}…</span>
      <span>Created ${fmtTime(k.createdAt)}</span>
      <span>Last used ${fmtTime(k.lastUsedAt)}</span>
      ${k.revokedAt ? `<span>Revoked ${fmtTime(k.revokedAt)}</span>` : ""}
    </div>
  </li>`,
        )
        .join("")
    : `<li class="meta" style="padding:.4rem 0">No API keys yet.</li>`;
  const reveal = revealedAPIKey
    ? `<div class="banner note" id="api-key-reveal" style="margin:.7rem 0">
    <p style="margin:0 0 .4rem"><b>Copy this API key now</b> — it will not be shown again.</p>
    <div style="display:flex;gap:.4rem;align-items:center;flex-wrap:wrap">
      <input type="text" class="mono" id="api-key-secret" readonly value="${esc(revealedAPIKey.key)}" style="flex:1;min-width:12rem">
      <button type="button" class="btn sm" id="api-key-copy">Copy</button>
      <button type="button" class="btn sm ghost" id="api-key-hide">Done — hide key</button>
    </div>
  </div>`
    : "";
  const stateNote = enabled
    ? !saved.definition.apiTrigger
      ? `<p class="banner note">Save the workflow to enable API triggering for these keys.</p>`
      : ""
    : `<p class="banner note">API triggering is disabled for this workflow. New runs and retries are refused (403); existing runs remain readable and controllable until their key is revoked.</p>`;
  return `<div style="margin-top:1rem;padding-top:.8rem;border-top:1px solid var(--line)" id="api-keys-section">
    <h3 style="margin:0 0 .35rem;font-size:.95rem">API keys</h3>
    <p class="hint" style="margin-top:0">Trigger with <code>POST ${esc(location.origin)}/api/workflow-api/runs</code> and <code>Authorization: Bearer &lt;key&gt;</code>. Each key is scoped to this workflow only.</p>
    ${stateNote}${reveal}
    ${
      enabled
        ? `<div style="display:flex;gap:.4rem;align-items:center;margin:.6rem 0">
      <input type="text" id="api-key-name" placeholder="Key name (e.g. ci-prod)" maxlength="100" style="flex:1;min-width:0">
      <button type="button" class="btn sm primary" id="api-key-create">Issue key</button>
    </div>`
        : ""
    }
    ${apiKeyNotice ? `<p class="meta" id="api-key-status">${esc(apiKeyNotice)}</p>` : `<p class="meta" id="api-key-status" hidden></p>`}
    <ul style="list-style:none;margin:.4rem 0 0;padding:0">${rows}</ul>
  </div>`;
}

function inspector(): string {
  const d = def();
  const chips = `<div class="vars">${["input", "repo", "branch", "run"]
    .map(V)
    .map((v) => `<button type="button" data-var="${v}">${v}</button>`)
    .join("")}</div>`;
  const agentFields = (o: AgentConfig, pre: string): string => {
    const ag = (o.provider || "").trim() === "antigravity";
    const choose = agentModelSelect(o, pre, modelGroups());
    if (o.modelGroup) return choose;
    return `${choose}<div class="fields">
      <div><label>Provider</label><input data-${pre}="provider" value="${esc(o.provider)}" list="providers"></div>
      <div><label>Model</label><input data-${pre}="model" value="${esc(o.model)}" placeholder="provider default"></div>
      <div><label>Thinking</label><select data-${pre}="thinking"${ag ? " disabled" : ""}>${ag ? `<option value="">in model ID</option>` : opts(THINKING.map((t) => [t, t || "default"]), o.thinking || "")}</select></div>
      <div><label>Speed</label><select data-${pre}="serviceTier"${isCodex(o) ? "" : " disabled"} title="Codex service tier. Faster tiers use more of the plan.">${tierSelect(o)}</select></div></div>
      <datalist id="providers">${providers.map((p) => `<option>${esc(p)}</option>`).join("")}</datalist>`;
  };
  const panel = (ttl: string, sub: string, body: string): string =>
    `<div class="card-head"><h2>${ttl}</h2>${sub ? `<span class="meta grow">${sub}</span>` : ""}</div><div class="card-body">${body}</div>`;
  if (sel === "__trigger") {
    const hostOpts: [string, string][] = hosts.map((h) => [h, h]);
    if (d.host && !hosts.includes(d.host)) hostOpts.push([d.host, d.host + " (not in this account)"]);
    if (isV2(d)) hostOpts.unshift(["", "Any container host of the pool"]);
    return panel(
      "Trigger",
      "",
      `<label>Starts when</label><select data-d="trigger">${opts(
        [
          ["task", "A task is submitted on the Workflows page"],
          ["manual", "Someone presses Run"],
          ["email", "An email arrives"],
          ["voice_memo", "A voice memo is transcribed in PDW"],
        ],
        d.trigger,
      )}</select>
    ${d.trigger === "email" ? emailPanel(d.email || {}) : d.trigger === "voice_memo" ? voiceMemoPanel(d.voiceMemo) : `<p class="hint">What was submitted is ${V("input")} in the instructions.</p>`}
    <label style="display:flex;align-items:center;gap:.45rem;margin-top:.7rem;font-weight:500"><input type="checkbox" id="api-trigger-toggle"${d.apiTrigger ? " checked" : ""}> Allow triggering via API</label>
    <p class="hint">Works alongside the trigger above (task, manual, email or voice memo). Disabling stops new API starts and retries; existing runs remain readable until their key is revoked.</p>
    <label>Priority</label><select data-d="priority">${opts(
      [
        ["", "Automatic — follow the trigger"],
        ["normal", "Normal — wait for host capacity"],
        ["immediate", "Immediate — skip the queue"],
      ],
      d.priority || "",
    )}</select>
    <p class="hint">Automatic uses Immediate for email and voice memos, Normal otherwise. Immediate starts ahead of waiting runs, even when the host is busy. It can increase host load. Startup retries still wait for a ready host. Save to apply to future runs.</p>
    <label style="display:flex;align-items:center;gap:.45rem;margin-top:.7rem;font-weight:500"><input type="checkbox" id="runtime-v2-toggle"${isV2(d) ? " checked" : ""}> Run in a V2 container (runtime v2)</label>
    <p class="hint">Each run gets its own container on a container host of the pool, from the published runtime image, and its project finder, orchestrator and sub-agents all run in it, with model calls through the Agent API gateway. The host below pins it; leave it empty for any container host. The server must have WORKFLOW_CONTAINER_RUNTIME on. Off: runs use the host's Paseo (V1), which the server refuses with WORKFLOW_HOST_RUNTIME off.</p>
    ${
      isV2(d)
        ? `<label>Container size</label>
    ${resourceFields(d.resources, data.resourceDefaults)}
    <p class="hint">What each run's container gets; leave one blank for its default. 1024 MB is 1 GB. CPUs and memory are its limits, and a run waits until a host has all three free. A run no host of the pool could ever fit is refused when it starts. Save to apply to future runs.</p>
    <label>Sign-off</label><select data-d="signoff">${opts(
            [
              ["", "Risk — Zach signs off only risky changes"],
              ["none", "None — approve every sign-off step"],
              ["always", "Always — Zach signs off every run"],
            ],
            d.signoff || "",
          )}</select>
    <p class="hint">At a sign-off step, Risk reads the run's change: migrations, auth, session or crypto code, deploy config, dependencies, CI, AGENTS.md and files that decide what a public repository shows need Zach, as does anything the content check finds risky; the rest is approved automatically and the run goes on. A run waiting for Zach holds no room, and he gets one digest of them at most every 2 hours. A step's Require explicit browser sign-off approval always needs him.</p>
    <label>Runs ask for PDW</label><select data-d="pdw">${pdwOpts(d.pdw)}</select>
    <p class="hint">Saved with the workflow. By default a V2 workflow's runs get read-only PDW, or full access while <a href="/settings/pdw">PDW settings</a> gives it; Read-only keeps them read-only whatever is set there. Their agents read the start-here skill through it at startup. A run gets PDW only where PDW access below (or a broader grant) allows it.</p>
    ${isV2(saved.definition) ? `<div id="pdw-access"></div>` : `<p class="hint">Save this workflow as V2 to grant it PDW access.</p>`}`
        : ""
    }
    <label>Runs on</label><select data-d="host">${d.host || isV2(d) ? "" : `<option value="" selected disabled>Pick a host</option>`}${opts(hostOpts, d.host || "")}</select>
    <p class="hint">${isV2(d) ? "A V2 run's container goes on this host, or on any container host of the pool when none is picked." : "Every run of this workflow happens on this host: its project is found among the host's repositories, and its worktree and agents are made there."}</p>
    ${d.apiTrigger || apiKeys.length > 0 ? apiKeysPanel(!!d.apiTrigger) : ""}`,
    );
  }
  if (sel === "__project") {
    const p = d.project;
    return panel(
      "Find the project",
      "Runs before the orchestrator, which lives in the worktree",
      `<label>The project is</label>
      <select data-p="mode">${opts(
        [
          ["match", "Picked by an agent (or none)"],
          ["fixed", "Always one repository"],
          ["map", "Mapped from input keys (deterministic)"],
        ],
        p.mode,
      )}</select>
      ${
        p.mode === "fixed"
          ? repoPicker(p)
          : p.mode === "map"
            ? projectRoutesPanel(p)
            : `${agentFields(p, "p")}<label>What the agent is told</label><textarea data-p="instructions" class="prompt">${esc(p.instructions)}</textarea>
           <p class="hint">It also gets the task, the host's repositories, and how to answer.</p>`
      }
      <p class="hint">Then Intelligence makes a git worktree of the repository (or uses the home directory, for none) and starts the orchestrator in it.</p>`,
    );
  }
  if (sel === "__orch") {
    const o = d.orchestrator;
    return panel(
      "Orchestrator",
      "",
      `<p class="muted" style="margin-top:0">One per run, in the worktree. It gets one step at a time and decides when each is done. It never does the work itself.</p>
      ${agentFields(o, "o")}<label>Its standing instructions</label><textarea data-o="instructions" class="prompt" style="min-height:16rem">${esc(o.instructions)}</textarea>
      <p class="hint">It also gets the run, the list of steps, the <code>intelligence workflow</code> commands (next, back, skip, ask, fail, answer) and the first step.</p>`,
    );
  }
  const s = d.steps.find((x) => x.id === sel);
  if (!s) return panel("Steps", "", `<p class="muted">Select a step to edit it, or add one with +.</p>`);
  const i = d.steps.indexOf(s);
  return panel(
    `${KIND[s.kind]} ${i + 1}`,
    KIND_DESC[s.kind] ?? "",
    `<label>Title</label><input data-s="title" value="${esc(s.title)}">
    <p class="hint mono">id: ${esc(s.id)} · <code>intelligence workflow back ${esc(s.id)}</code> returns here</p>
    <label>Kind</label><select data-s="kind">${opts(Object.entries(KIND), s.kind)}</select>
    ${s.kind === "signoff" ? `<label class="check" style="margin-top:.7rem"><input type="checkbox" data-s="requireHumanSignoff"${s.requireHumanSignoff ? " checked" : ""}> Require explicit browser sign-off approval (blocks API/email/plain-text replies and skips)</label>` : ""}
    <label>Instructions to the orchestrator</label><textarea data-s="instructions" class="prompt">${esc(s.instructions)}</textarea>${chips}${modelTokenChips(modelGroups())}
    <p class="hint">${s.kind === "gate" ? "Say what to check and which step to send work back to." : s.kind === "signoff" ? "Say when to skip it, and what the note should hold. Zach replies on the run's page; his reply goes to the orchestrator." : "Say when the step is done."}</p>`,
  );
}

function render(): void {
  const d = def();
  if (d.trigger === "email" && !d.email) d.email = { from: [], replies: "run" };
  if (d.trigger !== "email") delete d.email;
  if (d.trigger === "voice_memo" && !d.voiceMemo) d.voiceMemo = {};
  if (d.trigger !== "voice_memo") delete d.voiceMemo;
  head();
  const editorEl = $("#editor");
  if (!editorEl) return;
  if (json) {
    editorEl.innerHTML = `<div class="card" data-submit="#json-apply"><div class="card-head"><h2>As JSON</h2><span class="meta grow">What <code>PUT /api/workflows/{id}</code> takes as <code>definition</code>.</span><button class="btn sm" id="json-apply" title="⌘/Ctrl Enter">Apply</button></div>
      <div class="card-body"><textarea class="json" id="json" spellcheck="false">${esc(JSON.stringify(def(), null, 2))}</textarea></div></div>`;
    const applyBtn = $<HTMLButtonElement>("#json-apply");
    if (applyBtn) {
      applyBtn.onclick = () => {
        try {
          const jsonEl = $<HTMLTextAreaElement>("#json");
          wf.definition = JSON.parse(jsonEl?.value ?? "{}") as WorkflowDefinition;
          json = false;
          err("");
          markDirty(true);
        } catch (e) {
          err("JSON: " + (e instanceof Error ? e.message : String(e)));
        }
      };
    }
    return;
  }
  editorEl.innerHTML = `<div class="builder"><div class="pipe" id="pipe">${fixedCards()}${stepCards()}</div><aside class="inspector card" id="inspector">${inspector()}</aside></div>`;
  bind();
}

function newStep(kind: "step" | "gate" | "signoff"): WorkflowStep {
  let n = 1;
  let id: string;
  do {
    id = kind + "-" + n++;
  } while (def().steps.some((s) => s.id === id));
  return {
    id,
    kind,
    title: { step: "New step", gate: "New gate", signoff: "Zach's sign-off" }[kind],
    instructions: {
      step: "Have sub-agents …\n\nMove on when …",
      gate: "Have a fresh sub-agent check …\n\nIf it falls short, send it back to … with what is missing. Otherwise move on.",
      signoff: "If …, skip this step.\n\nOtherwise write Zach a note in Markdown with …, ask him, and do what his reply says.",
    }[kind],
  };
}

function insert(at: number, kind: "step" | "gate" | "signoff"): void {
  const s = newStep(kind);
  def().steps.splice(at, 0, s);
  sel = s.id;
  markDirty(true);
}

async function refreshAPIKeys(): Promise<void> {
  const q = `SELECT id::text, name, prefix, created_at, last_used_at, revoked_at FROM credentials WHERE kind = 'workflow' AND owner_id = '${wf.id}' ORDER BY created_at DESC, id DESC`;
  const res = await fetch("/api/sql", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ query: q, limit: 500 }),
  });
  if (!res.ok) throw new Error(await res.text());
  const out = (await res.json()) as {
    rows?: [string, string, string, string, string | null, string | null][];
  };
  apiKeys = (out.rows || []).map(([id, name, prefix, createdAt, lastUsedAt, revokedAt]) => ({
    id,
    name,
    prefix,
    createdAt,
    lastUsedAt,
    revokedAt,
  }));
}

function bindRuntime(): void {
  const toggle = $<HTMLInputElement>("#runtime-v2-toggle");
  if (!toggle) return;
  toggle.onchange = () => {
    if (toggle.checked) def().runtime = "v2";
    else {
      delete def().runtime;
      delete def().signoff; // a sign-off policy is V2's
      delete def().pdw; // and so is PDW through the proxy
      delete def().resources; // and so is a container's size
    }
    markDirty(true);
  };
  $$<HTMLInputElement>("#inspector [data-r]").forEach((el) => {
    el.oninput = () => {
      setResource(def(), el.dataset.r as keyof ContainerResources, el.value);
      markDirty(false);
    };
  });
}

function bindAPIKeys(): void {
  const toggle = $<HTMLInputElement>("#api-trigger-toggle");
  if (toggle) {
    toggle.onchange = () => {
      if (toggle.checked) def().apiTrigger = true;
      else delete def().apiTrigger;
      markDirty(true);
    };
  }
  const createBtn = $<HTMLButtonElement>("#api-key-create");
  const nameInput = $<HTMLInputElement>("#api-key-name");
  if (createBtn && nameInput) {
    const create = async (): Promise<void> => {
      const name = nameInput.value.trim();
      if (!name) {
        apiKeyNotice = "Enter a name for this API key.";
        render();
        $<HTMLInputElement>("#api-key-name")?.focus();
        return;
      }
      createBtn.disabled = true;
      try {
        const res = await fetch("/api/workflows/" + wf.id + "/api-keys", {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ name }),
        });
        if (!res.ok) {
          const b = (await res.json().catch(() => null)) as { error?: string } | null;
          throw new Error(b?.error || (await res.text()));
        }
        revealedAPIKey = (await res.json()) as RevealedAPIKey;
        apiKeyNotice = `Issued API key “${revealedAPIKey.name}”.`;
        await refreshAPIKeys();
        render();
      } catch (e) {
        apiKeyNotice = e instanceof Error ? e.message : String(e);
        render();
      }
    };
    createBtn.onclick = () => void create();
    nameInput.onkeydown = (e) => {
      if (e.key === "Enter") {
        e.preventDefault();
        void create();
      }
    };
  }
  const copyBtn = $<HTMLButtonElement>("#api-key-copy");
  if (copyBtn) {
    copyBtn.onclick = async () => {
      const secretEl = $<HTMLInputElement>("#api-key-secret");
      try {
        await navigator.clipboard.writeText(secretEl?.value ?? "");
        copyBtn.textContent = "Copied";
      } catch {
        secretEl?.select();
      }
    };
  }
  const hideBtn = $<HTMLButtonElement>("#api-key-hide");
  if (hideBtn) {
    hideBtn.onclick = () => {
      revealedAPIKey = null;
      render();
    };
  }
  $$<HTMLButtonElement>("[data-revoke-api-key]").forEach((btn) => {
    btn.onclick = async () => {
      const keyID = btn.dataset.revokeApiKey ?? "";
      if (!confirm("Revoke this API key? Callers using it will lose access immediately.")) return;
      btn.disabled = true;
      try {
        const res = await fetch("/api/workflows/" + wf.id + "/api-keys/" + encodeURIComponent(keyID), {
          method: "DELETE",
        });
        if (!res.ok) {
          const b = (await res.json().catch(() => null)) as { error?: string } | null;
          throw new Error(b?.error || (await res.text()));
        }
        if (revealedAPIKey?.id === keyID) revealedAPIKey = null;
        apiKeyNotice = "API key revoked.";
        await refreshAPIKeys();
        render();
      } catch (e) {
        apiKeyNotice = e instanceof Error ? e.message : String(e);
        render();
      }
    };
  });
}

function bind(): void {
  const modelGroupsButton = $<HTMLButtonElement>("#inspector [data-model-groups-open]");
  if (modelGroupsButton) modelGroupsButton.onclick = () => window.modelGroups?.open();
  const agentModelEl = $<HTMLSelectElement>("#inspector [data-agent-model]");
  if (agentModelEl) {
    agentModelEl.onchange = () => {
      setAgentModel(agentModelEl.dataset.agentModel === "p" ? def().project : def().orchestrator, agentModelEl.value);
      markDirty(true);
    };
  }
  bindAPIKeys();
  bindRuntime();
  mountPDWAccess($("#pdw-access"), wf.id);

  $$<HTMLElement>("#pipe .node").forEach((el) => {
    el.onclick = (e) => {
      if (e.target instanceof Element && e.target.closest("[data-del]")) return;
      sel = el.dataset.id ?? "__trigger";
      render();
    };
    if (el.classList.contains("fixed")) return;
    el.ondragstart = (e) => {
      e.dataTransfer?.setData("text/plain", el.dataset.id ?? "");
      el.classList.add("dragging");
    };
    el.ondragend = () => el.classList.remove("dragging");
    el.ondragover = (e) => {
      e.preventDefault();
      const r = el.getBoundingClientRect();
      $$("#pipe .node").forEach((x) => x.classList.remove("drop-before", "drop-after"));
      el.classList.add(e.clientY < r.top + r.height / 2 ? "drop-before" : "drop-after");
    };
    el.ondragleave = () => el.classList.remove("drop-before", "drop-after");
    el.ondrop = (e) => {
      e.preventDefault();
      const steps = def().steps;
      const dragId = e.dataTransfer?.getData("text/plain") ?? "";
      const from = steps.findIndex((s) => s.id === dragId);
      if (from < 0 || steps[from]?.id === el.dataset.id) {
        render();
        return;
      }
      const before = el.classList.contains("drop-before");
      const [s] = steps.splice(from, 1);
      if (!s) return;
      const to = steps.findIndex((x) => x.id === el.dataset.id);
      steps.splice(before ? to : to + 1, 0, s);
      markDirty(true);
    };
  });

  $$<HTMLButtonElement>("[data-del]").forEach((b) => {
    b.onclick = () => {
      def().steps = def().steps.filter((s) => s.id !== b.dataset.del);
      if (sel === b.dataset.del) sel = "__orch";
      markDirty(true);
    };
  });
  $$<HTMLButtonElement>("[data-append]").forEach((b) => {
    b.onclick = () => insert(def().steps.length, b.dataset.append as "step" | "gate" | "signoff");
  });
  $$<HTMLButtonElement>("[data-insert]").forEach((b) => {
    b.onclick = (e) => {
      e.stopPropagation();
      const m = $("#menu");
      if (!m) return;
      const r = b.getBoundingClientRect();
      m.innerHTML = Object.keys(KIND)
        .map((k) => `<button data-k="${k}"><b>${KIND[k]}</b><span class="d">${KIND_DESC[k]}</span></button>`)
        .join("");
      m.style.left = Math.max(8, Math.min(r.right + 8 + scrollX, innerWidth - 280)) + "px";
      m.style.top = r.top - 10 + scrollY + "px";
      m.hidden = false;
      $$<HTMLButtonElement>("button", m).forEach((x) => {
        x.onclick = () => {
          m.hidden = true;
          insert(Number(b.dataset.insert), x.dataset.k as "step" | "gate" | "signoff");
        };
      });
    };
  });

  const on = (attr: string, target: () => Record<string, unknown> | undefined): void => {
    $$<HTMLInputElement | HTMLSelectElement | HTMLTextAreaElement>(`#inspector [data-${attr}]`).forEach((el) => {
      const isCheck = el instanceof HTMLInputElement && el.type === "checkbox";
      const structural = el.tagName === "SELECT" || isCheck;
      el.addEventListener(structural ? "change" : "input", () => {
        const obj = target();
        const key = el.dataset[attr];
        if (!obj || !key) return;
        if (isCheck) {
          if ((el as HTMLInputElement).checked) obj[key] = true;
          else delete obj[key];
        } else {
          obj[key] = el.value;
        }
        if (key === "kind" && el.value !== "signoff") delete obj.requireHumanSignoff;
        if (attr === "p" && key === "mode") {
          const p = obj as ProjectConfig;
          if (el.value === "map") {
            delete p.directory;
            delete p.modelGroup;
            delete p.provider;
            delete p.model;
            delete p.thinking;
            delete p.serviceTier;
            delete p.instructions;
            if (!Array.isArray(p.routes) || !p.routes.length) p.routes = [{ slug: "", directory: "", keys: [] }];
          } else {
            delete p.routes;
            delete p.treeSource;
            if (el.value === "fixed") {
              delete p.modelGroup;
              delete p.provider;
              delete p.model;
              delete p.thinking;
              delete p.serviceTier;
              delete p.instructions;
            } else {
              delete p.directory;
              if (!p.provider && !p.modelGroup) p.provider = "claude";
              if (!p.instructions) p.instructions = "";
            }
          }
        }
        if (key === "serviceTier" && !el.value) delete obj.serviceTier;
        if (key === "provider") {
          const tierEl = $<HTMLSelectElement>(`#inspector [data-${attr}="serviceTier"]`);
          if (tierEl) {
            if (!isCodex(obj as AgentConfig)) delete obj.serviceTier;
            tierEl.disabled = !isCodex(obj as AgentConfig);
            tierEl.innerHTML = tierSelect(obj as AgentConfig);
          }
          const thinkingEl = $<HTMLSelectElement>(`#inspector [data-${attr}="thinking"]`);
          if (thinkingEl) {
            const ag = el.value.trim() === "antigravity";
            if (ag) obj.thinking = "";
            thinkingEl.disabled = ag;
            thinkingEl.innerHTML = ag
              ? `<option value="">in model ID</option>`
              : opts(
                  THINKING.map((t) => [t, t || "default"]),
                  String(obj.thinking || ""),
                );
          }
        }
        if (structural) {
          markDirty(true);
          return;
        }
        markDirty(false);
        const s = def().steps.find((x) => x.id === sel);
        const card = s ? $(`#pipe .node[data-id="${CSS.escape(s.id)}"]`) : null;
        if (s && card) {
          const ttl = $(".ttl", card);
          const instr = $(".instr", card);
          if (ttl) ttl.textContent = s.title;
          if (instr) instr.innerHTML = vars(s.instructions);
        }
      });
    });
  };

  const pick = $<HTMLSelectElement>("#repo-pick");
  if (pick) {
    pick.onchange = () => {
      typingDir = pick.value === "__other";
      def().project.directory = typingDir
        ? allRepos.some((r) => r.directory === def().project.directory)
          ? ""
          : def().project.directory
        : pick.value;
      markDirty(true);
    };
  }

  const addRouteBtn = $<HTMLButtonElement>("#add-project-route");
  if (addRouteBtn) {
    addRouteBtn.onclick = () => {
      const p = def().project;
      if (!Array.isArray(p.routes)) p.routes = [];
      p.routes.push({ slug: "", directory: "", keys: [] });
      markDirty(true);
    };
  }
  $$<HTMLButtonElement>("#inspector [data-route-del]").forEach((btn) => {
    btn.onclick = () => {
      const idx = Number(btn.dataset.routeDel);
      const routes = def().project.routes;
      if (Array.isArray(routes)) routes.splice(idx, 1);
      markDirty(true);
    };
  });
  $$<HTMLInputElement | HTMLTextAreaElement>("#inspector [data-route-i]").forEach((el) => {
    el.addEventListener("input", () => {
      const idx = Number(el.dataset.routeI);
      const field = el.dataset.routeF;
      const rt = def().project.routes?.[idx];
      if (!rt) return;
      if (field === "keys") {
        rt.keys = el.value
          .split(/[\n,]+/)
          .map((s) => s.trim())
          .filter(Boolean);
      } else if (field === "slug") {
        const v = el.value.trim();
        if (v) rt.slug = v;
        else delete rt.slug;
      } else if (field === "directory") {
        rt.directory = el.value;
      }
      markDirty(false);
      const card = $(`#pipe .node[data-id="__project"] .nb`);
      if (card) {
        const p = def().project;
        const n = (p.routes || []).length;
        card.textContent = `Mapped from input keys (${n} ${n === 1 ? "route" : "routes"}${p.treeSource?.directory ? " · Git-verified tree" : ""}). Fails closed on unmapped or mixed keys.`;
      }
    });
  });

  $$<HTMLInputElement>("#inspector [data-ts]").forEach((el) => {
    el.addEventListener("input", () => {
      const p = def().project;
      const dir = $<HTMLInputElement>("#inspector [data-ts='directory']")?.value.trim() || "";
      const rel = $<HTMLInputElement>("#inspector [data-ts='path']")?.value.trim() || "";
      if (!dir && !rel) delete p.treeSource;
      else p.treeSource = { directory: dir, path: rel };
      markDirty(false);
      const card = $(`#pipe .node[data-id="__project"] .nb`);
      if (card) {
        const n = (p.routes || []).length;
        card.textContent = `Mapped from input keys (${n} ${n === 1 ? "route" : "routes"}${p.treeSource?.directory ? " · Git-verified tree" : ""}). Fails closed on unmapped or mixed keys.`;
      }
    });
  });

  $$<HTMLInputElement | HTMLSelectElement>("#inspector [data-e]").forEach((el) => {
    const isCheck = el instanceof HTMLInputElement && el.type === "checkbox";
    el.addEventListener(isCheck || el.tagName === "SELECT" ? "change" : "input", () => {
      const f = def().email;
      const k = el.dataset.e;
      if (!f || !k) return;
      const val =
        k === "from"
          ? el.value
              .split(",")
              .map((s) => s.trim())
              .filter(Boolean)
          : isCheck
            ? (el as HTMLInputElement).checked
            : el.value;
      f[k] = val;
      if (!val || (Array.isArray(val) && !val.length)) delete f[k];
      markDirty(false);
      const prev = $("#preview");
      if (prev) prev.innerHTML = previewHTML(f);
      bindPreview();
      const card = $(`#pipe .node[data-id="__trigger"] .nb`);
      if (card?.firstChild) card.firstChild.textContent = emailSummary(f);
    });
  });

  $$<HTMLInputElement>("#inspector [data-vm]").forEach((el) => {
    el.oninput = () => {
      const vm = def().voiceMemo;
      const k = el.dataset.vm;
      if (vm && k) vm[k] = el.value;
      markDirty(false);
    };
  });

  bindPreview();
  on("d", def);
  on("p", () => def().project);
  on("o", () => def().orchestrator);
  on("s", () => def().steps.find((x) => x.id === sel));

  $$<HTMLButtonElement>("#inspector [data-var]").forEach((b) => {
    b.onclick = () => {
      const t = $<HTMLTextAreaElement>("#inspector textarea.prompt");
      const v = b.dataset.var ?? "";
      if (!t) return;
      const a = t.selectionStart;
      const z = t.selectionEnd;
      t.value = t.value.slice(0, a) + v + t.value.slice(z);
      t.focus();
      t.selectionStart = t.selectionEnd = a + v.length;
      t.dispatchEvent(new Event("input"));
    };
  });
}

function bindPreview(): void {
  const a = $("#preview-all");
  if (a) {
    a.onclick = (e) => {
      e.preventDefault();
      showAll = !showAll;
      const prev = $("#preview");
      if (prev) prev.innerHTML = previewHTML(def().email);
      bindPreview();
    };
  }
}

document.addEventListener("click", (e) => {
  const target = e.target;
  const menu = $("#menu");
  if (menu && (!(target instanceof Element) || (!target.closest("#menu") && !target.closest("[data-insert]")))) {
    menu.hidden = true;
  }
});

const nameInput = $<HTMLInputElement>("#wf-name");
if (nameInput) nameInput.oninput = () => { wf.name = nameInput.value; markDirty(false); };
const descInput = $<HTMLInputElement>("#wf-desc");
if (descInput) descInput.oninput = () => { wf.description = descInput.value; markDirty(false); };

const visBtn = $("#v-vis");
if (visBtn) visBtn.onclick = (e) => { e.preventDefault(); json = false; render(); };
const jsonBtn = $("#v-json");
if (jsonBtn) jsonBtn.onclick = (e) => { e.preventDefault(); json = true; render(); };

const discardBtn = $<HTMLButtonElement>("#discard");
if (discardBtn) {
  discardBtn.onclick = () => {
    wf = structuredClone(saved);
    dirty = false;
    err("");
    render();
  };
}

async function save(): Promise<boolean> {
  const res = await fetch("/api/workflows/" + wf.id, {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ name: wf.name, description: wf.description, definition: def() }),
  });
  if (!res.ok) {
    err(await res.text());
    return false;
  }
  const out = (await res.json()) as { version: number };
  wf.version = out.version;
  Object.assign(saved, structuredClone(wf));
  rereadPDWAccess(wf.id); // what its runs ask for may have changed
  dirty = false;
  err("");
  const crumb = $("#crumb");
  if (crumb) crumb.textContent = wf.name;
  document.title = wf.name + " · Intelligence";
  render();
  return true;
}

const saveBtn = $<HTMLButtonElement>("#save");
if (saveBtn) saveBtn.onclick = () => void save();

// a model variant keeps this workflow's steps and prompt; it starts by hand until it gets a trigger of its own
$("#make-variant")?.addEventListener("click", async () => {
  if (dirty && !(confirm("Save this version first, then make a variant of it?") && (await save()))) return;
  const name = prompt("Name the variant. Then choose its orchestrator model and its trigger.", saved.name + " (variant)");
  if (!name) return;
  const d = structuredClone(saved.definition);
  if (d.trigger === "email" || d.trigger === "voice_memo") {
    d.trigger = "manual";
    delete d.email;
    delete d.voiceMemo;
  }
  const res = await fetch("/api/workflows", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ name, description: saved.description, definition: d, variantOf: saved.id }),
  });
  if (!res.ok) {
    err(await res.text());
    return;
  }
  location.href = "/workflows/" + ((await res.json()) as { id: string }).id;
});

$("#detach-variant")?.addEventListener("click", async () => {
  if (
    !confirm(
      "Detach “" +
        saved.name +
        "” from “" +
        (saved.variantOfName ?? "") +
        "”? It keeps its current steps and prompt, and stops getting the changes made there.",
    )
  ) {
    return;
  }
  const res = await fetch("/api/workflows/" + wf.id, {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ name: saved.name, description: saved.description, definition: saved.definition, variantOf: "" }),
  });
  if (!res.ok) {
    err(await res.text());
    return;
  }
  dirty = false;
  location.reload();
});

const deleteBtn = $<HTMLButtonElement>("#delete");
if (deleteBtn) {
  deleteBtn.onclick = async () => {
    if (!confirm("Delete the workflow “" + saved.name + "”? Its past runs stay readable; it cannot be run again.")) return;
    const res = await fetch("/api/workflows/" + wf.id, { method: "DELETE" });
    if (!res.ok) {
      err(await res.text());
      return;
    }
    dirty = false;
    location.href = "/workflows";
  };
}

const runBtn = $<HTMLButtonElement>("#run");
if (runBtn) {
  runBtn.onclick = async () => {
    if (dirty && !(confirm("Save this version first, then run it?") && (await save()))) return;
    const dlg = $<HTMLDialogElement>("#start");
    if (dlg) {
      dlg.returnValue = "";
      const box = $("#s-environment"); // only a V2 run has a repository's environment
      if (box) box.hidden = !isV2(saved.definition);
      const without = $<HTMLInputElement>("#s-without-environment");
      if (without) without.checked = false; // chosen for each run
      dlg.showModal();
    }
  };
}

const sInput = $<HTMLTextAreaElement>("#s-input");
const runImages = sInput && globalThis.imageAttachments ? globalThis.imageAttachments(sInput) : null;
const modalSecretsList = $("#s-secrets-list");
let modalSecretSeq = 0;

function makeModalSecretValueEl(id: string, multiline: boolean): HTMLInputElement | HTMLTextAreaElement {
  if (multiline) {
    const el = document.createElement("textarea");
    el.id = id;
    el.dataset.adhocValue = "true";
    el.setAttribute("autocorrect", "off");
    el.setAttribute("autocapitalize", "off");
    el.spellcheck = false;
    el.className = "secret-multiline masked";
    el.rows = 3;
    el.autocomplete = "off";
    el.placeholder = "Secret value (several lines allowed)";
    return el;
  }
  const el = document.createElement("input");
  el.id = id;
  el.dataset.adhocValue = "true";
  el.setAttribute("autocorrect", "off");
  el.setAttribute("autocapitalize", "off");
  el.spellcheck = false;
  el.type = "password";
  el.autocomplete = "new-password";
  el.placeholder = "Secret value";
  return el;
}

$("#add-s-secret")?.addEventListener("click", () => {
  if (!modalSecretsList) return;
  const id = "modal-secret-" + ++modalSecretSeq;
  const row = document.createElement("div");
  row.className = "adhoc-secret-row";
  row.dataset.adhocRow = "true";
  const head = document.createElement("div");
  head.className = "adhoc-secret-head";
  const nameInput = document.createElement("input");
  nameInput.type = "text";
  nameInput.dataset.adhocName = "true";
  nameInput.placeholder = "Secret name (e.g. Stripe API key)";
  nameInput.autocomplete = "off";
  const mlLabel = document.createElement("label");
  mlLabel.className = "adhoc-secret-ml";
  const mlCheck = document.createElement("input");
  mlCheck.type = "checkbox";
  mlCheck.dataset.adhocMultiline = "true";
  mlLabel.append(mlCheck, " Multiline");
  const rmBtn = document.createElement("button");
  rmBtn.type = "button";
  rmBtn.className = "btn sm ghost";
  rmBtn.textContent = "Remove";
  rmBtn.onclick = () => {
    const v = row.querySelector<HTMLInputElement | HTMLTextAreaElement>("[data-adhoc-value]");
    if (v) v.value = "";
    row.remove();
  };
  head.append(nameInput, mlLabel, rmBtn);
  const valRow = document.createElement("div");
  valRow.className = "secret-input-row";
  const valInput = makeModalSecretValueEl(id, false);
  const toggleBtn = document.createElement("button");
  toggleBtn.type = "button";
  toggleBtn.className = "btn sm ghost";
  toggleBtn.textContent = "Show";
  toggleBtn.onclick = () => {
    const cur = row.querySelector<HTMLInputElement | HTMLTextAreaElement>("[data-adhoc-value]");
    if (!cur) return;
    if (cur instanceof HTMLTextAreaElement) {
      toggleBtn.textContent = cur.classList.toggle("masked") ? "Show" : "Hide";
    } else {
      const show = cur.type === "password";
      cur.type = show ? "text" : "password";
      toggleBtn.textContent = show ? "Hide" : "Show";
    }
  };
  mlCheck.onchange = () => {
    const prev = row.querySelector<HTMLInputElement | HTMLTextAreaElement>("[data-adhoc-value]");
    const curVal = prev ? prev.value : "";
    const next = makeModalSecretValueEl(id, mlCheck.checked);
    next.value = curVal;
    if (prev) prev.replaceWith(next);
    toggleBtn.textContent = "Show";
  };
  valRow.append(valInput, toggleBtn);
  row.append(head, valRow);
  modalSecretsList.append(row);
  nameInput.focus();
});

let starting = false;
const startForm = $<HTMLFormElement>("#start form");
startForm?.addEventListener("submit", async (e) => {
  const submitter = e.submitter as HTMLButtonElement | null;
  if (submitter?.value === "cancel") return;
  e.preventDefault();
  if (!sInput) return;
  const input = sInput.value.trim();
  const sErr = $("#s-error");
  if (!input || starting) return;
  const secrets: { name: string; value: string; multiline: boolean }[] = [];
  try {
    modalSecretsList?.querySelectorAll("[data-adhoc-row]").forEach((row) => {
      const name = (row.querySelector<HTMLInputElement>("[data-adhoc-name]")?.value || "").trim();
      const val = row.querySelector<HTMLInputElement | HTMLTextAreaElement>("[data-adhoc-value]")?.value || "";
      const ml = !!row.querySelector<HTMLInputElement>("[data-adhoc-multiline]")?.checked;
      if (!name && !val) return;
      if (!name || !val) throw new Error("Each added secret needs both a name and a value (or remove the row).");
      secrets.push({ name, value: val, multiline: ml });
    });
  } catch (ex) {
    if (sErr) {
      sErr.textContent = ex instanceof Error ? ex.message : String(ex);
      sErr.hidden = false;
    }
    return;
  }
  starting = true;
  const button = $<HTMLButtonElement>("#start form .primary");
  if (button) button.disabled = true;
  try {
    const sSummary = ($<HTMLInputElement>("#s-summary")?.value || "").trim();
    const payload: Record<string, unknown> = {
      workflowId: wf.id,
      input: runImages ? await runImages.prompt(input) : input,
    };
    if (sSummary) payload.summary = sSummary;
    if (secrets.length > 0) payload.secrets = secrets;
    if ($<HTMLInputElement>("#s-without-environment")?.checked) payload.withoutEnvironment = true;
    const res = await fetch("/api/workflow-runs", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(payload),
    });
    if (!res.ok) throw new Error(await res.text());
    modalSecretsList?.querySelectorAll<HTMLInputElement | HTMLTextAreaElement>("[data-adhoc-value]").forEach((el) => {
      el.value = "";
    });
    location.href = "/workflow-runs/" + ((await res.json()) as { id: string }).id;
  } catch (ex) {
    if (sErr) {
      setLinkedText(sErr, ex instanceof Error ? ex.message : String(ex));
      sErr.hidden = false;
    }
  } finally {
    starting = false;
    if (button) button.disabled = false;
  }
});

const startDlg = $<HTMLDialogElement>("#start");
if (typeof window.dictation === "function" && startDlg && startForm?.dataset.dictation) {
  const start = startForm.querySelector<HTMLButtonElement>('[value="ok"]');
  const error = $("#s-error");
  const clearWarning = (): void => {
    if (error) {
      error.textContent = "";
      error.hidden = true;
    }
  };
  startDlg.addEventListener("toggle", clearWarning);
  window.dictation({
    text: sInput,
    tokenPath: startForm.dataset.dictation,
    mic: document.getElementById("dictate"),
    row: startForm.querySelector(".form-actions"),
    label: () => start?.textContent ?? "",
    send: () => startForm.requestSubmit(start),
    active: () => startDlg.open,
    onstart: clearWarning,
    warn: (msg: string) => {
      if (error) {
        error.textContent = msg;
        error.hidden = false;
      }
    },
  });
}

window.addEventListener("beforeunload", (e) => {
  if (dirty) e.preventDefault();
});
document.addEventListener("modelgroupschange", () => {
  if (!json) render();
});
render();
