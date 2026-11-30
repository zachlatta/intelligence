(() => {
  // internal/web/ts/email.ts
  var err = (m) => {
    const e = document.getElementById("error");
    if (!e)
      return;
    e.hidden = !m;
    e.textContent = m || "";
  };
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
    if (!res.ok)
      throw new Error(await res.text());
    return res.status === 204 ? null : await res.json();
  }
  if (document.querySelector("[data-email-callback]")) {
    (async () => {
      const q = new URLSearchParams(location.search);
      const e = document.getElementById("error");
      const fail = (m) => {
        if (!e)
          return;
        e.hidden = false;
        e.textContent = m;
      };
      const oauthErr = q.get("error");
      if (oauthErr)
        return fail("Google said: " + oauthErr);
      const res = await fetch("/api/gmail/connect", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ code: q.get("code"), state: q.get("state") })
      });
      if (res.status === 401) {
        location.href = "/login?next=" + encodeURIComponent(location.pathname + location.search);
        return;
      }
      if (!res.ok)
        return fail(await res.text());
      location.replace("/workflows/email");
    })();
  } else {
    document.getElementById("connect")?.addEventListener("click", async () => {
      try {
        const s = await api("POST", "/api/gmail/sign-in", {});
        if (!s)
          return;
        if (!s.paste) {
          location.href = s.url;
          return;
        }
        window.open(s.url, "_blank", "noopener");
        const paste = document.getElementById("paste");
        if (paste)
          paste.hidden = false;
        document.getElementById("paste-url")?.focus();
      } catch (e) {
        err(e instanceof Error ? e.message : String(e));
      }
    });
    document.getElementById("paste-go")?.addEventListener("click", async () => {
      try {
        const urlInput = document.getElementById("paste-url");
        await api("POST", "/api/gmail/connect", { url: urlInput?.value ?? "" });
        location.reload();
      } catch (e) {
        err(e instanceof Error ? e.message : String(e));
      }
    });
    document.getElementById("save-owners")?.addEventListener("click", async (ev) => {
      const ownersInput = document.getElementById("owners");
      const owners = (ownersInput?.value ?? "").split(/[\s,]+/).filter(Boolean);
      const btn = ev.currentTarget;
      try {
        await api("PUT", "/api/gmail/owners", { owners });
        if (btn) {
          btn.textContent = "Saved";
          setTimeout(() => {
            btn.textContent = "Save";
          }, 1500);
        }
      } catch (e) {
        err(e instanceof Error ? e.message : String(e));
      }
    });
    document.getElementById("disconnect")?.addEventListener("click", async () => {
      if (!confirm("Disconnect this mailbox? Its email stops starting runs."))
        return;
      try {
        await api("DELETE", "/api/gmail");
        location.reload();
      } catch (e) {
        err(e instanceof Error ? e.message : String(e));
      }
    });
  }
})();
