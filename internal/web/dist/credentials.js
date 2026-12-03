(() => {
  // internal/web/ts/credentials.ts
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
  async function api(method, path, body) {
    const res = await fetch(path, {
      method,
      headers: { "Content-Type": "application/json" },
      body: body === undefined ? undefined : JSON.stringify(body)
    });
    if (res.status === 401) {
      location.href = "/login?next=" + encodeURIComponent(location.pathname);
      return new Promise(() => {});
    }
    const text = await res.text();
    let parsed = {};
    try {
      parsed = text ? JSON.parse(text) : {};
    } catch {
      parsed = { error: text };
    }
    if (!res.ok)
      throw new Error(String(parsed.error || parsed.message || text || res.statusText));
    return parsed;
  }
  function enrollBox(provider) {
    return document.getElementById("enroll-" + provider);
  }
  function field(box, name) {
    return box.querySelector(`[name="${name}"]`);
  }
  var tickets = new Map;
  async function act(b) {
    const id = b.dataset.id ?? "";
    const login = "/api/broker/logins/" + encodeURIComponent(id);
    switch (b.dataset.act) {
      case "refresh":
        say("Refreshing…");
        await api("POST", login + "/refresh", {});
        return true;
      case "disable":
      case "enable":
        await api("POST", login + "/enabled", { enabled: b.dataset.act === "enable" });
        return true;
      case "remove":
        await api("DELETE", login);
        return true;
      case "revoke":
        await api("POST", "/api/broker/leases/" + encodeURIComponent(id) + "/revoke", {});
        return true;
      case "lease-host": {
        const row = b.closest("tr");
        const providers = Array.from(row?.querySelectorAll("input[name=provider]:checked") ?? []).map((x) => x.value);
        if (providers.length === 0)
          throw new Error("tick at least one provider, or press Stop");
        await api("POST", "/api/broker/hosts", { host: b.dataset.host, providers });
        return true;
      }
      case "unlease-host":
        await api("DELETE", "/api/broker/hosts/" + encodeURIComponent(b.dataset.host ?? ""));
        return true;
      case "reenroll": {
        const box = enrollBox(b.dataset.provider ?? "");
        if (!box)
          return false;
        box.classList.add("open");
        const input = field(box, "login") ?? field(box, "file-login");
        if (input)
          input.value = b.dataset.login ?? "";
        box.scrollIntoView({ block: "center" });
        say("Sign " + (b.dataset.login ?? "") + " in again below: the new grant replaces the old one, and every host gets it on its next sync.");
        return false;
      }
      case "start": {
        const box = b.closest(".enroll");
        if (!box)
          return false;
        const provider = box.dataset.provider ?? "";
        const out = await api("POST", "/api/broker/enroll/start", { provider, login: field(box, "login")?.value ?? "" });
        tickets.set(provider, String(out.ticket ?? ""));
        const url = String(out.authorizeUrl ?? "");
        if (!/^https:\/\//.test(url))
          throw new Error("the server returned no sign-in page");
        window.open(url, "_blank", "noopener");
        box.querySelector("[data-step=finish]")?.removeAttribute("hidden");
        const hint = box.querySelector("[data-hint]");
        if (hint)
          hint.textContent = "Paste " + String(out.paste ?? "what it shows") + ".";
        say("Sign in in the new tab, then paste back what it shows.");
        return false;
      }
      case "finish": {
        const box = b.closest(".enroll");
        if (!box)
          return false;
        const provider = box.dataset.provider ?? "";
        const ticket = tickets.get(provider);
        if (!ticket)
          throw new Error("press Start sign-in first");
        const out = await api("POST", "/api/broker/enroll/finish", { ticket, code: field(box, "code")?.value ?? "" });
        tickets.delete(provider);
        say("Enrolled " + String(out.login ?? "") + ".");
        return true;
      }
      case "file": {
        const box = b.closest(".enroll");
        if (!box)
          return false;
        const out = await api("POST", "/api/broker/enroll/file", {
          provider: box.dataset.provider,
          login: field(box, "file-login")?.value ?? "",
          file: field(box, "file")?.value ?? ""
        });
        const f = field(box, "file");
        if (f)
          f.value = "";
        say("Enrolled " + String(out.login ?? "") + ".");
        return true;
      }
    }
    return false;
  }
  document.addEventListener("click", async (e) => {
    const target = e.target;
    if (!(target instanceof Element))
      return;
    const toggle = target.closest("button[data-toggle]");
    if (toggle) {
      document.getElementById(toggle.dataset.toggle ?? "")?.classList.toggle("open");
      return;
    }
    const b = target.closest("button[data-act]");
    if (!b)
      return;
    if (b.dataset.confirm && !confirm(b.dataset.confirm))
      return;
    b.disabled = true;
    try {
      if (await act(b))
        location.reload();
    } catch (err) {
      say(err instanceof Error ? err.message : String(err), true);
    } finally {
      b.disabled = false;
    }
  });
})();
