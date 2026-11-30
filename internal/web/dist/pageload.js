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
  async function reportPageLoad(report) {
    await fetchJSON("POST", "/api/page-loads", report, {
      keepalive: true,
      credentials: "same-origin"
    });
  }

  // internal/web/ts/pageload.ts
  if (document.querySelector("nav.topnav")) {
    let report = function() {
      const nav = performance.getEntriesByType && performance.getEntriesByType("navigation")[0];
      if (!nav || !nav.loadEventEnd)
        return;
      reportPageLoad({
        path: location.pathname,
        navigationType: nav.type || "navigate",
        ttfbMs: ms(nav.responseStart - nav.startTime),
        domContentLoadedMs: ms(nav.domContentLoadedEventEnd - nav.startTime),
        loadMs: ms(nav.loadEventEnd - nav.startTime),
        durationMs: ms(nav.duration)
      }).catch(() => {});
    };
    const ms = (v) => Math.max(0, Math.round((v || 0) * 100) / 100);
    const later = () => setTimeout(report, 0);
    if (document.readyState === "complete")
      later();
    else
      addEventListener("load", later, { once: true });
  }
})();
