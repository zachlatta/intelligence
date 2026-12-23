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
  function uploadAttachment(req, opts) {
    return fetchJSON("POST", "/api/attachments", req, opts);
  }

  // internal/web/ts/attachments.ts
  var LIMITS = "up to 8 files, 4 MiB each, 8 MiB total";
  var PLUS_ICON = '<svg viewBox="0 0 24 24" width="20" height="20" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" aria-hidden="true"><path d="M12 5v14M5 12h14"/></svg>';
  function imageAttachments(text, zone = text.closest("form") || text.parentElement, options = {}) {
    const imageTypes = ["image/png", "image/jpeg", "image/gif", "image/webp"];
    const panel = options.panel || document.createElement("div");
    panel.className = "attachments";
    const pick = document.createElement("button");
    pick.type = "button";
    if (options.compact) {
      pick.className = "attach-btn";
      pick.innerHTML = PLUS_ICON;
      pick.title = "Attach images or files: " + LIMITS + ". Or drop or paste them into the box.";
      pick.setAttribute("aria-label", "Attach images or files (" + LIMITS + ")");
    } else {
      pick.className = "btn";
      pick.textContent = "＋ Attach";
      pick.title = "Attach images or files. Up to 8 files, 4 MiB each, 8 MiB total.";
      pick.setAttribute("aria-label", "Attach images or files");
    }
    const input = document.createElement("input");
    input.type = "file";
    input.multiple = true;
    input.hidden = true;
    const hint = document.createElement("details");
    hint.className = "attachment-help";
    const summary = document.createElement("summary");
    summary.textContent = "File limits";
    const limits = document.createElement("span");
    limits.textContent = "Images or files · up to 8 files, 4 MiB each, 8 MiB total. Drop or paste into the box.";
    hint.append(summary, limits);
    const previews = document.createElement("div");
    previews.className = "attachment-previews";
    const error = document.createElement("p");
    error.className = "warn";
    error.setAttribute("role", "alert");
    const actions = document.createElement("span");
    actions.className = "attachment-actions";
    actions.append(pick, input);
    if (!options.compact)
      actions.append(hint);
    panel.append(previews, error);
    if (options.action)
      options.action.append(actions);
    else {
      panel.prepend(actions);
      if (!options.panel)
        text.after(panel);
    }
    let files = [], busy = false, disabled = false;
    const warn = (msg) => {
      error.textContent = msg;
    };
    const fileBadge = (name) => {
      const dot = name.lastIndexOf(".");
      const ext = dot > 0 ? name.slice(dot + 1).replace(/[^a-zA-Z0-9]/g, "").toUpperCase().slice(0, 4) : "";
      return ext || "FILE";
    };
    const fileName = (file) => {
      const raw = (file.name || "").trim();
      if (raw)
        return raw;
      const extMap = { "image/png": "png", "image/jpeg": "jpg", "image/gif": "gif", "image/webp": "webp" };
      const ext = extMap[file.type];
      return ext ? "pasted-image." + ext : "pasted-file";
    };
    function add(incoming) {
      if (busy || disabled)
        return;
      warn("");
      for (const file of incoming) {
        if (!file.size || file.size > 4 * 1024 * 1024 || files.length >= 8 || files.reduce((n, f) => n + f.file.size, 0) + file.size > 8 * 1024 * 1024) {
          warn("Attach up to 8 files, 1 byte to 4 MiB each and 8 MiB total.");
          continue;
        }
        const isImage = imageTypes.includes(file.type);
        const label = fileName(file);
        const url = isImage ? URL.createObjectURL(file) : "";
        const item = { file, name: label, url, isImage };
        const preview = document.createElement("div"), remove = document.createElement("button"), name = document.createElement("span");
        preview.className = "attachment-chip";
        let thumb;
        if (isImage) {
          const img = document.createElement("img");
          img.src = url;
          img.alt = label;
          thumb = img;
        } else {
          const badge = document.createElement("span");
          badge.className = "attachment-file";
          badge.textContent = fileBadge(label);
          badge.setAttribute("aria-hidden", "true");
          thumb = badge;
        }
        name.className = "attachment-name";
        name.textContent = label;
        name.title = label;
        remove.type = "button";
        remove.className = "btn ghost attachment-remove";
        remove.textContent = "×";
        remove.setAttribute("aria-label", "Remove " + label);
        remove.title = "Remove " + label;
        remove.onclick = () => {
          if (busy || disabled)
            return;
          files = files.filter((f) => f !== item);
          if (url)
            URL.revokeObjectURL(url);
          preview.remove();
          pick.focus();
        };
        preview.append(thumb, name, remove);
        previews.append(preview);
        files.push(item);
      }
    }
    const clipboardFiles = (cd) => {
      if (!cd)
        return [];
      if (cd.files && cd.files.length)
        return cd.files;
      if (cd.items)
        return Array.from(cd.items).filter((i) => i.kind === "file").map((i) => i.getAsFile()).filter((f) => Boolean(f));
      return [];
    };
    pick.onclick = () => input.click();
    input.onchange = () => {
      add(input.files);
      input.value = "";
    };
    zone.addEventListener("dragover", (e) => {
      if (e.dataTransfer.types.includes("Files")) {
        e.preventDefault();
        zone.classList.add("dropping");
      }
    });
    zone.addEventListener("dragleave", (e) => {
      if (!zone.contains(e.relatedTarget))
        zone.classList.remove("dropping");
    });
    zone.addEventListener("drop", (e) => {
      zone.classList.remove("dropping");
      if (e.dataTransfer.files.length) {
        e.preventDefault();
        add(e.dataTransfer.files);
      }
    });
    text.addEventListener("paste", (e) => {
      const pasted = clipboardFiles(e.clipboardData);
      if (pasted.length) {
        e.preventDefault();
        add(pasted);
      }
    });
    window.addEventListener("pagehide", () => files.forEach((f) => {
      if (f.url)
        URL.revokeObjectURL(f.url);
    }));
    return {
      hasImages: () => files.length > 0,
      hasFiles: () => files.length > 0,
      setDisabled(value) {
        disabled = value;
        pick.disabled = value;
        previews.querySelectorAll("button").forEach((b) => b.disabled = value);
      },
      clear() {
        files.forEach((f) => {
          if (f.url)
            URL.revokeObjectURL(f.url);
        });
        files = [];
        previews.replaceChildren();
        input.value = "";
        warn("");
      },
      async prompt(value) {
        if (busy)
          throw new Error("Files are still uploading.");
        busy = true;
        pick.disabled = true;
        warn("");
        try {
          for (const item of files) {
            if (item.reference)
              continue;
            const data = await new Promise((resolve, reject) => {
              const reader = new FileReader;
              reader.onerror = () => reject(new Error("Could not read file."));
              reader.onload = () => resolve(reader.result.split(",")[1]);
              reader.readAsDataURL(item.file);
            });
            const uploaded = await uploadAttachment({ name: item.name, data: data || "" });
            item.reference = uploaded.reference;
          }
          if (!files.length)
            return value;
          const heading = files.every((f) => f.isImage) ? "Attached images:" : "Attached files:";
          return (value ? value + `

` : "") + heading + `
` + files.map((f) => f.reference).join(`
`);
        } finally {
          busy = false;
          pick.disabled = disabled;
        }
      }
    };
  }
  globalThis.imageAttachments = imageAttachments;
})();
