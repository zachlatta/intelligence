// The Agent tokens page: approve an agent's request for a temporary token (as asked, or changed
// first) or turn it down, revoke a live one, and open the token a link names. Every change goes
// through /api/agent-tokens/* and then reloads; no answer here carries a token.

const progress = document.getElementById("progress");
const flashKey = "agent-tokens-done";

async function api(path: string, body: unknown): Promise<void> {
  const res = await fetch(path, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
  if (res.status === 401) {
    location.href = "/login?next=" + encodeURIComponent(location.pathname);
    return new Promise(() => {});
  }
  if (!res.ok) {
    const text = (await res.text()).trim();
    let msg = text;
    try {
      const parsed = JSON.parse(text) as { message?: string; error?: string };
      msg = parsed.message || parsed.error || text;
    } catch {
      // plain text
    }
    throw new Error(msg || res.statusText);
  }
}

interface Grant {
  scope: string;
  scopeValue: string;
  workflows?: string[];
  actions: string[];
  launchRepos: string[];
  ttl?: string;
  note?: string;
}

// grantOf reads what the approve form says: the scope, its value or its workflow selection, the
// checked actions, the launch repositories, the lifetime (empty keeps what the agent asked for)
// and a note.
function grantOf(form: HTMLFormElement): Grant {
  const scope = form.querySelector<HTMLSelectElement>('[name="scope"]')?.value ?? "all";
  const value = form.querySelector<HTMLInputElement>('[name="scopeValue"]')?.value.trim() ?? "";
  const actions = Array.from(form.querySelectorAll<HTMLInputElement>('[name="actions"]:checked')).map((c) => c.value);
  const ttl = form.querySelector<HTMLSelectElement>('[name="ttl"]')?.value ?? "";
  const note = form.querySelector<HTMLInputElement>('[name="note"]')?.value.trim() ?? "";
  const repos = form.querySelector<HTMLInputElement>('[name="launchRepos"]')?.value ?? "";
  const grant: Grant = {
    scope,
    scopeValue: scope === "all" || scope === "workflows" ? "" : value,
    actions,
    launchRepos: actions.includes("launch")
      ? repos
          .split(/[,\n]/)
          .map((r) => r.trim())
          .filter((r) => r !== "")
      : [],
  };
  if (scope === "workflows") {
    grant.workflows = Array.from(form.querySelectorAll<HTMLInputElement>('[name="workflows"]:checked')).map((c) => c.value);
  }
  if (ttl) grant.ttl = ttl;
  if (note) grant.note = note;
  return grant;
}

type Field = HTMLInputElement | HTMLSelectElement;

function field<T extends Field>(form: HTMLFormElement, name: string): T | null {
  return form.querySelector<T>(`[name="${name}"]`);
}

function boxes(form: HTMLFormElement, name: string): HTMLInputElement[] {
  return Array.from(form.querySelectorAll<HTMLInputElement>(`input[name="${name}"]`));
}

function titleOf(box: HTMLInputElement): string {
  return box.closest<HTMLElement>("[data-title]")?.dataset.title ?? box.value;
}

const askedOption = (select: HTMLSelectElement): HTMLOptionElement | undefined =>
  Array.from(select.options).find((o) => o.defaultSelected);

interface Change {
  text: string;
  bad?: boolean;
}

// openLaunch names the workflows a grant could start in any repository the agent names.
function openLaunch(form: HTMLFormElement, grant: Grant): string[] {
  if (!grant.actions.includes("launch") || grant.launchRepos.length > 0) return [];
  const chosen = grant.scope === "workflow" ? [grant.scopeValue.toLowerCase()] : (grant.workflows ?? []);
  return boxes(form, "workflows")
    .filter((b) => chosen.includes(b.value) && "anyRepository" in b.dataset)
    .map(titleOf);
}

// changesOf lists every way the form differs from what was asked, folded controls too: the page is
// served with what was asked as each control's default.
function changesOf(form: HTMLFormElement, grant: Grant): Change[] {
  const out: Change[] = [];
  for (const box of boxes(form, "actions")) {
    if (box.checked === box.defaultChecked) continue;
    if (!box.checked) {
      out.push({ text: "Without: " + titleOf(box) });
      continue;
    }
    const row = box.closest<HTMLElement>("[data-title]");
    const does = row?.querySelector<HTMLElement>("[data-scopes]:not([hidden])")?.textContent ?? "";
    const risk = row?.dataset.risk ? ` (${row.dataset.risk})` : "";
    out.push({ text: `Also: ${titleOf(box)}${risk}. ${does}`, bad: risk !== "" });
  }
  const scope = field<HTMLSelectElement>(form, "scope");
  const value = field<HTMLInputElement>(form, "scopeValue");
  const asked = scope ? askedOption(scope) : undefined;
  const scopeChanged = scope !== null && asked !== undefined && scope.value !== asked.value;
  if (scope && (scopeChanged || (grant.scopeValue !== "" && grant.scopeValue !== value?.defaultValue.trim()))) {
    const label = scope.selectedOptions[0]?.text ?? scope.value;
    out.push({ text: `Where: ${label}${grant.scopeValue ? ", " + grant.scopeValue : ""} (it asked for: ${asked?.text ?? ""})` });
  }
  if (grant.workflows) {
    const all = boxes(form, "workflows");
    const names = (list: HTMLInputElement[]): string => list.map(titleOf).join(", ");
    const more = all.filter((b) => b.checked && !b.defaultChecked);
    const less = all.filter((b) => !b.checked && b.defaultChecked);
    if (more.length) out.push({ text: "Also these workflows: " + names(more) });
    if (less.length) out.push({ text: "Without these workflows: " + names(less) });
  }
  const ttl = field<HTMLSelectElement>(form, "ttl");
  if (ttl?.value) out.push({ text: `For ${ttl.selectedOptions[0]?.text ?? ttl.value} (it asked for: ${form.dataset.askedTtl ?? ""})` });
  const repos = field<HTMLInputElement>(form, "launchRepos");
  if (repos && grant.actions.includes("launch") && repos.value.trim() !== repos.defaultValue.trim()) {
    out.push(
      grant.launchRepos.length
        ? { text: "Starts runs only in " + grant.launchRepos.join(", ") }
        : { text: "No longer limited in where it starts runs", bad: true },
    );
  }
  const open = openLaunch(form, grant);
  if (open.length && out.length) out.push({ text: `It can start runs of ${open.join(", ")} in any repository it names.`, bad: true });
  if (grant.note) out.push({ text: "Note: " + grant.note });
  return out;
}

// refresh brings a request's card in line with its form: which controls apply, what each permission
// means at the chosen scope, and every change from what was asked, above Approve.
function refresh(form: HTMLFormElement): void {
  const card = form.closest<HTMLElement>(".tk") ?? form;
  const scope = field<HTMLSelectElement>(form, "scope")?.value ?? "all";
  const show = (selector: string, on: boolean): void => {
    const el = form.querySelector<HTMLElement>(selector);
    if (el) el.hidden = !on;
  };
  const grant = grantOf(form);
  show("[data-scope-value]", scope !== "all" && scope !== "workflows");
  show("[data-workflow-choices]", scope === "workflows");
  show("[data-launch-repos]", grant.actions.includes("launch"));
  card.querySelectorAll<HTMLElement>("[data-scopes]").forEach((el) => {
    el.hidden = !(el.dataset.scopes ?? "").split(" ").includes(scope);
  });
  card.querySelectorAll<HTMLElement>("[data-power]").forEach((el) => {
    el.classList.toggle("gone", !grant.actions.includes(el.dataset.power ?? ""));
  });
  card.querySelector("[data-open-launch]")?.classList.toggle("gone-line", openLaunch(form, grant).length === 0);

  const changes = changesOf(form, grant);
  const box = form.querySelector<HTMLElement>("[data-changes]");
  if (box) {
    const list = document.createElement("ul");
    for (const c of changes) {
      const li = document.createElement("li");
      li.textContent = c.text;
      if (c.bad) li.className = "bad";
      list.append(li);
    }
    const title = document.createElement("p");
    title.textContent = "Your changes";
    box.replaceChildren(title, list);
    box.hidden = changes.length === 0;
  }
  const approve = form.querySelector<HTMLButtonElement>("[data-approve-token]");
  if (approve) approve.textContent = changes.length ? "Approve with changes" : "Approve";
}

const forms = Array.from(document.querySelectorAll<HTMLFormElement>("form[data-approve-form]"));
const refreshAll = (): void => forms.forEach(refresh);
refreshAll();
// A page brought back by the browser may hold changed controls.
window.addEventListener("pageshow", refreshAll);

document.addEventListener("input", (event) => {
  const target = event.target;
  if (target instanceof HTMLInputElement && target.type === "text" && target.form?.dataset.approveForm) refresh(target.form);
});

document.addEventListener("change", (event) => {
  const target = event.target;
  if (!(target instanceof HTMLInputElement || target instanceof HTMLSelectElement)) return;
  const form = target.form;
  if (!form?.dataset.approveForm) return;
  if (target instanceof HTMLInputElement && "offerWider" in target.dataset) {
    form.querySelectorAll<HTMLOptionElement>("option[data-wider]").forEach((o) => {
      o.hidden = o.disabled = !target.checked && !o.selected;
    });
  }
  // Approving changes needs approving runs, so the two go together.
  if (target instanceof HTMLInputElement && target.name === "actions") {
    const pair = (value: string): HTMLInputElement | undefined => boxes(form, "actions").find((b) => b.value === value);
    for (const base of ["proposal-approve", "proposal-auto-approve"]) {
      const runs = pair(base);
      const changes = pair(base + "-privileged");
      if (runs && changes && target === runs && !runs.checked) changes.checked = false;
      if (runs && changes && target === changes && changes.checked) runs.checked = true;
    }
  }
  if (target instanceof HTMLSelectElement && target.name === "scope") {
    // The value asked for names something only at the scope asked for.
    const value = field<HTMLInputElement>(form, "scopeValue");
    if (value) value.value = askedOption(target)?.value === target.value ? value.defaultValue : "";
    const others = form.querySelector<HTMLDetailsElement>("[data-other-workflows]");
    if (others && target.value === "workflows" && !boxes(form, "workflows").some((b) => b.checked)) others.open = true;
  }
  refresh(form);
});

function problem(near: Element, text: string): void {
  const el = near.closest(".tk")?.querySelector<HTMLElement>("[data-problem]");
  if (el) el.textContent = text;
  else alert(text);
}

async function run(button: HTMLButtonElement, path: string, body: unknown, done: string): Promise<void> {
  if (button.disabled) return;
  const buttons = Array.from(button.closest(".tk")?.querySelectorAll<HTMLButtonElement>("button") ?? [button]);
  buttons.forEach((b) => (b.disabled = true));
  problem(button, "");
  try {
    await api(path, body);
    sessionStorage.setItem(flashKey, JSON.stringify({ done, id: button.closest(".tk")?.id ?? "" }));
    location.reload();
  } catch (e) {
    problem(button, e instanceof Error ? e.message : String(e));
    buttons.forEach((b) => (b.disabled = false));
    button.focus();
  }
}

document.addEventListener("submit", (event) => {
  const form = event.target;
  if (!(form instanceof HTMLFormElement) || !form.dataset.approveForm) return;
  event.preventDefault();
  const id = form.dataset.approveForm;
  const grant = grantOf(form);
  if (grant.actions.length === 0) {
    problem(form, "Choose at least one thing it can do.");
    return;
  }
  if (grant.workflows && grant.workflows.length === 0) {
    problem(form, "Choose at least one workflow, or another place.");
    return;
  }
  if (grant.scope !== "all" && grant.scope !== "workflows" && grant.scopeValue === "") {
    problem(form, "Say which one, under Where.");
    return;
  }
  const button = form.querySelector<HTMLButtonElement>("[data-approve-token]");
  if (button) void run(button, "/api/agent-tokens/" + encodeURIComponent(id) + "/approve", grant, "Approved.");
});

document.addEventListener("click", (event) => {
  const target = event.target;
  if (!(target instanceof Element)) return;
  const deny = target.closest<HTMLButtonElement>("[data-deny-token]");
  if (deny) {
    const note = deny.form ? (field<HTMLInputElement>(deny.form, "note")?.value.trim() ?? "") : "";
    void run(deny, "/api/agent-tokens/" + encodeURIComponent(deny.dataset.denyToken ?? "") + "/deny", { note }, "Turned down.");
    return;
  }
  const revoke = target.closest<HTMLButtonElement>("[data-revoke-token]");
  if (revoke) {
    if (!confirm("Revoke this token? It stops working at once.")) return;
    void run(
      revoke,
      "/api/agent-tokens/" + encodeURIComponent(revoke.dataset.revokeToken ?? "") + "/revoke",
      { reason: "" },
      "Revoked.",
    );
  }
});

// showLinked opens, marks and goes to the token the address names (#token-<id>). One this page does
// not list is asked for by id (?token=), which the server answers with it or with "No token".
function showLinked(): void {
  document.querySelectorAll(".tk.linked").forEach((el) => el.classList.remove("linked"));
  const id = /^#token-(.+)$/.exec(location.hash)?.[1]?.toLowerCase();
  if (!id) return;
  const el = document.getElementById("token-" + id);
  if (!el) {
    const asked = new URLSearchParams(location.search).get("token")?.toLowerCase();
    if (asked !== id) location.replace("/agent-tokens?token=" + encodeURIComponent(id) + "#token-" + encodeURIComponent(id));
    return;
  }
  for (let p = el.parentElement; p; p = p.parentElement) if (p instanceof HTMLDetailsElement) p.open = true;
  const own = el.querySelector<HTMLDetailsElement>("details[data-own]");
  if (own) own.open = true;
  el.classList.add("linked");
  el.focus({ preventScroll: true });
  el.scrollIntoView({ block: "start" });
}

const flash = sessionStorage.getItem(flashKey);
sessionStorage.removeItem(flashKey);
if (!flash) showLinked();
window.addEventListener("hashchange", showLinked);

if (flash && progress) {
  const { done, id } = JSON.parse(flash) as { done: string; id: string };
  progress.textContent = done + " ";
  if (id) {
    const see = document.createElement("a");
    see.href = "#" + id;
    see.textContent = "See this token";
    see.addEventListener("click", () => {
      if (location.hash === "#" + id) showLinked();
    });
    progress.append(see);
  }
  progress.focus();
}
