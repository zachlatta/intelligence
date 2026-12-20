// The Agent tokens page: approve (as asked, or with a changed scope, actions and lifetime) or deny
// an agent's request for a temporary approval token, and revoke a live one. Every change goes
// through /api/agent-tokens/* and then reloads; no answer here carries a token.

const progress = document.getElementById("progress");

function say(text: string, warn?: boolean): void {
  if (!progress) {
    if (warn) alert(text);
    return;
  }
  progress.textContent = text;
  progress.className = warn ? "progress warn" : "progress meta";
}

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

// showSelection shows a form's workflow checklist only while its scope is Selected workflows.
function showSelection(form: HTMLFormElement): void {
  const scope = form.querySelector<HTMLSelectElement>('[name="scope"]')?.value;
  const box = form.querySelector<HTMLElement>("[data-workflows-for]");
  const value = form.querySelector<HTMLInputElement>('[name="scopeValue"]');
  if (box) box.hidden = scope !== "workflows";
  if (value) value.hidden = scope === "all" || scope === "workflows";
}

document.querySelectorAll<HTMLFormElement>("form[data-approve-form]").forEach(showSelection);
document.addEventListener("change", (event) => {
  const target = event.target;
  if (target instanceof HTMLSelectElement && target.name === "scope" && target.form) showSelection(target.form);
});

async function run(button: HTMLButtonElement, path: string, body: unknown, done: string): Promise<void> {
  if (button.disabled) return;
  button.disabled = true;
  try {
    await api(path, body);
    say(done);
    location.reload();
  } catch (e) {
    say(e instanceof Error ? e.message : String(e), true);
    button.disabled = false;
  }
}

document.addEventListener("submit", (event) => {
  const form = event.target;
  if (!(form instanceof HTMLFormElement) || !form.dataset.approveForm) return;
  event.preventDefault();
  const id = form.dataset.approveForm;
  const grant = grantOf(form);
  if (grant.actions.length === 0) {
    say("Choose at least one thing the agent may do.", true);
    return;
  }
  if (grant.workflows && grant.workflows.length === 0) {
    say("Select at least one workflow, or choose another scope.", true);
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
    const form = deny.closest("form");
    const note = form?.querySelector<HTMLInputElement>('[name="note"]')?.value.trim() ?? "";
    void run(deny, "/api/agent-tokens/" + encodeURIComponent(deny.dataset.denyToken ?? "") + "/deny", { note }, "Denied.");
    return;
  }
  const revoke = target.closest<HTMLButtonElement>("[data-revoke-token]");
  if (revoke) {
    if (!confirm("Revoke this token? The agent can no longer use it.")) return;
    void run(
      revoke,
      "/api/agent-tokens/" + encodeURIComponent(revoke.dataset.revokeToken ?? "") + "/revoke",
      { reason: "" },
      "Revoked.",
    );
  }
});
