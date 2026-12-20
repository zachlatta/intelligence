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

// grantOf reads what the approve form says: the scope, its value, the checked actions, the
// lifetime (empty keeps what the agent asked for) and a note.
function grantOf(form: HTMLFormElement): {
  scope: string;
  scopeValue: string;
  actions: string[];
  ttl?: string;
  note?: string;
} {
  const scope = form.querySelector<HTMLSelectElement>('[name="scope"]')?.value ?? "all";
  const value = form.querySelector<HTMLInputElement>('[name="scopeValue"]')?.value.trim() ?? "";
  const actions = Array.from(form.querySelectorAll<HTMLInputElement>('[name="actions"]:checked')).map((c) => c.value);
  const ttl = form.querySelector<HTMLSelectElement>('[name="ttl"]')?.value ?? "";
  const note = form.querySelector<HTMLInputElement>('[name="note"]')?.value.trim() ?? "";
  const grant: { scope: string; scopeValue: string; actions: string[]; ttl?: string; note?: string } = {
    scope,
    scopeValue: scope === "all" ? "" : value,
    actions,
  };
  if (ttl) grant.ttl = ttl;
  if (note) grant.note = note;
  return grant;
}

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
