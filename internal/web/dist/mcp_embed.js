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
  function cleanReloadURL(signedInAttempt) {
    const u = new URL(window.location.href);
    if (signedInAttempt)
      u.searchParams.set("signed_in", "1");
    else
      u.searchParams.delete("signed_in");
    return u.toString();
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
  function init() {
    if (!rootEl)
      return;
    if (window.origin === "null") {
      postToParent({ type: "intelligence:embed-unavailable", reason: "opaque-origin" });
      return;
    }
    const state = rootEl.dataset.state ?? "";
    const proposalID = rootEl.dataset.proposalId ?? "";
    const csrf = rootEl.dataset.csrf ?? "";
    const logoutCSRF = rootEl.dataset.logoutCsrf ?? "";
    const params = new URLSearchParams(window.location.search);
    if (params.get("signed_in") === "1" && state === "signed-out") {
      setError("Embedded sign-in cookies are blocked here; use Open in Intelligence.");
      postToParent({ type: "intelligence:embed-unavailable", reason: "cookies-blocked" });
      return;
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
      }
    });
    if (typeof ResizeObserver !== "undefined") {
      new ResizeObserver(() => reportHeight()).observe(document.documentElement);
    }
    const signinForm = document.getElementById("signin-form");
    if (signinForm) {
      signinForm.addEventListener("submit", async (ev) => {
        ev.preventDefault();
        setError("");
        const username = document.getElementById("username")?.value ?? "";
        const password = document.getElementById("password")?.value ?? "";
        setButtonsDisabled(true);
        try {
          const resp = await fetch("/embed/api/session", {
            method: "POST",
            credentials: "same-origin",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify({ username, password })
          });
          if (!resp.ok) {
            setError(await readErrorText(resp));
            setButtonsDisabled(false);
            return;
          }
          window.location.replace(cleanReloadURL(true));
        } catch (e) {
          setError(e instanceof Error ? e.message : String(e));
          setButtonsDisabled(false);
        }
      });
    }
    const signoutBtn = document.querySelector('[data-action="signout"]');
    if (signoutBtn) {
      signoutBtn.addEventListener("click", async () => {
        setError("");
        setButtonsDisabled(true);
        try {
          const resp = await fetch("/embed/api/session", {
            method: "DELETE",
            credentials: "same-origin",
            headers: { "X-CSRF-Token": logoutCSRF }
          });
          if (!resp.ok) {
            setError(await readErrorText(resp));
            setButtonsDisabled(false);
            return;
          }
          window.location.replace(cleanReloadURL(false));
        } catch (e) {
          setError(e instanceof Error ? e.message : String(e));
          setButtonsDisabled(false);
        }
      });
    }
    const approveBox = document.getElementById("approve-box");
    const toggleApprove = document.querySelector('[data-action="toggle-approve"]');
    const cancelApprove = document.querySelector('[data-action="cancel-approve"]');
    const rejectBox = document.getElementById("reject-box");
    const toggleReject = document.querySelector('[data-action="toggle-reject"]');
    const cancelReject = document.querySelector('[data-action="cancel-reject"]');
    if (toggleApprove && approveBox) {
      toggleApprove.addEventListener("click", () => {
        if (rejectBox)
          rejectBox.classList.remove("open");
        approveBox.classList.toggle("open");
        reportHeight();
      });
    }
    if (cancelApprove && approveBox) {
      cancelApprove.addEventListener("click", () => {
        approveBox.classList.remove("open");
        reportHeight();
      });
    }
    if (toggleReject && rejectBox) {
      toggleReject.addEventListener("click", () => {
        if (approveBox)
          approveBox.classList.remove("open");
        rejectBox.classList.toggle("open");
        reportHeight();
      });
    }
    if (cancelReject && rejectBox) {
      cancelReject.addEventListener("click", () => {
        rejectBox.classList.remove("open");
        reportHeight();
      });
    }
    async function decide(action) {
      setError("");
      const payload = {};
      if (action === "approve") {
        const secrets = [];
        document.querySelectorAll("[data-secret-name]").forEach((input) => {
          const name = input.dataset.secretName ?? "";
          if (name && input.value !== "") {
            secrets.push({ name, value: input.value });
          }
        });
        if (secrets.length > 0)
          payload.secrets = secrets;
      } else {
        const reason = document.getElementById("reject-reason")?.value.trim() ?? "";
        if (reason)
          payload.reason = reason;
      }
      setButtonsDisabled(true);
      try {
        const resp = await fetch(`/embed/api/workflow-proposals/${encodeURIComponent(proposalID)}/${action}`, {
          method: "POST",
          credentials: "same-origin",
          headers: {
            "Content-Type": "application/json",
            "X-CSRF-Token": csrf
          },
          body: JSON.stringify(payload)
        });
        if (!resp.ok) {
          setError(await readErrorText(resp));
          setButtonsDisabled(false);
          return;
        }
        postToParent({ type: "intelligence:embed-decided", proposalId: proposalID, decision: action });
        window.location.replace(cleanReloadURL(false));
      } catch (e) {
        setError(e instanceof Error ? e.message : String(e));
        setButtonsDisabled(false);
      }
    }
    const confirmApproveBtn = document.querySelector('[data-action="confirm-approve"]');
    if (confirmApproveBtn) {
      confirmApproveBtn.addEventListener("click", () => {
        decide("approve");
      });
    }
    const confirmRejectBtn = document.querySelector('[data-action="confirm-reject"]');
    if (confirmRejectBtn) {
      confirmRejectBtn.addEventListener("click", () => {
        decide("reject");
      });
    }
    postToParent({ type: "intelligence:embed-ready" });
    reportHeight();
  }
  init();
})();
