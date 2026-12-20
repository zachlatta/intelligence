(() => {
  // internal/web/ts/agent_tokens.ts
  var progress = document.getElementById("progress");
  function say(text, warn) {
    if (!progress) {
      if (warn)
        alert(text);
      return;
    }
    progress.textContent = text;
    progress.className = warn ? "progress warn" : "progress meta";
  }
  async function api(path, body) {
    const res = await fetch(path, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(body)
    });
    if (res.status === 401) {
      location.href = "/login?next=" + encodeURIComponent(location.pathname);
      return new Promise(() => {});
    }
    if (!res.ok) {
      const text = (await res.text()).trim();
      let msg = text;
      try {
        const parsed = JSON.parse(text);
        msg = parsed.message || parsed.error || text;
      } catch {}
      throw new Error(msg || res.statusText);
    }
  }
  function grantOf(form) {
    const scope = form.querySelector('[name="scope"]')?.value ?? "all";
    const value = form.querySelector('[name="scopeValue"]')?.value.trim() ?? "";
    const actions = Array.from(form.querySelectorAll('[name="actions"]:checked')).map((c) => c.value);
    const ttl = form.querySelector('[name="ttl"]')?.value ?? "";
    const note = form.querySelector('[name="note"]')?.value.trim() ?? "";
    const grant = {
      scope,
      scopeValue: scope === "all" ? "" : value,
      actions
    };
    if (ttl)
      grant.ttl = ttl;
    if (note)
      grant.note = note;
    return grant;
  }
  async function run(button, path, body, done) {
    if (button.disabled)
      return;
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
    if (!(form instanceof HTMLFormElement) || !form.dataset.approveForm)
      return;
    event.preventDefault();
    const id = form.dataset.approveForm;
    const grant = grantOf(form);
    if (grant.actions.length === 0) {
      say("Choose at least one thing the agent may do.", true);
      return;
    }
    const button = form.querySelector("[data-approve-token]");
    if (button)
      run(button, "/api/agent-tokens/" + encodeURIComponent(id) + "/approve", grant, "Approved.");
  });
  document.addEventListener("click", (event) => {
    const target = event.target;
    if (!(target instanceof Element))
      return;
    const deny = target.closest("[data-deny-token]");
    if (deny) {
      const form = deny.closest("form");
      const note = form?.querySelector('[name="note"]')?.value.trim() ?? "";
      run(deny, "/api/agent-tokens/" + encodeURIComponent(deny.dataset.denyToken ?? "") + "/deny", { note }, "Denied.");
      return;
    }
    const revoke = target.closest("[data-revoke-token]");
    if (revoke) {
      if (!confirm("Revoke this token? The agent can no longer use it."))
        return;
      run(revoke, "/api/agent-tokens/" + encodeURIComponent(revoke.dataset.revokeToken ?? "") + "/revoke", { reason: "" }, "Revoked.");
    }
  });
})();
