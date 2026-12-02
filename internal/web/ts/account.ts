// Login, signup, and account settings pages (/login, /account).

import { wireHostArchiveButtons } from "./lib/hostarchive";


const jsonHeaders = { "Content-Type": "application/json" };

// Login & signup forms (/login).
for (const [id, path] of [
  ["login", "/api/session"],
  ["signup", "/api/accounts"],
] as const) {
  const form = document.getElementById(id) as HTMLFormElement | null;
  if (!form) continue;
  form.addEventListener("submit", async (e) => {
    e.preventDefault();
    const out = document.getElementById(id + "-progress");
    const usernameEl = form.elements.namedItem("username") as HTMLInputElement | null;
    const passwordEl = form.elements.namedItem("password") as HTMLInputElement | null;
    const next = form.dataset.next ?? "";
    const res = await fetch(path, {
      method: "POST",
      headers: jsonHeaders,
      body: JSON.stringify({
        username: usernameEl?.value ?? "",
        password: passwordEl?.value ?? "",
        next: next.split(/[?#]/, 1)[0],
      }),
    });
    if (res.ok) {
      location.href = next || "/";
      return;
    }
    if (out) {
      out.className = "progress warn";
      out.textContent = await res.text();
    }
  });
}

// Account settings (/account).
const mcpCreate = document.getElementById("mcp-create") as HTMLButtonElement | null;
const mcpSecret = document.getElementById("mcp-secret");
const mcpValue = document.getElementById("mcp-token-value") as HTMLInputElement | null;
const mcpOut = document.getElementById("mcp-progress");
const mcpTokens = document.getElementById("mcp-tokens");
const mcpUrl = document.getElementById("mcp-url") as HTMLInputElement | null;

if (mcpCreate && mcpSecret && mcpValue && mcpOut && mcpTokens && mcpUrl) {
  let shownTokenID = "";
  mcpUrl.value = location.origin + "/mcp";

  const hideMCPToken = (): void => {
    mcpValue.value = "";
    shownTokenID = "";
    mcpSecret.hidden = true;
    mcpCreate.disabled = false;
  };
  document.getElementById("mcp-dismiss")?.addEventListener("click", hideMCPToken);
  window.addEventListener("pagehide", hideMCPToken);

  const mcpWarning = (err: unknown): void => {
    mcpOut.className = "progress warn";
    mcpOut.textContent = err instanceof Error ? err.message : String(err);
  };

  async function refreshMCPTokens(): Promise<void> {
    const query = mcpTokens?.dataset.mcpTokensSql ?? "";
    const res = await fetch("/api/sql", {
      method: "POST",
      headers: jsonHeaders,
      body: JSON.stringify({ query, limit: 10000 }),
    });
    if (!res.ok) throw new Error("Could not refresh tokens: " + (await res.text()));
    const data = (await res.json()) as {
      rows: [string, string, string, boolean][];
      truncated?: boolean;
    };
    mcpTokens!.replaceChildren();
    for (const [id, created, expires, active] of data.rows) {
      const row = document.createElement("tr");
      row.dataset.tokenId = id;
      for (const [text, at] of [
        [id, ""],
        ["", created],
        ["", expires],
        [active ? "active" : "expired", ""],
      ] as const) {
        const cell = document.createElement("td");
        if (at) {
          // a time, in the reader's zone (localtime.js)
          const t = document.createElement("time");
          t.dateTime = new Date(at).toISOString();
          t.dataset.format = "minute";
          t.textContent = t.dateTime;
          cell.className = "meta";
          cell.append(t);
          globalThis.localTime?.scan(t);
        } else {
          cell.textContent = text;
        }
        row.append(cell);
      }
      const cell = document.createElement("td");
      const button = document.createElement("button");
      button.type = "button";
      button.className = "btn ghost sm mcp-revoke";
      button.dataset.tokenId = id;
      button.textContent = "Revoke";
      cell.append(button);
      row.append(cell);
      mcpTokens!.append(row);
    }
    if (!data.rows.length) {
      const row = document.createElement("tr");
      const cell = document.createElement("td");
      cell.colSpan = 5;
      cell.textContent = "No MCP tokens yet.";
      row.append(cell);
      mcpTokens!.append(row);
    }
    if (data.truncated) {
      throw new Error("Token list limited to 10000. Revoke unused tokens and reload to see more.");
    }
  }

  mcpCreate.addEventListener("click", async () => {
    mcpCreate.disabled = true;
    mcpOut.textContent = "Creating token…";
    mcpOut.className = "progress meta";
    try {
      const res = await fetch("/api/mcp-tokens", { method: "POST", headers: jsonHeaders, body: "{}" });
      if (!res.ok) throw new Error(await res.text());
      const token = (await res.json()) as { id: string; token: string; expiresAt: string };
      shownTokenID = token.id;
      mcpValue.value = token.token;
      mcpSecret.hidden = false;
      mcpOut.textContent = "Token created. Expires " + new Date(token.expiresAt).toLocaleString() + ".";
      mcpValue.focus();
      mcpValue.select();
      await refreshMCPTokens();
    } catch (err) {
      mcpWarning(err);
    } finally {
      mcpCreate.disabled = !mcpSecret.hidden;
    }
  });

  mcpTokens.addEventListener("click", async (e) => {
    const target = e.target;
    if (!(target instanceof Element)) return;
    const button = target.closest<HTMLButtonElement>("button.mcp-revoke");
    if (!button || button.disabled || !confirm("Revoke this MCP token? Clients using it will lose access.")) return;
    button.disabled = true;
    try {
      const res = await fetch("/api/mcp-tokens/" + encodeURIComponent(button.dataset.tokenId ?? ""), {
        method: "DELETE",
      });
      if (!res.ok) throw new Error(await res.text());
      if (shownTokenID === button.dataset.tokenId) hideMCPToken();
      mcpOut.className = "progress meta";
      mcpOut.textContent = "Token revoked.";
      await refreshMCPTokens();
    } catch (err) {
      mcpWarning(err);
    } finally {
      button.disabled = false;
    }
  });

  async function send(
    method: string,
    path: string,
    body: unknown,
    out: HTMLElement | null,
    done: (res: Response) => void | Promise<void>,
  ): Promise<void> {
    const res = await fetch(path, {
      method,
      headers: body ? jsonHeaders : {},
      body: body ? JSON.stringify(body) : undefined,
    });
    if (res.ok) {
      await done(res);
      return;
    }
    if (out) {
      out.className = "progress warn";
      out.textContent = await res.text();
    } else {
      alert(await res.text());
    }
  }

  document.getElementById("sign-out")?.addEventListener("click", () => {
    void send("DELETE", "/api/session", null, null, () => {
      location.href = "/login";
    });
  });

  for (const b of document.querySelectorAll<HTMLButtonElement>("button.remove")) {
    b.addEventListener("click", () => {
      const host = b.dataset.host ?? "";
      if (
        !confirm(
          "Remove " +
            host +
            "? Its key stops working, and what it reported is deleted. It asks to join again with a new code.",
        )
      ) {
        return;
      }
      void send("DELETE", "/api/hosts/" + encodeURIComponent(host), null, null, () => location.reload());
    });
  }

  wireHostArchiveButtons(document, document.getElementById("hosts-progress"));

  for (const c of document.querySelectorAll<HTMLInputElement>("input.intermittent")) {
    c.addEventListener("change", () => {
      c.disabled = true;
      const host = c.dataset.intermittentHost ?? "";
      void send("POST", "/api/hosts/" + encodeURIComponent(host) + "/intermittent", { intermittent: c.checked }, null, () =>
        location.reload(),
      ).finally(() => {
        c.disabled = false;
      });
    });
  }

  const claimForm = document.getElementById("claim") as HTMLFormElement | null;
  claimForm?.addEventListener("submit", (e) => {
    e.preventDefault();
    const out = document.getElementById("claim-progress");
    const codeEl = claimForm.elements.namedItem("code") as HTMLInputElement | null;
    void send("POST", "/api/host-enrollments/claim", { code: codeEl?.value ?? "" }, out, async (res) => {
      const { host } = (await res.json()) as { host: string };
      if (out) {
        out.className = "progress meta";
        out.textContent = host + " joined. It connects within a few seconds.";
      }
      setTimeout(() => location.reload(), 3000);
    });
  });

  const passwordForm = document.getElementById("password") as HTMLFormElement | null;
  passwordForm?.addEventListener("submit", (e) => {
    e.preventDefault();
    const out = document.getElementById("password-progress");
    const curEl = passwordForm.elements.namedItem("current") as HTMLInputElement | null;
    const newEl = passwordForm.elements.namedItem("new") as HTMLInputElement | null;
    void send(
      "PUT",
      "/api/account/password",
      { current: curEl?.value ?? "", password: newEl?.value ?? "" },
      out,
      () => {
        passwordForm.reset();
        if (out) {
          out.className = "progress meta";
          out.textContent = "Password changed.";
        }
        hideMCPToken();
        refreshMCPTokens().catch(mcpWarning);
      },
    );
  });

  // Per-account Grimm phone notifications toggle.
  const grimmNotifyToggle = document.getElementById("grimm-phone-notify") as HTMLInputElement | null;
  if (grimmNotifyToggle) {
    const gnOut = document.getElementById("grimm-notify-progress");
    grimmNotifyToggle.addEventListener("change", () => {
      grimmNotifyToggle.disabled = true;
      void send("PUT", "/api/account/grimm-notifications", { enabled: grimmNotifyToggle.checked }, gnOut, () => {
        if (gnOut) {
          gnOut.className = "progress meta";
          gnOut.textContent = grimmNotifyToggle.checked
            ? "Grimm phone notifications enabled."
            : "Grimm phone notifications paused.";
        }
      }).finally(() => {
        grimmNotifyToggle.disabled = false;
      });
    });
  }

  // Web Push notifications on this device (when VAPID is configured on the server).
  (() => {
    const panel = document.getElementById("push-panel");
    const vapidKey = panel?.dataset.vapid || "";
    if (!vapidKey) return;
    const toggle = document.getElementById("push-toggle") as HTMLButtonElement | null;
    const testBtn = document.getElementById("push-test") as HTMLButtonElement | null;
    const out = document.getElementById("push-progress");
    const list = document.getElementById("push-subs");
    if (!toggle || !testBtn || !out || !list) return;

    function setMsg(text: string, warn: boolean): void {
      out!.className = warn ? "progress warn" : "progress meta";
      out!.textContent = text;
    }

    if (/IntelligenceAndroid\//i.test(navigator.userAgent || "")) {
      toggle.disabled = true;
      toggle.textContent = "Handled by Android app";
      testBtn.hidden = true;
      setMsg("Notifications are handled natively by the Intelligence Android app.", false);
      return;
    }

    function b64ToBytes(str: string): Uint8Array<ArrayBuffer> {
      const pad = "=".repeat((4 - (str.length % 4)) % 4);
      const bin = atob((str + pad).replace(/-/g, "+").replace(/_/g, "/"));
      const bytes = new Uint8Array(new ArrayBuffer(bin.length));
      for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i);
      return bytes;
    }

    async function refreshPushSubs(): Promise<void> {
      const query = panel?.dataset.pushSubsSql ?? "";
      const res = await fetch("/api/sql", {
        method: "POST",
        headers: jsonHeaders,
        body: JSON.stringify({ query, limit: 1000 }),
      });
      if (!res.ok) return;
      const data = (await res.json()) as {
        rows: [string, string, string | null, string, string | null, string | null][];
      };
      list!.replaceChildren();
      for (const [id, host, ua, created, lastSent, lastErr] of data.rows) {
        const row = document.createElement("tr");
        row.dataset.subId = id;
        const dev = document.createElement("td");
        dev.textContent = ua || "Unknown device";
        if (lastErr) {
          const e = document.createElement("div");
          e.className = "meta";
          e.textContent = lastErr;
          dev.append(e);
        }
        const svc = document.createElement("td");
        svc.className = "meta";
        const code = document.createElement("code");
        code.textContent = host;
        svc.append(code);
        const add = document.createElement("td");
        add.className = "meta";
        const t1 = document.createElement("time");
        t1.dateTime = new Date(created).toISOString();
        t1.dataset.format = "minute";
        t1.textContent = t1.dateTime;
        add.append(t1);
        globalThis.localTime?.scan(t1);
        const sent = document.createElement("td");
        sent.className = "meta";
        if (lastSent) {
          const t2 = document.createElement("time");
          t2.dateTime = new Date(lastSent).toISOString();
          t2.dataset.format = "minute";
          t2.textContent = t2.dateTime;
          sent.append(t2);
          globalThis.localTime?.scan(t2);
        } else {
          sent.textContent = "never";
        }
        const act = document.createElement("td");
        const btn = document.createElement("button");
        btn.type = "button";
        btn.className = "btn ghost sm push-remove";
        btn.dataset.subId = id;
        btn.textContent = "Remove";
        act.append(btn);
        row.append(dev, svc, add, sent, act);
        list!.append(row);
      }
      if (!data.rows.length) {
        const row = document.createElement("tr");
        const cell = document.createElement("td");
        cell.colSpan = 5;
        cell.className = "meta";
        cell.textContent = "No devices subscribed yet.";
        row.append(cell);
        list!.append(row);
      }
    }

    let currentSub: PushSubscription | null = null;
    function renderState(): void {
      if (!("serviceWorker" in navigator) || !("PushManager" in window) || !("Notification" in window)) {
        toggle!.disabled = true;
        toggle!.textContent = "Unsupported in this browser";
        testBtn!.hidden = true;
        setMsg("This browser does not support Web Push notifications (HTTPS is required).", false);
        return;
      }
      if (Notification.permission === "denied") {
        toggle!.disabled = true;
        toggle!.textContent = "Notifications blocked";
        testBtn!.hidden = true;
        setMsg("Notifications are blocked in your browser settings for this site.", true);
        return;
      }
      toggle!.disabled = false;
      if (currentSub) {
        toggle!.className = "btn";
        toggle!.textContent = "Disable on this device";
        testBtn!.hidden = false;
      } else {
        toggle!.className = "btn primary";
        toggle!.textContent = "Enable notifications on this device";
        testBtn!.hidden = true;
      }
    }

    async function syncDevice(): Promise<void> {
      if (!("serviceWorker" in navigator) || !("PushManager" in window)) {
        renderState();
        return;
      }
      try {
        const reg = await navigator.serviceWorker.register("/sw.js", { scope: "/" });
        await navigator.serviceWorker.ready;
        currentSub = await reg.pushManager.getSubscription();
        renderState();
      } catch (err) {
        toggle!.disabled = true;
        toggle!.textContent = "Notifications unavailable";
        setMsg("Could not initialize service worker: " + (err instanceof Error ? err.message : String(err)), true);
      }
    }

    toggle.addEventListener("click", async () => {
      toggle.disabled = true;
      try {
        const reg = await navigator.serviceWorker.ready;
        if (currentSub) {
          const ep = currentSub.endpoint;
          await fetch("/api/push-subscriptions", {
            method: "DELETE",
            headers: jsonHeaders,
            body: JSON.stringify({ endpoint: ep }),
          });
          await currentSub.unsubscribe();
          currentSub = null;
          setMsg("Notifications disabled on this device.", false);
        } else {
          const perm = await Notification.requestPermission();
          if (perm !== "granted") {
            renderState();
            setMsg("Notification permission was not granted.", true);
            return;
          }
          const sub = await reg.pushManager.subscribe({
            userVisibleOnly: true,
            applicationServerKey: b64ToBytes(vapidKey),
          });
          const payload = sub.toJSON();
          const res = await fetch("/api/push-subscriptions", {
            method: "POST",
            headers: jsonHeaders,
            body: JSON.stringify({ endpoint: payload.endpoint, keys: payload.keys }),
          });
          if (!res.ok) {
            await sub.unsubscribe().catch(() => {});
            throw new Error(await res.text());
          }
          currentSub = sub;
          setMsg("Notifications enabled on this device.", false);
        }
        renderState();
        await refreshPushSubs();
      } catch (err) {
        renderState();
        setMsg("Notification error: " + (err instanceof Error ? err.message : String(err)), true);
      }
    });

    testBtn.addEventListener("click", async () => {
      testBtn.disabled = true;
      setMsg("Sending test notification…", false);
      try {
        const res = await fetch("/api/push-subscriptions/test", { method: "POST", headers: jsonHeaders, body: "{}" });
        if (!res.ok) throw new Error(await res.text());
        const r = (await res.json()) as { sent: number };
        setMsg("Sent test notification to " + r.sent + (r.sent === 1 ? " device." : " devices."), false);
        await refreshPushSubs();
      } catch (err) {
        setMsg("Test notification failed: " + (err instanceof Error ? err.message : String(err)), true);
      } finally {
        testBtn.disabled = false;
      }
    });

    list.addEventListener("click", async (e) => {
      const target = e.target;
      if (!(target instanceof Element)) return;
      const btn = target.closest<HTMLButtonElement>("button.push-remove");
      if (!btn || btn.disabled) return;
      btn.disabled = true;
      try {
        const res = await fetch("/api/push-subscriptions/" + encodeURIComponent(btn.dataset.subId ?? ""), {
          method: "DELETE",
        });
        if (!res.ok) throw new Error(await res.text());
        setMsg("Device removed.", false);
        await refreshPushSubs();
      } catch (err) {
        setMsg(err instanceof Error ? err.message : String(err), true);
        btn.disabled = false;
      }
    });

    void syncDevice();
  })();
}
