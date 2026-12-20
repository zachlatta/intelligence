(() => {
  // internal/web/ts/api/client.ts
  class APIError extends Error {
    status;
    statusText;
    body;
    constructor(message, status, statusText, body) {
      super(message);
      this.name = "APIError";
      this.status = status;
      this.statusText = statusText;
      this.body = body;
    }
  }
  async function fetchJSON(method, path, body, opts = {}) {
    const headers = {};
    const init = { method, headers };
    if (body !== undefined) {
      headers["Content-Type"] = "application/json";
      init.body = JSON.stringify(body);
    }
    if (opts.keepalive !== undefined)
      init.keepalive = opts.keepalive;
    if (opts.credentials !== undefined)
      init.credentials = opts.credentials;
    if (opts.signal !== undefined)
      init.signal = opts.signal;
    const r = await fetch(path, init);
    if (r.status === 401 && opts.redirectOnUnauthorized) {
      if (location.pathname !== "/login") {
        location.href = "/login?next=" + encodeURIComponent(location.pathname);
      }
      throw new APIError("signed out", 401, r.statusText ?? "", null);
    }
    let rawText = "";
    let parsed = undefined;
    if (r.status !== 204) {
      if (typeof r.text === "function") {
        rawText = await r.text();
        if (rawText) {
          try {
            parsed = JSON.parse(rawText);
          } catch {
            parsed = { error: rawText };
          }
        }
      } else if (typeof r.json === "function") {
        try {
          parsed = await r.json();
        } catch {
          parsed = undefined;
        }
      }
    }
    if (!r.ok) {
      const obj = parsed && typeof parsed === "object" ? parsed : null;
      const msg = obj && typeof obj.error === "string" && obj.error || obj && typeof obj.message === "string" && obj.message || rawText || `${r.status} ${r.statusText ?? ""}`.trim();
      throw new APIError(msg, r.status, r.statusText ?? "", parsed ?? rawText);
    }
    return parsed === undefined ? {} : parsed;
  }
  async function querySQL(query, opts = {}) {
    const req = opts.limit !== undefined ? { query, limit: opts.limit } : { query };
    return fetchJSON("POST", "/api/sql", req, {
      signal: opts.signal,
      redirectOnUnauthorized: opts.redirectOnUnauthorized
    });
  }
  async function querySQLRows(query, opts = {}) {
    const res = await querySQL(query, opts);
    return res.rows || [];
  }

  // internal/web/ts/lib/sshtargets.ts
  var PRIVATE_KEY_RE = /PRIVATE KEY|Proc-Type:\s*4,ENCRYPTED|PuTTY-User-Key-File|BEGIN SSH2 ENCRYPTED/i;
  var TOKEN_RE = /\b(gh[pousr]_|github_pat_|glpat-|xox[abprs]-|sk-|sk_live_|rk_live_|pdw_|ibk_|imcp_|iwfk_|irt_|igt_)[A-Za-z0-9_-]{8,}|\bAKIA[0-9A-Z]{16}\b|\b(password|passphrase|passwd|secret|token|api[_-]?key)\s*[:=]/i;
  function looksSecret(value) {
    return PRIVATE_KEY_RE.test(value) || TOKEN_RE.test(value);
  }
  function looksSecretKeyLines(text) {
    if (PRIVATE_KEY_RE.test(text))
      return true;
    return keyLines(text).some((line) => {
      const fields = line.split(/\s+/);
      return fields.length > 2 && looksSecret(fields.slice(2).join(" "));
    });
  }
  function keyLines(text) {
    return text.split(/\r?\n/).map((l) => l.trim()).filter((l) => l !== "");
  }
  function draftOf(f) {
    return {
      name: f.name.trim(),
      address: f.address.trim(),
      port: Number.parseInt(f.port, 10) || 0,
      login: f.login.trim(),
      principal: f.principal.trim(),
      host_keys: keyLines(f.hostKeys),
      max_session_seconds: Math.round((Number.parseFloat(f.maxMinutes) || 0) * 60)
    };
  }
  function sessionText(secs) {
    const h = Math.floor(secs / 3600);
    const m = Math.floor(secs % 3600 / 60);
    const s = secs % 60;
    const parts = [];
    if (h)
      parts.push(h + "h");
    if (m)
      parts.push(m + "m");
    if (s || parts.length === 0)
      parts.push(s + "s");
    return parts.join(" ");
  }
  var UUID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;
  function impactSQL(id) {
    if (!UUID_RE.test(id))
      throw new Error("not a target ID");
    return `SELECT t.disabled_at IS NULL,
    (SELECT count(*) FROM ssh_grant_status g WHERE g.target_id = t.id AND g.state = 'live'),
    (SELECT count(DISTINCT g.run_id) FROM ssh_grant_status g WHERE g.target_id = t.id AND g.state = 'live'),
    (SELECT count(*) FROM ssh_sessions s WHERE s.target_id = t.id AND s.ended_at IS NULL)
  FROM ssh_targets t WHERE t.id = '${id}'`;
  }
  function impactOf(rows) {
    const r = rows[0];
    if (!r)
      return null;
    return { live: r[0] === true, liveGrants: Number(r[1]) || 0, runs: Number(r[2]) || 0, openSessions: Number(r[3]) || 0 };
  }
  function plural(n, one, many) {
    return n + " " + (n === 1 ? one : many);
  }
  function impactText(name, i) {
    const grants = i.liveGrants === 0 ? "It has no live grant, so no run loses access now." : `It revokes ${plural(i.liveGrants, "live grant", "live grants")} at once (${plural(i.runs, "run", "runs")} ${i.runs === 1 ? "loses" : "lose"} access).`;
    const sessions = i.openSessions === 0 ? "No session is open." : `The gateway ends ${plural(i.openSessions, "open session", "open sessions")}, and their commands on the target, at once.`;
    return `Remove ${name}? ${grants} ${sessions} A grant made before you confirm is revoked too. ` + `The target stays on record as removed; registering the name again makes a new target with a new ID, and needs new grants. ` + `Nothing on the target itself changes.`;
  }
  function errorText(action, status, serverText) {
    const text = serverText.trim().slice(0, 300);
    switch (status) {
      case 400:
        return "Not taken: " + (text || "the server refused the draft") + ".";
      case 401:
        return "You are signed out: sign in again, then start over (nothing was kept).";
      case 403:
        return "Refused: changes come only from this page, signed in, in this browser.";
      case 404:
        return action === "remove" ? "That target is already removed, or is not this account's: this page was stale. Reloading the list…" : "Not found.";
      case 409:
        if (action === "register" && text === "already exists") {
          return "A live target already has this name (perhaps registered from another tab or by someone else signed in). Reload to see it, or pick another name.";
        }
        return "Changed since you reviewed it: " + (text || "review it again") + ".";
      default:
        return "The server could not do that just now (" + status + "). Nothing was changed by this page; try again.";
    }
  }

  // internal/web/ts/ssh_targets.ts
  var progress = document.getElementById("ssh-progress");
  var form = document.getElementById("register");
  var reviewBox = document.getElementById("ssh-review");
  var reviewFields = document.getElementById("ssh-review-fields");
  var verified = document.getElementById("ssh-verified");
  var registerBtn = document.getElementById("ssh-register-btn");
  function say(text, warn = false) {
    if (!progress)
      return;
    progress.textContent = text;
    progress.className = warn ? "progress warn" : "progress meta";
  }
  function statusOf(err) {
    if (err instanceof APIError)
      return [err.status, err.message];
    return [0, ""];
  }
  function input(name) {
    return form?.querySelector(`[name="${name}"]`) ?? null;
  }
  function value(name) {
    return input(name)?.value ?? "";
  }
  var reviewed = null;
  function dropReview() {
    reviewed = null;
    if (reviewBox)
      reviewBox.hidden = true;
    if (verified)
      verified.checked = false;
    if (registerBtn)
      registerBtn.disabled = true;
    reviewFields?.replaceChildren();
  }
  function clearForm() {
    form?.reset();
    dropReview();
  }
  var SECRET_WARNING = "That looked like a private key, passphrase, password or token, so the field was cleared and nothing was sent. " + "A target is public metadata only: paste the target's public host key lines (ssh-ed25519 AAAA...).";
  function refuseSecrets() {
    let found = false;
    for (const name of ["name", "address", "login", "principal"]) {
      const el = input(name);
      if (el && looksSecret(el.value)) {
        el.value = "";
        found = true;
      }
    }
    const keys = input("host_keys");
    if (keys && looksSecretKeyLines(keys.value)) {
      keys.value = "";
      found = true;
    }
    if (found) {
      dropReview();
      say(SECRET_WARNING, true);
    }
    return found;
  }
  function row(dl, label, text, mono = true) {
    const dt = document.createElement("dt");
    dt.textContent = label;
    const dd = document.createElement("dd");
    if (mono) {
      const code = document.createElement("code");
      code.textContent = text;
      dd.append(code);
    } else {
      dd.textContent = text;
    }
    dl.append(dt, dd);
  }
  function showReview(r) {
    if (!reviewFields || !reviewBox)
      return;
    reviewFields.replaceChildren();
    row(reviewFields, "Name", r.name);
    row(reviewFields, "Destination", r.address + " port " + r.port);
    row(reviewFields, "Login", r.login);
    row(reviewFields, "Principal", r.principal);
    row(reviewFields, "Longest session", sessionText(r.max_session_seconds), false);
    const dt = document.createElement("dt");
    dt.textContent = "Pinned host keys";
    const dd = document.createElement("dd");
    const list = document.createElement("ul");
    list.className = "fp-list";
    for (const k of r.host_keys) {
      const li = document.createElement("li");
      const type = document.createElement("span");
      type.className = "meta";
      type.textContent = k.type + " ";
      const fp = document.createElement("span");
      fp.className = "fp";
      fp.textContent = k.fingerprint;
      li.append(type, fp);
      list.append(li);
    }
    dd.append(list);
    reviewFields.append(dt, dd);
    reviewBox.hidden = false;
    if (verified)
      verified.checked = false;
    if (registerBtn)
      registerBtn.disabled = true;
  }
  async function review() {
    dropReview();
    if (refuseSecrets())
      return;
    const draft = draftOf({
      name: value("name"),
      address: value("address"),
      port: value("port"),
      login: value("login"),
      principal: value("principal"),
      maxMinutes: value("max_minutes"),
      hostKeys: value("host_keys")
    });
    say("Checking the draft (nothing is stored, and no host is contacted)…");
    try {
      const r = await fetchJSON("POST", "/api/ssh-targets/review", draft, { redirectOnUnauthorized: true });
      reviewed = { draft, fingerprints: r.host_keys.map((k) => k.fingerprint) };
      showReview(r);
      say("Check every value and fingerprint below, then confirm.");
      reviewBox?.scrollIntoView({ block: "nearest" });
    } catch (err) {
      const [status, text] = statusOf(err);
      say(errorText("review", status, text), true);
    }
  }
  async function register() {
    if (!reviewed || !verified?.checked) {
      say("Review the target and confirm you checked its host keys first.", true);
      return;
    }
    const { draft, fingerprints } = reviewed;
    if (registerBtn)
      registerBtn.disabled = true;
    try {
      await fetchJSON("POST", "/api/ssh-targets", { ...draft, host_keys_verified: true, fingerprints }, { redirectOnUnauthorized: true });
      clearForm();
      say("Registered " + draft.name + ". It grants no access by itself: a run still needs its own grant.");
      location.reload();
    } catch (err) {
      const [status, text] = statusOf(err);
      say(errorText("register", status, text), true);
      if (status === 409)
        dropReview();
      else if (registerBtn)
        registerBtn.disabled = !verified?.checked;
    }
  }
  async function askRemove(b) {
    const card = b.closest("article.target");
    const box = card?.querySelector("[data-impact]");
    const text = box?.querySelector("[data-impact-text]");
    if (!card || !box || !text)
      return;
    const id = b.dataset.id ?? "";
    const name = b.dataset.name ?? "";
    b.disabled = true;
    say("Reading what removing " + name + " would end…");
    try {
      const impact = impactOf(await querySQLRows(impactSQL(id), { redirectOnUnauthorized: true }));
      if (!impact || !impact.live) {
        say(errorText("remove", 404, ""), true);
        setTimeout(() => location.reload(), 1500);
        return;
      }
      text.textContent = impactText(name, impact);
      box.hidden = false;
      say("");
    } catch (err) {
      const [status, msg] = statusOf(err);
      say(errorText("remove", status, msg), true);
    } finally {
      b.disabled = false;
    }
  }
  async function confirmRemove(b) {
    const id = b.dataset.id ?? "";
    const name = b.dataset.name ?? "";
    b.disabled = true;
    try {
      await fetchJSON("DELETE", "/api/ssh-targets/" + encodeURIComponent(id), undefined, { redirectOnUnauthorized: true });
      say("Removed " + name + ": its grants are revoked and its sessions end.");
      location.reload();
    } catch (err) {
      const [status, msg] = statusOf(err);
      say(errorText("remove", status, msg), true);
      if (status === 404)
        setTimeout(() => location.reload(), 1500);
      b.disabled = false;
    }
  }
  form?.addEventListener("submit", (e) => {
    e.preventDefault();
    review();
  });
  form?.addEventListener("input", (e) => {
    if (e.target === verified) {
      if (registerBtn)
        registerBtn.disabled = !(verified?.checked && reviewed);
      return;
    }
    if (!refuseSecrets() && reviewed) {
      dropReview();
      say("Changed since its review: review it again.");
    }
  });
  document.getElementById("ssh-clear")?.addEventListener("click", () => {
    clearForm();
    say("");
  });
  document.getElementById("ssh-edit-btn")?.addEventListener("click", () => {
    dropReview();
    input("name")?.focus();
  });
  registerBtn?.addEventListener("click", () => void register());
  window.addEventListener("pagehide", clearForm);
  window.addEventListener("pageshow", (e) => {
    if (e.persisted)
      clearForm();
  });
  document.addEventListener("click", (e) => {
    const target = e.target;
    if (!(target instanceof Element))
      return;
    const b = target.closest("button[data-act]");
    if (!b)
      return;
    switch (b.dataset.act) {
      case "remove":
        askRemove(b);
        break;
      case "confirm-remove":
        confirmRemove(b);
        break;
      case "cancel-remove": {
        const box = b.closest("[data-impact]");
        if (box)
          box.hidden = true;
        say("Kept.");
        break;
      }
    }
  });
})();
