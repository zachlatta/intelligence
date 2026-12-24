(() => {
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

  // internal/web/ts/api/client.ts
  class NetworkError extends Error {
    constructor(message = "No connection.", options) {
      super(message, options);
      this.name = "NetworkError";
    }
  }

  class APIError extends Error {
    status;
    statusText;
    body;
    isAppJSON;
    constructor(message, status, statusText, body, isAppJSON = true) {
      super(message);
      this.name = "APIError";
      this.status = status;
      this.statusText = statusText;
      this.body = body;
      this.isAppJSON = isAppJSON;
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
    let r;
    try {
      r = await fetch(path, init);
    } catch (err) {
      if (err instanceof Error && (err.name === "TimeoutError" || err.name === "AbortError"))
        throw err;
      throw new NetworkError("No connection.", { cause: err });
    }
    if (r.status === 401) {
      clearOfflineData();
      if (opts.redirectOnUnauthorized) {
        if (location.pathname !== "/login") {
          location.href = "/login?next=" + encodeURIComponent(location.pathname);
        }
        throw new APIError("signed out", 401, r.statusText ?? "", null, true);
      }
    }
    let rawText = "";
    let parsed = undefined;
    let parsedJSON = false;
    if (r.status !== 204) {
      if (typeof r.text === "function") {
        rawText = await r.text();
        if (rawText) {
          try {
            parsed = JSON.parse(rawText);
            parsedJSON = Boolean(parsed && typeof parsed === "object");
          } catch {
            parsed = { error: rawText };
          }
        }
      } else if (typeof r.json === "function") {
        try {
          parsed = await r.json();
          parsedJSON = Boolean(parsed && typeof parsed === "object");
        } catch {
          parsed = undefined;
        }
      }
    }
    if (!r.ok) {
      const ct = typeof r.headers?.get === "function" ? r.headers.get("Content-Type") ?? "" : "";
      const isAppJSON = parsedJSON && (ct === "" || ct.includes("application/json"));
      const obj = parsed && typeof parsed === "object" ? parsed : null;
      const msg = obj && typeof obj.error === "string" && obj.error || obj && typeof obj.message === "string" && obj.message || rawText || `${r.status} ${r.statusText ?? ""}`.trim();
      throw new APIError(msg, r.status, r.statusText ?? "", parsed ?? rawText, isAppJSON);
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
  var TOKEN_RE = /\b(gh[pousr]_|github_pat_|glpat-|xox[abprs]-|sk-|sk_live_|rk_live_|pdw_|ibk_|ibak_|imcp_|iwfk_|irt_|igt_)[A-Za-z0-9_-]{8,}|\bAKIA[0-9A-Z]{16}\b|\b(password|passphrase|passwd|secret|token|api[_-]?key)\s*[:=]/i;
  function looksSecret(value) {
    return PRIVATE_KEY_RE.test(value) || TOKEN_RE.test(value);
  }
  var KEY_TYPES = new Set(["ssh-ed25519", "ecdsa-sha2-nistp256", "ecdsa-sha2-nistp384", "ecdsa-sha2-nistp521", "ssh-rsa"]);
  var ECDSA_POINT = { nistp256: 65, nistp384: 97, nistp521: 133 };
  var B64_RE = /^[A-Za-z0-9+/]+={0,2}$/;
  function decodeBase64(b64) {
    if (b64.length % 4 !== 0 || !B64_RE.test(b64))
      return null;
    try {
      const bin = atob(b64);
      const out = new Uint8Array(bin.length);
      for (let i = 0;i < bin.length; i++)
        out[i] = bin.charCodeAt(i);
      return out;
    } catch {
      return null;
    }
  }
  function wireStrings(b) {
    const out = [];
    let off = 0;
    while (off < b.length) {
      if (off + 4 > b.length)
        return null;
      const n = (b[off] << 24 >>> 0) + (b[off + 1] << 16) + (b[off + 2] << 8) + b[off + 3];
      off += 4;
      if (n > b.length - off)
        return null;
      out.push(b.subarray(off, off + n));
      off += n;
    }
    return out;
  }
  function ascii(b) {
    return b ? String.fromCharCode(...b) : "";
  }
  function parseKeyLine(line) {
    const fields = line.trim().split(/\s+/);
    const [type, data] = fields;
    if (!type || !data || !KEY_TYPES.has(type))
      return null;
    const raw = decodeBase64(data);
    const parts = raw && wireStrings(raw);
    if (!parts || ascii(parts[0]) !== type)
      return null;
    let ok = false;
    if (type === "ssh-ed25519") {
      ok = parts.length === 2 && parts[1].length === 32;
    } else if (type.startsWith("ecdsa-sha2-")) {
      const curve = type.slice("ecdsa-sha2-".length);
      ok = parts.length === 3 && ascii(parts[1]) === curve && parts[2].length === ECDSA_POINT[curve] && parts[2][0] === 4;
    } else {
      ok = parts.length === 3 && parts[1].length >= 1 && parts[2].length >= 128;
    }
    return ok ? { type, data, comment: fields.slice(2).join(" ") } : null;
  }
  function looksSecretKeyLines(text) {
    if (PRIVATE_KEY_RE.test(text))
      return true;
    return keyLines(text).some((line) => {
      const k = parseKeyLine(line);
      return looksSecret(k ? k.comment : line);
    });
  }
  function keyLines(text) {
    return text.split(/\r?\n/).map((l) => l.trim()).filter((l) => l !== "");
  }
  function pinnedKeys(text) {
    const keys = [];
    const lines = keyLines(text);
    for (let i = 0;i < lines.length; i++) {
      const k = parseKeyLine(lines[i]);
      if (!k)
        return { badLine: i + 1 };
      keys.push(k.type + " " + k.data);
    }
    return { keys };
  }

  class BadKeyLine extends Error {
    line;
    constructor(line) {
      super(`Pinned host keys line ${line} is not an OpenSSH public host key line (ssh-ed25519, ecdsa-sha2-nistp256/384/521 or ssh-rsa, ` + "then its base64). The box was cleared and nothing was sent: paste only the target's public key lines.");
      this.line = line;
    }
  }
  function draftOf(f) {
    const pinned = pinnedKeys(f.hostKeys);
    if ("badLine" in pinned)
      throw new BadKeyLine(pinned.badLine);
    const keys = pinned.keys;
    return {
      name: f.name.trim(),
      address: f.address.trim(),
      port: Number.parseInt(f.port, 10) || 0,
      login: f.login.trim(),
      principal: f.principal.trim(),
      host_keys: keys,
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

  // internal/web/ts/lib/sshtargets_page.ts
  var SECRET_WARNING = "That looked like a private key, passphrase, password or token, so the field was cleared and nothing was sent. " + "A target is public metadata only: paste the target's public host key lines (ssh-ed25519 AAAA...).";
  var FIELDS = ["ssh-name", "ssh-address", "ssh-port", "ssh-login", "ssh-principal", "ssh-max", "ssh-hostkeys"];
  var DEFAULTS = { "ssh-port": "22", "ssh-max": "60" };
  function mountSSHTargets(doc, deps) {
    const box = doc.getElementById("register");
    const progress = doc.getElementById("ssh-progress");
    const reviewBox = doc.getElementById("ssh-review");
    const reviewFields = doc.getElementById("ssh-review-fields");
    const verified = doc.getElementById("ssh-verified");
    const reviewBtn = doc.getElementById("ssh-review-btn");
    const registerBtn = doc.getElementById("ssh-register-btn");
    const clearBtn = doc.getElementById("ssh-clear");
    if (!box || !reviewBox || !reviewFields || !verified || !reviewBtn || !registerBtn)
      return null;
    const field = (id) => doc.getElementById(id);
    const value = (id) => field(id)?.value ?? "";
    function say(text, warn = false) {
      if (!progress)
        return;
      progress.textContent = text;
      progress.className = warn ? "progress warn" : "progress meta";
    }
    let generation = 0;
    let inflight = null;
    let reviewed = null;
    let registering = false;
    function invalidate() {
      generation++;
      inflight?.abort();
      inflight = null;
      reviewed = null;
      reviewBox.hidden = true;
      verified.checked = false;
      registerBtn.disabled = true;
      reviewFields.replaceChildren();
    }
    function clear() {
      invalidate();
      for (const id of FIELDS) {
        const f = field(id);
        if (f)
          f.value = DEFAULTS[id] ?? "";
      }
    }
    function refuseSecrets() {
      let found = false;
      for (const id of ["ssh-name", "ssh-address", "ssh-login", "ssh-principal"]) {
        const f = field(id);
        if (f && looksSecret(f.value)) {
          f.value = "";
          found = true;
        }
      }
      const keys = field("ssh-hostkeys");
      if (keys && looksSecretKeyLines(keys.value)) {
        keys.value = "";
        found = true;
      }
      if (found) {
        invalidate();
        say(SECRET_WARNING, true);
      }
      return found;
    }
    function row(label, text, mono = true) {
      const dt = doc.createElement("dt");
      dt.textContent = label;
      const dd = doc.createElement("dd");
      if (mono) {
        const code = doc.createElement("code");
        code.textContent = text;
        dd.append(code);
      } else {
        dd.textContent = text;
      }
      reviewFields.append(dt, dd);
    }
    function showReview(r) {
      reviewFields.replaceChildren();
      row("Name", r.name);
      row("Destination", r.address + " port " + r.port);
      row("Login", r.login);
      row("Principal", r.principal);
      row("Longest session", sessionText(r.max_session_seconds), false);
      const dt = doc.createElement("dt");
      dt.textContent = "Pinned host keys";
      const dd = doc.createElement("dd");
      const list = doc.createElement("ul");
      list.className = "fp-list";
      for (const k of r.host_keys) {
        const li = doc.createElement("li");
        const type = doc.createElement("span");
        type.className = "meta";
        type.textContent = k.type + " ";
        const fp = doc.createElement("span");
        fp.className = "fp";
        fp.textContent = k.fingerprint;
        li.append(type, fp);
        list.append(li);
      }
      dd.append(list);
      reviewFields.append(dt, dd);
      reviewBox.hidden = false;
      verified.checked = false;
      registerBtn.disabled = true;
    }
    async function review() {
      invalidate();
      if (refuseSecrets())
        return;
      let draft;
      try {
        draft = draftOf({
          name: value("ssh-name"),
          address: value("ssh-address"),
          port: value("ssh-port"),
          login: value("ssh-login"),
          principal: value("ssh-principal"),
          maxMinutes: value("ssh-max"),
          hostKeys: value("ssh-hostkeys")
        });
      } catch (err) {
        if (!(err instanceof BadKeyLine))
          throw err;
        const keys = field("ssh-hostkeys");
        if (keys)
          keys.value = "";
        say(err.message, true);
        return;
      }
      if (draft.host_keys.length === 0) {
        say("Paste at least one of the target's public host key lines first: nothing was sent.", true);
        return;
      }
      const mine = generation;
      const ctl = new AbortController;
      inflight = ctl;
      say("Checking the draft (nothing is stored, and no host is contacted)…");
      try {
        const answer = await deps.review(draft, ctl.signal);
        if (mine !== generation)
          return;
        inflight = null;
        reviewed = { draft, answer };
        showReview(answer);
        say("Check every value and fingerprint below, then confirm.");
        reviewBox.scrollIntoView?.({ block: "nearest" });
      } catch (err) {
        if (mine !== generation)
          return;
        inflight = null;
        const e = deps.errorOf(err);
        if (e)
          say(errorText("review", e.status, e.text), true);
      }
    }
    async function register() {
      const confirmed = reviewed;
      if (!confirmed || !verified.checked || registering) {
        say("Review the target and confirm you checked its host keys first.", true);
        return;
      }
      const mine = generation;
      registering = true;
      registerBtn.disabled = true;
      try {
        const { id } = await deps.register({
          ...confirmed.draft,
          host_keys_verified: true,
          fingerprints: confirmed.answer.host_keys.map((k) => k.fingerprint),
          review_digest: confirmed.answer.digest
        });
        clear();
        say(`Registered ${confirmed.draft.name} (ID ${id}). It grants no access by itself: a run still needs its own grant.`);
        deps.go("/ssh-targets#target-" + encodeURIComponent(id));
      } catch (err) {
        const e = deps.errorOf(err);
        if (e)
          say(errorText("register", e.status, e.text), true);
        if (!e || e.status === 409 || mine !== generation)
          invalidate();
        else
          registerBtn.disabled = !verified.checked;
      } finally {
        registering = false;
      }
    }
    async function askRemove(b) {
      const card = b.closest("article.target");
      const impactBox = card?.querySelector("[data-impact]");
      const text = impactBox?.querySelector("[data-impact-text]");
      if (!card || !impactBox || !text)
        return;
      const id = b.dataset.id ?? "";
      const name = b.dataset.name ?? "";
      b.disabled = true;
      say("Reading what removing " + name + " would end…");
      try {
        const impact = await deps.impact(id);
        if (!impact || !impact.live) {
          say(errorText("remove", 404, ""), true);
          deps.later(() => deps.go(), 1500);
          return;
        }
        text.textContent = impactText(name, impact);
        impactBox.hidden = false;
        say("");
      } catch (err) {
        const e = deps.errorOf(err);
        if (e)
          say(errorText("remove", e.status, e.text), true);
      } finally {
        b.disabled = false;
      }
    }
    async function confirmRemove(b) {
      const id = b.dataset.id ?? "";
      const name = b.dataset.name ?? "";
      b.disabled = true;
      try {
        await deps.remove(id);
        say("Removed " + name + ": its grants are revoked and its sessions end.");
        deps.go();
      } catch (err) {
        const e = deps.errorOf(err);
        if (e)
          say(errorText("remove", e.status, e.text), true);
        if (e?.status === 404)
          deps.later(() => deps.go(), 1500);
        b.disabled = false;
      }
    }
    box.addEventListener("input", (e) => {
      if (e.target === verified) {
        registerBtn.disabled = !(verified.checked && reviewed);
        return;
      }
      const had = reviewed !== null || inflight !== null;
      if (!refuseSecrets()) {
        invalidate();
        if (had)
          say("Changed since its review: review it again.");
      }
    });
    box.addEventListener("keydown", (e) => {
      const t = e.target;
      if (e.key === "Enter" && t instanceof HTMLElement && t.tagName === "INPUT" && t !== verified) {
        e.preventDefault();
        review();
      }
    });
    reviewBtn.addEventListener("click", () => void review());
    registerBtn.addEventListener("click", () => void register());
    clearBtn?.addEventListener("click", () => {
      clear();
      say("");
    });
    doc.getElementById("ssh-edit-btn")?.addEventListener("click", () => {
      invalidate();
      field("ssh-name")?.focus();
    });
    doc.addEventListener("click", (e) => {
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
          const impactBox = b.closest("[data-impact]");
          if (impactBox)
            impactBox.hidden = true;
          say("Kept.");
          break;
        }
      }
    });
    reviewBtn.disabled = false;
    if (clearBtn)
      clearBtn.disabled = false;
    return { review, register, clear };
  }

  // internal/web/ts/ssh_targets.ts
  var page = mountSSHTargets(document, {
    review: (draft, signal) => fetchJSON("POST", "/api/ssh-targets/review", draft, { redirectOnUnauthorized: true, signal }),
    register: (req) => fetchJSON("POST", "/api/ssh-targets", req, { redirectOnUnauthorized: true }),
    impact: async (id) => impactOf(await querySQLRows(impactSQL(id), { redirectOnUnauthorized: true })),
    remove: (id) => fetchJSON("DELETE", "/api/ssh-targets/" + encodeURIComponent(id), undefined, { redirectOnUnauthorized: true }),
    errorOf: (err) => {
      if (err instanceof DOMException && err.name === "AbortError")
        return null;
      if (err instanceof APIError)
        return { status: err.status, text: err.message };
      return { status: 0, text: "" };
    },
    go: (url) => {
      if (url)
        location.replace(url);
      location.reload();
    },
    later: (fn, ms) => void setTimeout(fn, ms)
  });
  window.addEventListener("pagehide", () => page?.clear());
  window.addEventListener("pageshow", (e) => {
    if (e.persisted)
      page?.clear();
  });
})();
