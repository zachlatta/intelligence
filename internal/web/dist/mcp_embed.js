(() => {
  // internal/web/ts/mcp_embed.ts
  var rootEl = document.getElementById("embed");
  var errEl = document.getElementById("err");
  function postToParent(msg) {
    if (window.parent && window.parent !== window) {
      window.parent.postMessage(msg, "*");
    }
  }
  function setError(msg) {
    if (errEl)
      errEl.textContent = msg;
    reportHeight();
  }
  var lastHeight = -1;
  function reportHeight() {
    const height = Math.ceil(document.documentElement.getBoundingClientRect().height);
    if (height <= 0 || height === lastHeight)
      return;
    lastHeight = height;
    postToParent({ type: "intelligence:embed-height", height });
  }
  function setButtonsDisabled(disabled) {
    document.querySelectorAll("button").forEach((b) => {
      b.disabled = disabled;
    });
  }
  async function readErrorText(resp) {
    const text = (await resp.text()).trim();
    return text || `Request failed (${resp.status})`;
  }
  function formatLocalTimes() {
    document.querySelectorAll("time[datetime]").forEach((el) => {
      const raw = el.getAttribute("datetime") ?? "";
      if (!raw)
        return;
      const d = new Date(raw);
      if (!Number.isNaN(d.getTime()))
        el.textContent = d.toLocaleString();
    });
  }
  function init() {
    if (!rootEl)
      return;
    formatLocalTimes();
    document.querySelectorAll('[data-action="not-now"]').forEach((btn) => {
      btn.addEventListener("click", () => {
        postToParent({ type: "intelligence:embed-not-now" });
      });
    });
    document.querySelectorAll("details.compact-more").forEach((el) => {
      el.addEventListener("toggle", () => reportHeight());
    });
    const opaqueOrigin = window.origin === "null";
    let submitting = false;
    const proposalID = rootEl.dataset.proposalId ?? "";
    const scheduleID = rootEl.dataset.kind === "schedule" ? rootEl.dataset.scheduleId ?? "" : "";
    const token = rootEl.dataset.token ?? "";
    const decided = rootEl.dataset.decided ?? "";
    const apiBase = scheduleID ? `/embed/api/workflow-schedules/${encodeURIComponent(scheduleID)}` : `/embed/api/workflow-proposals/${encodeURIComponent(proposalID)}`;
    const decidedMessage = (decision) => scheduleID ? { type: "intelligence:embed-decided", scheduleId: scheduleID, decision } : { type: "intelligence:embed-decided", proposalId: proposalID, decision };
    const failedMessage = () => scheduleID ? { type: "intelligence:embed-failed", scheduleId: scheduleID } : { type: "intelligence:embed-failed", proposalId: proposalID };
    const pageState = rootEl.dataset.state ?? "";
    if (pageState === "expired" || pageState === "invalid") {
      postToParent({ type: "intelligence:embed-unavailable", reason: "link-" + pageState });
      return;
    }
    function guardNativeSubmit(ev) {
      if (submitting) {
        ev.preventDefault();
        return false;
      }
      submitting = true;
      setTimeout(() => setButtonsDisabled(true), 0);
      return true;
    }
    window.addEventListener("message", (ev) => {
      if (ev.source !== window.parent)
        return;
      const data = ev.data;
      if (!data || typeof data !== "object" || data.type !== "intelligence:embed-theme")
        return;
      if (data.theme === "dark" || data.theme === "light") {
        document.documentElement.dataset.theme = data.theme;
        document.documentElement.style.colorScheme = data.theme;
        document.querySelectorAll('input[name="theme"]').forEach((input) => {
          input.value = data.theme;
        });
      }
    });
    if (typeof ResizeObserver !== "undefined") {
      new ResizeObserver(() => reportHeight()).observe(document.documentElement);
    }
    function postReady() {
      const msg = { type: "intelligence:embed-ready" };
      if (rootEl?.dataset.version)
        msg.version = rootEl.dataset.version;
      if (rootEl?.dataset.revision)
        msg.revision = Number(rootEl.dataset.revision);
      postToParent(msg);
    }
    if (rootEl.dataset.kind === "agent_token") {
      const form = document.getElementById("decide-form");
      form?.addEventListener("submit", (ev) => {
        guardNativeSubmit(ev);
      });
      const decidedToken = rootEl.dataset.decided ?? "";
      if (decidedToken === "approve" || decidedToken === "deny") {
        postToParent({ type: "intelligence:embed-decided", agentTokenId: rootEl.dataset.agentTokenId ?? "", decision: decidedToken });
      } else if (errEl?.textContent?.trim()) {
        postToParent({ type: "intelligence:embed-failed", agentTokenId: rootEl.dataset.agentTokenId ?? "" });
      }
      postReady();
      reportHeight();
      return;
    }
    if (rootEl.dataset.kind === "signoff") {
      for (const id of ["approve-form", "reply-form", "decide-form"]) {
        document.getElementById(id)?.addEventListener("submit", (ev) => {
          guardNativeSubmit(ev);
        });
      }
      document.querySelector("details.reply-instead")?.addEventListener("toggle", () => reportHeight());
      document.querySelectorAll("[data-toggle-secret]").forEach((btn) => {
        btn.addEventListener("click", () => {
          const field = document.getElementById(btn.dataset.toggleSecret ?? "");
          const show = btn.textContent === "Show";
          if (field instanceof HTMLInputElement)
            field.type = show ? "text" : "password";
          else
            field?.classList.toggle("masked", !show);
          btn.textContent = show ? "Hide" : "Show";
          btn.setAttribute("aria-label", (btn.getAttribute("aria-label") ?? "").replace(/^(Show|Hide)/, btn.textContent));
        });
      });
      const without = document.getElementById("without-secrets");
      const syncFields = () => {
        const fields = document.getElementById("secret-fields");
        if (fields && without)
          fields.disabled = without.checked;
      };
      without?.addEventListener("change", syncFields);
      syncFields();
      const decidedSignoff = rootEl.dataset.decided ?? "";
      if (decidedSignoff === "approve" || decidedSignoff === "reply") {
        postToParent({ type: "intelligence:embed-decided", runId: rootEl.dataset.runId ?? "", decision: decidedSignoff });
      } else if (errEl?.textContent?.trim()) {
        postToParent({ type: "intelligence:embed-failed", runId: rootEl.dataset.runId ?? "" });
      }
      postReady();
      reportHeight();
      return;
    }
    const approveForm = document.getElementById("approve-form");
    const rejectForm = document.getElementById("reject-form");
    async function decide(action) {
      setError("");
      const payload = {};
      if (scheduleID) {
        payload.version = rootEl?.dataset.version ?? "";
      } else if (action === "approve") {
        const rev = Number(rootEl?.dataset.revision ?? "0");
        if (Number.isInteger(rev) && rev > 0)
          payload.revision = rev;
        const secrets = [];
        document.querySelectorAll("[data-secret-name]").forEach((input) => {
          const name = input.dataset.secretName ?? "";
          if (name && input.value !== "") {
            secrets.push({ name, value: input.value });
          }
        });
        if (secrets.length > 0)
          payload.secrets = secrets;
        if (approveForm?.querySelector("[name=acceptNoLogins]"))
          payload.acceptNoLogins = true;
      } else {
        const reason = document.getElementById("reject-reason")?.value.trim() ?? "";
        if (reason)
          payload.reason = reason;
      }
      setButtonsDisabled(true);
      try {
        const resp = await fetch(`${apiBase}/${action}`, {
          method: "POST",
          credentials: "omit",
          headers: {
            "Content-Type": "application/json",
            "X-Embed-Token": token
          },
          body: JSON.stringify(payload)
        });
        if (scheduleID && resp.status === 412) {
          postToParent({ type: "intelligence:embed-changed" });
          const u = new URL(window.location.href);
          u.searchParams.set("err", "schedule_changed");
          window.location.replace(u.toString());
          return;
        }
        if (!resp.ok) {
          const msg = await readErrorText(resp);
          if (!scheduleID && action === "approve" && resp.status === 409 && msg.includes("revision")) {
            postToParent({ type: "intelligence:embed-changed" });
            const u = new URL(window.location.href);
            u.searchParams.set("err", "proposal_changed");
            window.location.replace(u.toString());
            return;
          }
          setError(msg);
          setButtonsDisabled(false);
          postToParent(failedMessage());
          return;
        }
        postToParent(decidedMessage(action));
        window.location.replace(window.location.href);
      } catch (e) {
        setError(e instanceof Error ? e.message : String(e));
        setButtonsDisabled(false);
        postToParent(failedMessage());
      }
    }
    if (approveForm) {
      approveForm.addEventListener("submit", (ev) => {
        if (opaqueOrigin) {
          guardNativeSubmit(ev);
          return;
        }
        ev.preventDefault();
        decide("approve");
      });
    }
    if (rejectForm) {
      rejectForm.addEventListener("submit", (ev) => {
        if (opaqueOrigin) {
          guardNativeSubmit(ev);
          return;
        }
        ev.preventDefault();
        decide("reject");
      });
    }
    if (decided === "approve" || decided === "reject") {
      postToParent(decidedMessage(decided));
    } else if (errEl?.textContent?.trim()) {
      postToParent(failedMessage());
    }
    postReady();
    reportHeight();
  }
  init();
})();
