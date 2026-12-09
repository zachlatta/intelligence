// mcp_embed.ts: runs inside Intelligence's own origin (/embed/workflow-proposals/{id})
// framed by the ui://intelligence/review MCP App card.
//
// Security boundary: this script never accepts approve/reject/sign-in commands over
// postMessage. Only direct user clicks in this same-origin document call /embed/api/*
// with the HttpOnly Partitioned embed cookie and the per-proposal CSRF token rendered
// into this page's HTML.

const rootEl = document.getElementById("embed");
const errEl = document.getElementById("err");

function postToParent(msg: Record<string, unknown>): void {
  if (window.parent && window.parent !== window) {
    window.parent.postMessage(msg, "*");
  }
}

function setError(msg: string): void {
  if (errEl) errEl.textContent = msg;
  reportHeight();
}

let lastHeight = -1;
function reportHeight(): void {
  const height = Math.ceil(document.documentElement.getBoundingClientRect().height);
  if (height <= 0 || height === lastHeight) return;
  lastHeight = height;
  postToParent({ type: "intelligence:embed-height", height });
}

function cleanReloadURL(signedInAttempt: boolean): string {
  const u = new URL(window.location.href);
  if (signedInAttempt) u.searchParams.set("signed_in", "1");
  else u.searchParams.delete("signed_in");
  return u.toString();
}

function setButtonsDisabled(disabled: boolean): void {
  document.querySelectorAll<HTMLButtonElement>("button").forEach((b) => {
    b.disabled = disabled;
  });
}

async function readErrorText(resp: Response): Promise<string> {
  const text = (await resp.text()).trim();
  return text || `Request failed (${resp.status})`;
}

function init(): void {
  if (!rootEl) return;

  // If the host's outer sandbox stripped allow-same-origin, this frame has an opaque
  // origin ("null") and cannot hold cookies or pass sameOrigin checks. Tell the card
  // to fall back to the external browser link.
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

  // Accept ONLY validated light/dark theme hints from the outer card; never actions.
  window.addEventListener("message", (ev: MessageEvent) => {
    if (ev.source !== window.parent) return;
    const data = ev.data as Record<string, unknown> | null;
    if (!data || typeof data !== "object" || data.type !== "intelligence:embed-theme") return;
    if (data.theme === "dark" || data.theme === "light") {
      document.documentElement.dataset.theme = data.theme;
      document.documentElement.style.colorScheme = data.theme;
    }
  });

  if (typeof ResizeObserver !== "undefined") {
    new ResizeObserver(() => reportHeight()).observe(document.documentElement);
  }

  const signinForm = document.getElementById("signin-form") as HTMLFormElement | null;
  if (signinForm) {
    signinForm.addEventListener("submit", async (ev) => {
      ev.preventDefault();
      setError("");
      const username = (document.getElementById("username") as HTMLInputElement | null)?.value ?? "";
      const password = (document.getElementById("password") as HTMLInputElement | null)?.value ?? "";
      setButtonsDisabled(true);
      try {
        const resp = await fetch("/embed/api/session", {
          method: "POST",
          credentials: "same-origin",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ username, password }),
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

  const signoutBtn = document.querySelector<HTMLButtonElement>('[data-action="signout"]');
  if (signoutBtn) {
    signoutBtn.addEventListener("click", async () => {
      setError("");
      setButtonsDisabled(true);
      try {
        const resp = await fetch("/embed/api/session", {
          method: "DELETE",
          credentials: "same-origin",
          headers: { "X-CSRF-Token": logoutCSRF },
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
  const toggleApprove = document.querySelector<HTMLButtonElement>('[data-action="toggle-approve"]');
  const cancelApprove = document.querySelector<HTMLButtonElement>('[data-action="cancel-approve"]');
  const rejectBox = document.getElementById("reject-box");
  const toggleReject = document.querySelector<HTMLButtonElement>('[data-action="toggle-reject"]');
  const cancelReject = document.querySelector<HTMLButtonElement>('[data-action="cancel-reject"]');
  if (toggleApprove && approveBox) {
    toggleApprove.addEventListener("click", () => {
      if (rejectBox) rejectBox.classList.remove("open");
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
      if (approveBox) approveBox.classList.remove("open");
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

  async function decide(action: "approve" | "reject"): Promise<void> {
    setError("");
    const payload: Record<string, unknown> = {};
    if (action === "approve") {
      const secrets: Array<{ name: string; value: string }> = [];
      document.querySelectorAll<HTMLInputElement | HTMLTextAreaElement>("[data-secret-name]").forEach((input) => {
        const name = input.dataset.secretName ?? "";
        if (name && input.value !== "") {
          secrets.push({ name, value: input.value });
        }
      });
      if (secrets.length > 0) payload.secrets = secrets;
    } else {
      const reason = (document.getElementById("reject-reason") as HTMLInputElement | null)?.value.trim() ?? "";
      if (reason) payload.reason = reason;
    }
    setButtonsDisabled(true);
    try {
      const resp = await fetch(`/embed/api/workflow-proposals/${encodeURIComponent(proposalID)}/${action}`, {
        method: "POST",
        credentials: "same-origin",
        headers: {
          "Content-Type": "application/json",
          "X-CSRF-Token": csrf,
        },
        body: JSON.stringify(payload),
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

  const confirmApproveBtn = document.querySelector<HTMLButtonElement>('[data-action="confirm-approve"]');
  if (confirmApproveBtn) {
    confirmApproveBtn.addEventListener("click", () => {
      void decide("approve");
    });
  }

  const confirmRejectBtn = document.querySelector<HTMLButtonElement>('[data-action="confirm-reject"]');
  if (confirmRejectBtn) {
    confirmRejectBtn.addEventListener("click", () => {
      void decide("reject");
    });
  }

  postToParent({ type: "intelligence:embed-ready" });
  reportHeight();
}

init();
