(() => {
  // internal/web/ts/lib/gatewaytokens.ts
  var jsonHeaders = { "Content-Type": "application/json" };
  function timeCell(at, empty) {
    const cell = document.createElement("td");
    cell.className = "meta";
    if (!at) {
      cell.textContent = empty;
      return cell;
    }
    const t = document.createElement("time");
    t.dateTime = new Date(at).toISOString();
    t.dataset.format = "minute";
    t.textContent = t.dateTime;
    cell.append(t);
    globalThis.localTime?.scan(t);
    return cell;
  }
  function renderClientTokens(list, rows) {
    list.replaceChildren();
    for (const [id, name, host, providers, capTokens, created, lastUsed, expires] of rows) {
      const row = document.createElement("tr");
      row.dataset.tokenId = id;
      const nameCell = document.createElement("td");
      const b = document.createElement("b");
      b.textContent = name;
      nameCell.append(b);
      if (capTokens !== null) {
        const cap = document.createElement("div");
        cap.className = "meta";
        cap.textContent = "cap " + capTokens.toLocaleString("en-US") + " tokens";
        nameCell.append(cap);
      }
      const hostCell = document.createElement("td");
      hostCell.textContent = host;
      const providersCell = document.createElement("td");
      providersCell.className = "meta";
      providersCell.textContent = (providers ?? []).join(", ");
      const actions = document.createElement("td");
      const button = document.createElement("button");
      button.type = "button";
      button.className = "btn ghost sm gateway-token-revoke";
      button.dataset.tokenId = id;
      button.textContent = "Revoke";
      actions.append(button);
      row.append(nameCell, hostCell, providersCell, timeCell(created, ""), timeCell(lastUsed, "never"), timeCell(expires, ""), actions);
      list.append(row);
    }
    if (!rows.length) {
      const row = document.createElement("tr");
      const cell = document.createElement("td");
      cell.colSpan = 7;
      cell.className = "meta";
      cell.textContent = "No client gateway tokens yet.";
      row.append(cell);
      list.append(row);
    }
  }
  function clientTokenRequest(form) {
    const value = (name) => form.elements.namedItem(name)?.value.trim() ?? "";
    const providers = Array.from(form.querySelectorAll('input[name="providers"]:checked')).map((i) => i.value);
    const body = {
      name: value("name"),
      host: value("host"),
      providers,
      ttl_days: Number(value("ttl_days") || "365")
    };
    const cap = value("cap_tokens");
    if (cap !== "")
      body.cap_tokens = Number(cap);
    return body;
  }
  function wireClientGatewayTokens() {
    const form = document.getElementById("gateway-token-create");
    const list = document.getElementById("gateway-tokens-list");
    const out = document.getElementById("gateway-token-progress");
    const secret = document.getElementById("gateway-token-secret");
    const value = document.getElementById("gateway-token-value");
    const submit = document.getElementById("gateway-token-submit");
    if (!form || !list || !out || !secret || !value || !submit)
      return;
    const warn = (err) => {
      out.className = "progress warn";
      out.textContent = err instanceof Error ? err.message : String(err);
    };
    const note = (text) => {
      out.className = "progress meta";
      out.textContent = text;
    };
    let shownID = "";
    const hide = () => {
      value.value = "";
      shownID = "";
      secret.hidden = true;
      submit.disabled = false;
    };
    document.getElementById("gateway-token-dismiss")?.addEventListener("click", hide);
    window.addEventListener("pagehide", hide);
    const refresh = async () => {
      const res = await fetch("/api/sql", {
        method: "POST",
        headers: jsonHeaders,
        body: JSON.stringify({ query: list.dataset.gatewayTokensSql ?? "", limit: 1000 })
      });
      if (!res.ok)
        throw new Error("Could not refresh gateway tokens: " + await res.text());
      const data = await res.json();
      renderClientTokens(list, data.rows);
    };
    form.addEventListener("submit", async (e) => {
      e.preventDefault();
      const body = clientTokenRequest(form);
      if (!body.providers.length) {
        warn("Pick at least one provider.");
        return;
      }
      submit.disabled = true;
      note("Creating gateway token…");
      try {
        const res = await fetch("/api/gateway-tokens", { method: "POST", headers: jsonHeaders, body: JSON.stringify(body) });
        if (!res.ok)
          throw new Error(await res.text());
        const token = await res.json();
        shownID = token.credential_id;
        value.value = token.token;
        secret.hidden = false;
        note("Gateway token created for " + token.host + ". Expires " + new Date(token.expires_at).toLocaleString() + ".");
        value.focus();
        value.select();
        for (const field of ["name", "cap_tokens"]) {
          const input = form.elements.namedItem(field);
          if (input)
            input.value = "";
        }
        await refresh();
      } catch (err) {
        warn(err);
      } finally {
        submit.disabled = !secret.hidden;
      }
    });
    list.addEventListener("click", async (e) => {
      const target = e.target;
      if (!(target instanceof Element))
        return;
      const button = target.closest("button.gateway-token-revoke");
      if (!button || button.disabled || !confirm("Revoke this gateway token? Clients using it stop working at once."))
        return;
      button.disabled = true;
      try {
        const id = button.dataset.tokenId ?? "";
        const res = await fetch("/api/gateway-tokens/" + encodeURIComponent(id) + "/revoke", {
          method: "POST",
          headers: jsonHeaders,
          body: "{}"
        });
        if (!res.ok)
          throw new Error(await res.text());
        if (shownID === id)
          hide();
        note("Gateway token revoked.");
        await refresh();
      } catch (err) {
        warn(err);
        button.disabled = false;
      }
    });
  }

  // internal/web/ts/lib/offline_clear.ts
  var SHELL_CACHE = "intelligence-shell-v1";
  var CACHE_PREFIX = "bots-next:cache:";
  var SIGNOUT_SENTINEL = "bots-next:signout-signal";
  var CHANNEL_NAME = "intelligence-offline";
  var LOCAL_EVENT = "intelligence:offline-cleared";
  function notifyCleared() {
    try {
      window.dispatchEvent(new CustomEvent(LOCAL_EVENT));
    } catch {}
    try {
      if (typeof BroadcastChannel !== "undefined") {
        const ch = new BroadcastChannel(CHANNEL_NAME);
        ch.postMessage({ type: "cleared" });
        ch.close();
      }
    } catch {}
    try {
      localStorage.setItem(SIGNOUT_SENTINEL, String(Date.now()));
      localStorage.removeItem(SIGNOUT_SENTINEL);
    } catch {}
  }
  async function clearOfflineData() {
    notifyCleared();
    try {
      const keys = Object.keys(localStorage).filter((k) => k.startsWith(CACHE_PREFIX));
      for (const k of keys)
        localStorage.removeItem(k);
    } catch {}
    if (typeof caches !== "undefined") {
      await caches.delete(SHELL_CACHE).catch(() => {});
    }
  }

  // internal/web/ts/lib/hostarchive.ts
  var archiveConfirm = (host) => "Archive " + host + "? It leaves Host monitoring, the machines page and the host pickers, and gets no new work, even if it reports again. Its key and history stay, and Unarchive brings it back.";
  async function setHostArchived(host, archived, out, reload = () => location.reload()) {
    const res = await fetch("/api/hosts/" + encodeURIComponent(host) + "/archived", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ archived })
    });
    if (res.ok) {
      reload();
      return true;
    }
    const text = (await res.text()).trim();
    if (out) {
      out.className = "progress warn";
      out.textContent = text;
    } else {
      alert(text);
    }
    return false;
  }
  function wireHostArchiveButtons(root, out, ask = (msg) => confirm(msg)) {
    for (const b of root.querySelectorAll("button[data-archive-host], button[data-unarchive-host]")) {
      b.addEventListener("click", () => {
        const archive = b.dataset.archiveHost !== undefined;
        const host = (archive ? b.dataset.archiveHost : b.dataset.unarchiveHost) ?? "";
        if (archive && !ask(archiveConfirm(host)))
          return;
        b.disabled = true;
        setHostArchived(host, archive, out).finally(() => {
          b.disabled = false;
        });
      });
    }
  }

  // internal/web/ts/lib/hostremove.ts
  var chats = (n) => n === 1 ? "1 saved agent chat" : n.toLocaleString("en-US") + " saved agent chats";
  var removeWarning = (host, saved, archived) => "Its key stops working and everything " + host + " reported is deleted for good" + (saved > 0 ? ", including " + chats(saved) : ". It has no saved agent chats") + ". " + (saved > 0 ? archived ? "It is archived, which keeps them. " : "To keep them, archive the host instead. " : "") + "A removed host can only join again with a new code.";
  function wireHostRemoveButtons(root, out, reload = () => location.reload()) {
    const dialog = root.getElementById("remove-host");
    if (!dialog)
      return;
    const part = (name) => dialog.querySelector("[data-part=" + name + "]");
    const archive = part("archive");
    const remove = part("remove");
    const progress = part("progress");
    let host = "";
    for (const b of root.querySelectorAll("button.remove[data-host]")) {
      b.addEventListener("click", () => {
        host = b.dataset.host ?? "";
        const saved = Number(b.dataset.chats ?? "0");
        const archived = b.dataset.archived === "true";
        part("title").textContent = "Remove " + host + "?";
        part("warning").textContent = removeWarning(host, saved, archived);
        remove.textContent = saved > 0 ? "Remove and delete " + chats(saved).replace(" saved agent", "") : "Remove";
        archive.hidden = archived;
        progress.textContent = "";
        dialog.showModal();
      });
    }
    part("cancel").addEventListener("click", () => dialog.close());
    archive.addEventListener("click", () => {
      archive.disabled = true;
      setHostArchived(host, true, progress, reload).finally(() => {
        archive.disabled = false;
      });
    });
    remove.addEventListener("click", () => {
      remove.disabled = true;
      (async () => {
        const res = await fetch("/api/hosts/" + encodeURIComponent(host), { method: "DELETE" });
        if (res.ok) {
          dialog.close();
          if (out)
            out.textContent = "";
          reload();
          return;
        }
        progress.className = "progress warn";
        progress.textContent = (await res.text()).trim();
      })().finally(() => {
        remove.disabled = false;
      });
    });
  }

  // internal/web/ts/lib/sqltokens.ts
  var jsonHeaders2 = { "Content-Type": "application/json" };
  function timeCell2(at, empty) {
    const cell = document.createElement("td");
    cell.className = "meta";
    if (!at) {
      cell.textContent = empty;
      return cell;
    }
    const t = document.createElement("time");
    t.dateTime = new Date(at).toISOString();
    t.dataset.format = "minute";
    t.textContent = t.dateTime;
    cell.append(t);
    globalThis.localTime?.scan(t);
    return cell;
  }
  function renderSQLTokens(list, rows) {
    list.replaceChildren();
    for (const [id, name, prefix, created, lastUsed, expires] of rows) {
      const row = document.createElement("tr");
      row.dataset.tokenId = id;
      const nameCell = document.createElement("td");
      const b = document.createElement("b");
      b.textContent = name;
      nameCell.append(b);
      const prefixCell = document.createElement("td");
      prefixCell.className = "meta";
      const code = document.createElement("code");
      code.textContent = prefix + "…";
      prefixCell.append(code);
      const actions = document.createElement("td");
      const button = document.createElement("button");
      button.type = "button";
      button.className = "btn ghost sm sql-token-revoke";
      button.dataset.tokenId = id;
      button.textContent = "Revoke";
      actions.append(button);
      row.append(nameCell, prefixCell, timeCell2(created, ""), timeCell2(lastUsed, "never"), timeCell2(expires, ""), actions);
      list.append(row);
    }
    if (!rows.length) {
      const row = document.createElement("tr");
      const cell = document.createElement("td");
      cell.colSpan = 6;
      cell.className = "meta";
      cell.textContent = "No read-only SQL tokens yet.";
      row.append(cell);
      list.append(row);
    }
  }
  function wireSQLTokens() {
    const form = document.getElementById("sql-token-create");
    const list = document.getElementById("sql-tokens-list");
    const out = document.getElementById("sql-token-progress");
    const secret = document.getElementById("sql-token-secret");
    const value = document.getElementById("sql-token-value");
    const submit = document.getElementById("sql-token-submit");
    if (!form || !list || !out || !secret || !value || !submit)
      return;
    const warn = (err) => {
      out.className = "progress warn";
      out.textContent = err instanceof Error ? err.message : String(err);
    };
    const note = (text) => {
      out.className = "progress meta";
      out.textContent = text;
    };
    let shownID = "";
    const hide = () => {
      value.value = "";
      shownID = "";
      secret.hidden = true;
      submit.disabled = false;
    };
    document.getElementById("sql-token-dismiss")?.addEventListener("click", hide);
    window.addEventListener("pagehide", hide);
    const refresh = async () => {
      const res = await fetch("/api/sql", {
        method: "POST",
        headers: jsonHeaders2,
        body: JSON.stringify({ query: list.dataset.sqlTokensSql ?? "", limit: 1000 })
      });
      if (!res.ok)
        throw new Error("Could not refresh SQL tokens: " + await res.text());
      const data = await res.json();
      renderSQLTokens(list, data.rows);
    };
    form.addEventListener("submit", async (e) => {
      e.preventDefault();
      const nameEl = form.elements.namedItem("name");
      const daysEl = form.elements.namedItem("ttl_days");
      const body = {
        name: nameEl?.value.trim() ?? "",
        ttl_days: Number(daysEl?.value.trim() || "365")
      };
      submit.disabled = true;
      note("Creating SQL token…");
      try {
        const res = await fetch("/api/sql-tokens", { method: "POST", headers: jsonHeaders2, body: JSON.stringify(body) });
        if (!res.ok)
          throw new Error(await res.text());
        const token = await res.json();
        shownID = token.id;
        value.value = token.token;
        secret.hidden = false;
        note("Read-only SQL token created. Expires " + new Date(token.expires_at).toLocaleString() + ".");
        value.focus();
        value.select();
        if (nameEl)
          nameEl.value = "";
        await refresh();
      } catch (err) {
        warn(err);
      } finally {
        submit.disabled = !secret.hidden;
      }
    });
    list.addEventListener("click", async (e) => {
      const target = e.target;
      if (!(target instanceof Element))
        return;
      const button = target.closest("button.sql-token-revoke");
      if (!button || button.disabled || !confirm("Revoke this read-only SQL token? Clients using it stop working at once."))
        return;
      button.disabled = true;
      try {
        const id = button.dataset.tokenId ?? "";
        const res = await fetch("/api/sql-tokens/" + encodeURIComponent(id) + "/revoke", {
          method: "POST",
          headers: jsonHeaders2,
          body: "{}"
        });
        if (!res.ok)
          throw new Error(await res.text());
        if (shownID === id)
          hide();
        note("Read-only SQL token revoked.");
        await refresh();
      } catch (err) {
        warn(err);
        button.disabled = false;
      }
    });
  }

  // internal/web/ts/account.ts
  var jsonHeaders3 = { "Content-Type": "application/json" };
  if (document.getElementById("login")) {
    clearOfflineData();
  }
  for (const [id, path] of [
    ["login", "/api/session"],
    ["signup", "/api/accounts"]
  ]) {
    const form = document.getElementById(id);
    if (!form)
      continue;
    form.addEventListener("submit", async (e) => {
      e.preventDefault();
      const out = document.getElementById(id + "-progress");
      const usernameEl = form.elements.namedItem("username");
      const passwordEl = form.elements.namedItem("password");
      const next = form.dataset.next ?? "";
      const res = await fetch(path, {
        method: "POST",
        headers: jsonHeaders3,
        body: JSON.stringify({
          username: usernameEl?.value ?? "",
          password: passwordEl?.value ?? "",
          next: next.split(/[?#]/, 1)[0]
        })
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
  wireClientGatewayTokens();
  wireSQLTokens();
  var mcpCreate = document.getElementById("mcp-create");
  var mcpSecret = document.getElementById("mcp-secret");
  var mcpValue = document.getElementById("mcp-token-value");
  var mcpOut = document.getElementById("mcp-progress");
  var mcpTokens = document.getElementById("mcp-tokens");
  var mcpUrl = document.getElementById("mcp-url");
  if (mcpCreate && mcpSecret && mcpValue && mcpOut && mcpTokens && mcpUrl) {
    let shownTokenID = "";
    mcpUrl.value = location.origin + "/mcp";
    const hideMCPToken = () => {
      mcpValue.value = "";
      shownTokenID = "";
      mcpSecret.hidden = true;
      mcpCreate.disabled = false;
    };
    document.getElementById("mcp-dismiss")?.addEventListener("click", hideMCPToken);
    window.addEventListener("pagehide", hideMCPToken);
    const mcpWarning = (err) => {
      mcpOut.className = "progress warn";
      mcpOut.textContent = err instanceof Error ? err.message : String(err);
    };
    async function refreshMCPTokens() {
      const query = mcpTokens?.dataset.mcpTokensSql ?? "";
      const res = await fetch("/api/sql", {
        method: "POST",
        headers: jsonHeaders3,
        body: JSON.stringify({ query, limit: 1e4 })
      });
      if (!res.ok)
        throw new Error("Could not refresh tokens: " + await res.text());
      const data = await res.json();
      mcpTokens.replaceChildren();
      for (const [id, created, expires, active] of data.rows) {
        const row = document.createElement("tr");
        row.dataset.tokenId = id;
        for (const [text, at] of [
          [id, ""],
          ["", created],
          ["", expires],
          [active ? "active" : "expired", ""]
        ]) {
          const cell = document.createElement("td");
          if (at) {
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
        mcpTokens.append(row);
      }
      if (!data.rows.length) {
        const row = document.createElement("tr");
        const cell = document.createElement("td");
        cell.colSpan = 5;
        cell.textContent = "No MCP tokens yet.";
        row.append(cell);
        mcpTokens.append(row);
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
        const res = await fetch("/api/mcp-tokens", { method: "POST", headers: jsonHeaders3, body: "{}" });
        if (!res.ok)
          throw new Error(await res.text());
        const token = await res.json();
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
      if (!(target instanceof Element))
        return;
      const button = target.closest("button.mcp-revoke");
      if (!button || button.disabled || !confirm("Revoke this MCP token? Clients using it will lose access."))
        return;
      button.disabled = true;
      try {
        const res = await fetch("/api/mcp-tokens/" + encodeURIComponent(button.dataset.tokenId ?? ""), {
          method: "DELETE"
        });
        if (!res.ok)
          throw new Error(await res.text());
        if (shownTokenID === button.dataset.tokenId)
          hideMCPToken();
        mcpOut.className = "progress meta";
        mcpOut.textContent = "Token revoked.";
        await refreshMCPTokens();
      } catch (err) {
        mcpWarning(err);
      } finally {
        button.disabled = false;
      }
    });
    async function send(method, path, body, out, done) {
      const res = await fetch(path, {
        method,
        headers: body ? jsonHeaders3 : {},
        body: body ? JSON.stringify(body) : undefined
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
      send("DELETE", "/api/session", null, null, async () => {
        await clearOfflineData();
        location.href = "/login";
      });
    });
    wireHostRemoveButtons(document, document.getElementById("hosts-progress"));
    wireHostArchiveButtons(document, document.getElementById("hosts-progress"));
    for (const c of document.querySelectorAll("input.intermittent, input.bot-turns")) {
      c.addEventListener("change", () => {
        c.disabled = true;
        const bots = c.dataset.botTurnsHost;
        const path = "/api/hosts/" + encodeURIComponent(bots ?? c.dataset.intermittentHost ?? "") + (bots === undefined ? "/intermittent" : "/bot-turns");
        const body = bots === undefined ? { intermittent: c.checked } : { allowed: c.checked };
        send("POST", path, body, null, () => location.reload()).finally(() => {
          c.disabled = false;
        });
      });
    }
    const claimForm = document.getElementById("claim");
    claimForm?.addEventListener("submit", (e) => {
      e.preventDefault();
      const out = document.getElementById("claim-progress");
      const codeEl = claimForm.elements.namedItem("code");
      send("POST", "/api/host-enrollments/claim", { code: codeEl?.value ?? "" }, out, async (res) => {
        const { host } = await res.json();
        if (out) {
          out.className = "progress meta";
          out.textContent = host + " joined. It connects within a few seconds.";
        }
        setTimeout(() => location.reload(), 3000);
      });
    });
    const passwordForm = document.getElementById("password");
    passwordForm?.addEventListener("submit", (e) => {
      e.preventDefault();
      const out = document.getElementById("password-progress");
      const curEl = passwordForm.elements.namedItem("current");
      const newEl = passwordForm.elements.namedItem("new");
      send("PUT", "/api/account/password", { current: curEl?.value ?? "", password: newEl?.value ?? "" }, out, () => {
        passwordForm.reset();
        if (out) {
          out.className = "progress meta";
          out.textContent = "Password changed.";
        }
        hideMCPToken();
        refreshMCPTokens().catch(mcpWarning);
      });
    });
    (() => {
      const panel = document.getElementById("push-panel");
      const vapidKey = panel?.dataset.vapid || "";
      if (!vapidKey)
        return;
      const toggle = document.getElementById("push-toggle");
      const testBtn = document.getElementById("push-test");
      const out = document.getElementById("push-progress");
      const list = document.getElementById("push-subs");
      if (!toggle || !testBtn || !out || !list)
        return;
      function setMsg(text, warn) {
        out.className = warn ? "progress warn" : "progress meta";
        out.textContent = text;
      }
      if (/IntelligenceAndroid\//i.test(navigator.userAgent || "")) {
        toggle.disabled = true;
        toggle.textContent = "Handled by Android app";
        testBtn.hidden = true;
        setMsg("Notifications are handled natively by the Intelligence Android app.", false);
        return;
      }
      function b64ToBytes(str) {
        const pad = "=".repeat((4 - str.length % 4) % 4);
        const bin = atob((str + pad).replace(/-/g, "+").replace(/_/g, "/"));
        const bytes = new Uint8Array(new ArrayBuffer(bin.length));
        for (let i = 0;i < bin.length; i++)
          bytes[i] = bin.charCodeAt(i);
        return bytes;
      }
      async function refreshPushSubs() {
        const query = panel?.dataset.pushSubsSql ?? "";
        const res = await fetch("/api/sql", {
          method: "POST",
          headers: jsonHeaders3,
          body: JSON.stringify({ query, limit: 1000 })
        });
        if (!res.ok)
          return;
        const data = await res.json();
        list.replaceChildren();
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
          list.append(row);
        }
        if (!data.rows.length) {
          const row = document.createElement("tr");
          const cell = document.createElement("td");
          cell.colSpan = 5;
          cell.className = "meta";
          cell.textContent = "No devices subscribed yet.";
          row.append(cell);
          list.append(row);
        }
      }
      let currentSub = null;
      function renderState() {
        if (!("serviceWorker" in navigator) || !("PushManager" in window) || !("Notification" in window)) {
          toggle.disabled = true;
          toggle.textContent = "Unsupported in this browser";
          testBtn.hidden = true;
          setMsg("This browser does not support Web Push notifications (HTTPS is required).", false);
          return;
        }
        if (Notification.permission === "denied") {
          toggle.disabled = true;
          toggle.textContent = "Notifications blocked";
          testBtn.hidden = true;
          setMsg("Notifications are blocked in your browser settings for this site.", true);
          return;
        }
        toggle.disabled = false;
        if (currentSub) {
          toggle.className = "btn";
          toggle.textContent = "Disable on this device";
          testBtn.hidden = false;
        } else {
          toggle.className = "btn primary";
          toggle.textContent = "Enable notifications on this device";
          testBtn.hidden = true;
        }
      }
      async function syncDevice() {
        if (!("serviceWorker" in navigator) || !("PushManager" in window)) {
          renderState();
          return;
        }
        try {
          const reg = await navigator.serviceWorker.register("/sw.js", { scope: "/" });
          await navigator.serviceWorker.ready;
          currentSub = await reg.pushManager.getSubscription();
          if (currentSub)
            reg.active?.postMessage({ type: "confirm-card-close" });
          renderState();
        } catch (err) {
          toggle.disabled = true;
          toggle.textContent = "Notifications unavailable";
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
              headers: jsonHeaders3,
              body: JSON.stringify({ endpoint: ep })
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
              applicationServerKey: b64ToBytes(vapidKey)
            });
            const payload = sub.toJSON();
            const res = await fetch("/api/push-subscriptions", {
              method: "POST",
              headers: jsonHeaders3,
              body: JSON.stringify({ endpoint: payload.endpoint, keys: payload.keys })
            });
            if (!res.ok) {
              await sub.unsubscribe().catch(() => {});
              throw new Error(await res.text());
            }
            currentSub = sub;
            reg.active?.postMessage({ type: "confirm-card-close" });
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
          const res = await fetch("/api/push-subscriptions/test", { method: "POST", headers: jsonHeaders3, body: "{}" });
          if (!res.ok)
            throw new Error(await res.text());
          const r = await res.json();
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
        if (!(target instanceof Element))
          return;
        const btn = target.closest("button.push-remove");
        if (!btn || btn.disabled)
          return;
        btn.disabled = true;
        try {
          const res = await fetch("/api/push-subscriptions/" + encodeURIComponent(btn.dataset.subId ?? ""), {
            method: "DELETE"
          });
          if (!res.ok)
            throw new Error(await res.text());
          setMsg("Device removed.", false);
          await refreshPushSubs();
        } catch (err) {
          setMsg(err instanceof Error ? err.message : String(err), true);
          btn.disabled = false;
        }
      });
      syncDevice();
    })();
  }
})();
