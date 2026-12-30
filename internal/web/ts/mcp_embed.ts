// mcp_embed.ts: runs inside Intelligence's own origin (/embed/workflow-proposals/{id}, or
// /embed/workflow-schedules/{id}, which also handles model changes and first approvals) framed by the ui://intelligence/review MCP
// App card.
//
// An agent token request's panel (/embed/agent-tokens/{id}, data-kind="agent_token") decides only by
// its native form post. Only its permission checkboxes are copied to a renewed panel.
// A run's sign-off panel (/embed/signoffs/{run}, data-kind="signoff") is the same: its
// forms carry any requested secrets and, for external MCP hosts, the account password. This script never reads
// those: it only shows or masks a secret's field and turns the fields off for an answer without them.
//
// Security boundary: this script never accepts approve/reject commands over postMessage.
// Only direct user clicks in this document call /embed/api/* (or submit /embed/form/* in
// opaque-origin sandboxes) using the presigned, proposal-scoped token rendered into this page.
// No cookies are read here.
//
// A panel in Bots (data-bots) arrives with its buttons off and its forms without an address. This
// script turns them on only where Bots puts a panel: in a card, itself in a page of this site.
//
// The panel tells the card only whether the reader changed something in it, never what. The card may
// have it hold that (nothing can be sent from then on) or take its choices to a new address of the same
// version (lib/panel_gate.ts). Neither can decide anything.

import { watchAim } from "./lib/aim";
import { holdWords, panelGate, type Dirty } from "./lib/panel_gate";

const rootEl = document.getElementById("embed");
const errEl = document.getElementById("err");
const inBots = rootEl?.dataset.bots !== undefined;

// framedByBots says that the frames above this one are a card (which has no origin) and a page of
// this site, and nothing else. A browser that does not say what is above decides nothing here.
function framedByBots(): boolean {
  const above = window.location.ancestorOrigins as DOMStringList | undefined;
  return !!above && above.length === 2 && above[0] === "null" && above[1] === window.location.origin;
}

const locked = inBots && !framedByBots();

function postToParent(msg: Record<string, unknown>): void {
  if (window.parent && window.parent !== window) {
    window.parent.postMessage(msg, "*");
  }
}

function setError(msg: string): void {
  if (errEl && !document.querySelector('[data-action="restart"]')) errEl.textContent = msg; // a held panel keeps its notice
  reportHeight();
}

let lastHeight = -1;
function reportHeight(): void {
  const height = Math.ceil(document.documentElement.getBoundingClientRect().height);
  if (height <= 0 || height === lastHeight) return;
  lastHeight = height;
  postToParent({ type: "intelligence:embed-height", height });
}

// showHold says why the panel stays, with a button that only asks the card for a new one ("" for none).
function showHold(message: string, reload: string): void {
  let notice = errEl ?? document.getElementById("group-error");
  if (!notice) {
    notice = document.createElement("p");
    notice.className = "error";
    notice.setAttribute("role", "alert");
    document.body.append(notice);
  }
  notice.hidden = false;
  notice.textContent = message;
  document.querySelector('[data-action="restart"]')?.remove();
  if (reload) {
    const button = document.createElement("button");
    button.type = "button";
    button.dataset.action = "restart";
    button.textContent = reload;
    button.addEventListener("click", () => postToParent({ type: "intelligence:embed-restart" }));
    notice.after(button);
  }
  reportHeight();
}

// heldBy is the hold in a message from the card, or null.
function heldBy(ev: MessageEvent): { message: string; reload: string } | null {
  const data = ev.data as Record<string, unknown> | null;
  if (ev.source !== window.parent || !data || typeof data !== "object" || data.type !== "intelligence:embed-hold" || typeof data.message !== "string") return null;
  return { message: data.message, reload: data.allowReload === true ? String(data.reload || "Reload form") : "" };
}

// keepDisabled has the buttons the server turned off for good in this document: an Approve that waits,
// say. In Bots every decision button (name=once) arrives off until its frame is checked, so there only
// a marked one stays off.
const keepDisabled = new WeakSet(document.querySelectorAll<HTMLButtonElement>(
  "button[disabled]:not([hidden]):is([data-keep-disabled], :not([name=once]))",
));

function setButtonsDisabled(disabled: boolean): void {
  document.querySelectorAll<HTMLButtonElement>("button:not([hidden])").forEach((b) => {
    b.disabled = disabled || keepDisabled.has(b) || (locked && b.type === "submit");
  });
}

async function readErrorText(resp: Response): Promise<string> {
  const text = (await resp.text()).trim();
  return text || `Request failed (${resp.status})`;
}

function formatLocalTimes(): void {
  document.querySelectorAll<HTMLTimeElement>("time[datetime]").forEach((el) => {
    const raw = el.getAttribute("datetime") ?? "";
    if (!raw) return;
    const d = new Date(raw);
    if (!Number.isNaN(d.getTime())) el.textContent = d.toLocaleString();
  });
}

// unlock gives a Bots panel's forms their addresses.
function unlock(): void {
  document.querySelector("[data-framed]")?.remove();
  document.querySelectorAll<HTMLElement>("[data-post]").forEach((el) => {
    const to = el.dataset.post ?? "";
    if (el instanceof HTMLFormElement) {
      el.setAttribute("method", "post");
      el.setAttribute("action", to);
    } else {
      el.setAttribute("formaction", to);
    }
  });
}

// The server takes a decline reason of this length at most (internal/workflow/proposals.go).
const MAX_REASON_BYTES = 2000;

// The server refuses contradictory scopes and ignores launch repositories without launch.
// Catch both before the reader loses their edits.
function narrowingConflict(form: HTMLFormElement): string {
  const repos = form.querySelector<HTMLInputElement>("[name=launchRepos]");
  if (repos && repos.value.trim() && repos.value !== repos.defaultValue && !form.querySelector('[name=actions][value=launch]:checked')) {
    return "Launch is unchecked. Check it, or clear Launch only in to approve without it.";
  }
  const target = form.querySelector<HTMLInputElement>("[name=scopeValue]")?.value.trim().toLowerCase() ?? "";
  const kind = form.querySelector<HTMLSelectElement>("[name=scope]")?.value ?? "";
  if (!target) return "";
  if (!kind) return "You named what to narrow this to, but the scope is still “As asked”. Choose what kind it is, or clear it.";
  const boxes = Array.from(form.querySelectorAll<HTMLInputElement>("input[name=workflows]"));
  if (kind === "workflow" && boxes.length > 0 && !boxes.some((box) => box.checked && box.value.toLowerCase() === target)) {
    return "The workflow you narrowed this to is not checked under Workflows. Check it, or choose another.";
  }
  return "";
}

// guardAnswers keeps a press from sending an answer that it was not aimed at (lib/aim.ts), and a choice from
// dropping what is typed in the reply form. Each press not taken is told so.
const EARLY = "Nothing sent. Tap again.";
const SILENT = "Nothing sent. Tap again. If this happens again, reload the page.";
const TYPED = "Nothing sent. Clear what you typed, or use Send answer.";
const PAUSE_MS = 400;
const LOOK_MS = 1000; // how long the frames above have to say where this one is

function guardAnswers(root: HTMLElement, rest: number): void {
  const note = document.getElementById("answer-note");
  let quiet: ReturnType<typeof setTimeout> | undefined;
  const say = (words: string): void => {
    if (!note) return;
    note.textContent = ""; // the same words again are news too
    clearTimeout(quiet);
    quiet = setTimeout(() => {
      note.textContent = words;
      quiet = setTimeout(() => { note.textContent = ""; }, 8000);
    }, 20);
  };
  const aim = watchAim(root, () => root.querySelectorAll(".choices button, .compact-actions button"), PAUSE_MS);
  aim.hold(rest);
  // typed says whether the reply form holds something. It never reads a secret: an empty field shows its placeholder.
  const typed = (): boolean => {
    if (root.querySelector<HTMLTextAreaElement>("textarea[name=text]")?.value.trim()) return true;
    return Array.from(root.querySelectorAll('[name^="secret:"]')).some((el) => !el.matches(":placeholder-shown"));
  };
  // A press can get here before the news that the card has just moved. So the frames above look once more before
  // it is sent: what they say can only refuse it. Then the button is pressed as a key would. The tap was for what
  // the panel held then, so anything filled in meanwhile drops it.
  let waiting: { press: string; done: (looked: boolean) => void; drop: () => void } | null = null;
  const look = (button: HTMLElement, began: number): void => {
    const press = root.dataset.version + ":" + crypto.getRandomValues(new Uint32Array(4)).join("-");
    const end = performance.now() + LOOK_MS;
    const done = (looked: boolean): void => {
      drop();
      if (!looked || performance.now() >= end) say(SILENT);
      else if (aim.early(began)) say(EARLY);
      else button.click();
    };
    const silent = setTimeout(() => done(false), LOOK_MS);
    const drop = (): void => {
      clearTimeout(silent);
      waiting = null;
    };
    waiting = { press, done, drop };
    postToParent({ type: "intelligence:embed-check", press });
  };
  for (const type of ["input", "change"]) {
    root.addEventListener(type, () => {
      if (!waiting) return;
      waiting.drop();
      say(EARLY);
    });
  }
  document.addEventListener("click", (ev) => {
    const el = ev.target instanceof Element ? ev.target : null;
    if (!el?.closest(".choices, .compact-actions")) return;
    const began = aim.press(ev);
    const button = el.closest<HTMLElement>("button[type=submit]");
    const words = waiting ? "" : aim.early(began) ? EARLY : button?.closest(".choices") && typed() ? TYPED : "";
    if (!waiting && !words && (!button || began === Infinity)) return;
    ev.preventDefault();
    ev.stopImmediatePropagation();
    if (words) say(words);
    else if (!waiting && button) look(button, began);
  }, true);
  // The card says when this frame moved, that it looked, and when it stopped a tap itself. None can send
  // anything but a press that is waiting here.
  window.addEventListener("message", (ev: MessageEvent) => {
    if (ev.source !== window.parent) return;
    const { type, press, hidden } = (ev.data ?? {}) as { type?: unknown; press?: unknown; hidden?: unknown };
    if (type === "intelligence:embed-moved") {
      aim.hold();
      aim.watch(hidden !== true);
    }
    if (type === "intelligence:embed-checked" && waiting?.press === press) waiting?.done(true);
    if (type === "intelligence:embed-early") say(EARLY);
  });
}

// A Bots panel's form tokens last 15 minutes, so it loads again before then, unless it is in use.
const RENEW_MS = 12 * 60 * 1000;

function init(): void {
  if (!rootEl) return;
  formatLocalTimes();
  // Only these checkboxes can cross a renewal. The GET must verify the same
  // request before any choices are applied or the forms are unlocked.
  const transferable = 'input[type=checkbox]:is([name=selected],[name=actions],[name=workflows])';
  const choices = rootEl.querySelectorAll<HTMLInputElement>(transferable);
  const version = rootEl.dataset.version || rootEl.dataset.revision;
  const previous = new URLSearchParams(window.location.hash.slice(1));
  const reviewAgain = (): void => postToParent({ type: "intelligence:embed-unavailable", reason: "review" });
  if (new URLSearchParams(window.location.search).has("renew")) {
    if (!inBots || locked || !version || previous.get("version") !== version || !rootEl.querySelector("button[name=once]")) {
      return reviewAgain();
    }
    choices.forEach((box) => { box.checked = previous.getAll(box.name).includes(box.value); });
  }
  let dirty: Dirty = "none";
  if (locked) {
    document.addEventListener("submit", (ev) => {
      ev.preventDefault();
      ev.stopImmediatePropagation();
    }, true);
  } else if (inBots) {
    if (rootEl.dataset.kind === "group") {
      const retry = rootEl.querySelector<HTMLElement>("[data-retry]")?.dataset.retry;
      if (retry) {
        window.location.replace(retry);
        return;
      }
      // Only apply the previous choices to the group this GET verified.
      const error = document.getElementById("group-error");
      if (error && previous.has("error")) {
        error.textContent = previous.get("error");
        error.hidden = false;
        const selected = new Set(previous.getAll("selected"));
        rootEl.querySelectorAll<HTMLInputElement>("input[name=selected]").forEach((box) => {
          box.checked = selected.has(box.value);
        });
      }
    }
    unlock();
  }
  document.querySelectorAll('[data-action="open"]').forEach((el) => el.addEventListener("click", (ev) => {
    // A card's frame cannot open a tab, so there the card is asked to; a page of its own just follows the link.
    if (el instanceof HTMLAnchorElement && window.origin !== "null") return;
    ev.preventDefault();
    postToParent({ type: "intelligence:embed-open" });
  }));

  document.querySelectorAll<HTMLDetailsElement>("details.compact-more").forEach((el) => {
    el.addEventListener("toggle", () => reportHeight());
  });

  // Chromium can skip the disabled submit button on checkboxes and on macOS selects.
  // Space still activates a focused button. In Bots, Enter never sends a sign-off.
  document.addEventListener("keydown", (ev) => {
    if (ev.key === "Enter" && (ev.target instanceof HTMLSelectElement ||
        (inBots && rootEl.dataset.kind === "signoff" && ev.target instanceof HTMLButtonElement && ev.target.type === "submit") ||
        (ev.target instanceof HTMLInputElement && ev.target.type === "checkbox"))) {
      ev.preventDefault();
    }
  });

  // When an outer host sandbox omits allow-same-origin (e.g. T3 Code's allow-scripts allow-forms),
  // this frame has an opaque origin ("null"), so fetch() sends Origin: null and is refused by
  // sameOrigin(). Native HTML form POSTs to /embed/form/* carry the presigned token in the form
  // body and work without cookies or allow-same-origin.
  const opaqueOrigin = window.origin === "null";
  let submitting = false;

  const proposalID = rootEl.dataset.proposalId ?? "";
  // A schedule's panel approves the version it shows (data-version), at its own route.
  const scheduleID = rootEl.dataset.kind === "schedule" ? rootEl.dataset.scheduleId ?? "" : "";
  const token = rootEl.dataset.token ?? "";
  const decided = rootEl.dataset.decided ?? "";
  const apiBase = scheduleID
    ? `/embed/api/workflow-schedules/${encodeURIComponent(scheduleID)}`
    : `/embed/api/workflow-proposals/${encodeURIComponent(proposalID)}`;
  const decidedMessage = (decision: string): Record<string, unknown> =>
    scheduleID
      ? { type: "intelligence:embed-decided", scheduleId: scheduleID, decision }
      : { type: "intelligence:embed-decided", proposalId: proposalID, decision };
  const failedMessage = (): Record<string, unknown> =>
    scheduleID
      ? { type: "intelligence:embed-failed", scheduleId: scheduleID }
      : { type: "intelligence:embed-failed", proposalId: proposalID };

  // An expired or invalid presigned link cannot approve anything: hand back to the card, which
  // drops the frame and offers Open in Intelligence instead.
  const pageState = rootEl.dataset.state ?? "";
  if (pageState === "changed") {
    // This page answers a press that recorded nothing. It stays if the reader had changed the panel.
    window.addEventListener("message", (ev: MessageEvent) => {
      const hold = heldBy(ev);
      if (hold) showHold(hold.message, hold.reload);
    });
    postToParent({ type: "intelligence:embed-changed" });
    return;
  }
  if (pageState === "expired" || pageState === "invalid") {
    postToParent({ type: "intelligence:embed-unavailable", reason: "link-" + pageState });
    return;
  }

  // Count from navigation, before the server minted proof. Stop accepting
  // submissions at the renewal deadline even if a background timer was delayed.
  const timed = inBots && !locked && !!rootEl.querySelector("button[name=once]");
  let expired = false; // for good: this document sends nothing more
  const due = (): boolean => expired || timed && (Date.now() - performance.timeOrigin >= RENEW_MS || performance.now() >= RENEW_MS);
  // A press begun before this layout settled must not decide a request.
  const changed = new URLSearchParams(window.location.search).has("changed");
  const rest = changed ? 1500 : 400;
  let settling = true;
  setButtonsDisabled(true);
  window.setTimeout(() => {
    settling = false;
    if (!submitting && !due()) setButtonsDisabled(false);
  }, rest);
  if (rootEl.dataset.signoffKind === "question") guardAnswers(rootEl, rest);
  let pressing = false;
  const interacting = (): boolean => pressing || !!document.activeElement?.matches("input:not([type=checkbox]),textarea,select");
  const activity = (): void => postToParent({
    type: "intelligence:embed-activity",
    busy: interacting() || submitting,
    dirty,
  });
  // Choices that came from the panel before are the reader's too.
  if (Array.from(choices).some((box) => box.checked !== box.defaultChecked)) dirty = "choices";
  window.addEventListener("pointerdown", () => { pressing = true; activity(); }, true);
  for (const name of ["pointerup", "pointercancel", "blur"]) {
    window.addEventListener(name, () => { pressing = false; setTimeout(activity, 0); });
  }
  window.addEventListener("focusin", activity);
  window.addEventListener("focusout", () => setTimeout(activity, 0));
  activity();
  function clearSecrets(): void {
    document.querySelectorAll<HTMLInputElement | HTMLTextAreaElement>('input[type=password], [data-secret-name], [name^="secret:"], [name=password]').forEach((input) => {
      input.value = "";
      if (expired) input.disabled = true;
    });
  }
  // explain says what is wrong with what the reader entered, until they change something.
  let explained = false;
  function explain(why: string): void {
    setError(why);
    explained = true;
  }
  // stopSubmit keeps a press in the panel, with everything still there to correct and field in sight.
  function stopSubmit(ev: SubmitEvent, why: string, field: Element | null): void {
    ev.preventDefault();
    if (submitting || settling || due()) return;
    field?.closest("details")?.setAttribute("open", "");
    explain(why);
  }
  // Not now leaves a sign-off for later in one tap. What the reader changed in it would be lost, so
  // then it asks first, and only a second, separate tap discards that.
  document.querySelectorAll<HTMLButtonElement>('[data-action="not-now"]').forEach((button) => {
    const label = button.textContent;
    let discard: "" | "settling" | "ready" = "";
    button.addEventListener("click", () => {
      if (discard === "settling") return;
      if (dirty === "none" || discard === "ready") return postToParent({ type: "intelligence:embed-not-now" });
      discard = "settling";
      button.textContent = "Discard draft";
      button.disabled = true;
      window.setTimeout(() => {
        if (discard === "settling") discard = "ready";
        if (!submitting && !due()) button.disabled = false;
      }, 400);
      explain("You have unsaved text. Press again to discard it and leave for later, or keep editing.");
    });
    document.addEventListener("input", () => {
      discard = "";
      button.textContent = label;
    });
  });
  document.querySelectorAll<HTMLButtonElement>("[data-confirm]").forEach((button) => {
    button.addEventListener("click", (e) => {
      if (button.dataset.confirmed === "yes") return;
      e.preventDefault();
      button.textContent = button.dataset.confirm ?? "Confirm";
      button.dataset.confirmed = "settling";
      button.disabled = true;
      window.setTimeout(() => {
        button.dataset.confirmed = "yes";
        if (!submitting && !due()) button.disabled = false;
      }, 400);
      reportHeight();
    });
  });
  document.querySelectorAll<HTMLFormElement>("form[data-native], #group-form").forEach((form) => {
    form.addEventListener("submit", guardNativeSubmit);
  });
  function guardNativeSubmit(ev: SubmitEvent): boolean {
    const confirm = (ev.currentTarget as HTMLFormElement).querySelector<HTMLButtonElement>("[data-confirm]");
    if (submitting || settling || due() || (confirm && (ev.submitter !== confirm || confirm.dataset.confirmed !== "yes"))) {
      ev.preventDefault();
      return false;
    }
    submitting = true;
    activity();
    setTimeout(() => { clearSecrets(); setButtonsDisabled(true); }, 0);
    return true;
  }

  // hold keeps the document, its text and choices, for reading and copying, and sends nothing from it.
  function hold(message: string, reload: string): void {
    expired = true;
    clearSecrets();
    setButtonsDisabled(true);
    showHold(message, reload);
  }

  // renew loads the same version again, at its own address or the new one the card has for it.
  let renewing = false;
  const renew = (to?: URL): void => {
    if (expired || renewing || submitting || (!to && !due())) return;
    setButtonsDisabled(true);
    const u = to ?? new URL(window.location.href);
    const same = version !== undefined && version !== "" && !u.pathname.startsWith("/embed/form/");
    const next = panelGate("renewal", dirty, !to && interacting());
    if (next === "keep") return;
    if (next === "hold" || (next === "carry" && !same)) {
      const { message, reload } = holdWords("renewal");
      return hold(message, reload);
    }
    renewing = true;
    clearSecrets();
    if (!same) return reviewAgain();
    const saved = new URLSearchParams({ version });
    choices.forEach((box) => { if (box.checked) saved.append(box.name, box.value); });
    u.hash = saved.toString();
    // Changing the fragment alone would leave the old document in place.
    u.searchParams.set("renew", String(Date.now()));
    for (const k of ["decided", "err", "changed"]) u.searchParams.delete(k);
    rootEl!.inert = true;
    postToParent({ type: "intelligence:embed-renewing" });
    window.location.replace(u.toString());
  };
  document.addEventListener("input", (ev) => {
    if (!(ev.target instanceof Element) || expired) return;
    if (explained) {
      explained = false;
      setError("");
    }
    if (!ev.target.matches(transferable)) dirty = "draft";
    else if (dirty === "none") dirty = "choices";
    activity();
    if (timed) renew();
  });
  if (timed) {
    window.setTimeout(() => renew(), Math.max(0, Math.ceil(RENEW_MS - performance.now())));
    document.addEventListener("visibilitychange", () => renew());
    for (const name of ["pointerup", "pointercancel", "blur", "focusout"]) {
      window.addEventListener(name, () => setTimeout(() => renew(), 0));
    }
  }

  // Accept ONLY these from the outer card: validated light/dark theme hints, and what turns this panel
  // off or loads it again (and what guardAnswers hears); never a decision.
  window.addEventListener("message", (ev: MessageEvent) => {
    if (ev.source !== window.parent) return;
    const data = ev.data as Record<string, unknown> | null;
    if (!data || typeof data !== "object") return;
    const asked = heldBy(ev);
    if (asked && !submitting) return hold(asked.message, asked.reload);
    if (data.type === "intelligence:embed-renew" && typeof data.url === "string") {
      const to = URL.canParse(data.url) ? new URL(data.url) : null;
      if (to?.origin === window.location.origin && to.pathname.startsWith("/embed/") && !to.pathname.startsWith("/embed/form/")) renew(to);
      return;
    }
    if (data.type !== "intelligence:embed-theme") return;
    if (data.theme === "dark" || data.theme === "light") {
      document.documentElement.dataset.theme = data.theme;
      document.documentElement.style.colorScheme = data.theme;
      document.querySelectorAll<HTMLInputElement>('input[name="theme"]').forEach((input) => {
        input.value = data.theme as string;
      });
    }
  });

  if (typeof ResizeObserver !== "undefined") {
    new ResizeObserver(() => reportHeight()).observe(document.documentElement);
  }

  function postReady(): void {
    const msg: Record<string, unknown> = { type: "intelligence:embed-ready" };
    if (document.getElementById("needs-proof")) {
      msg.needsProof = true;
    } else if (rootEl?.dataset.kind === "group") {
      msg.members = Array.from(document.querySelectorAll<HTMLInputElement>("input[name=selected]"), (input) => input.value + ":" + input.dataset.revision);
    }
    if (rootEl?.dataset.kind === "signoff") msg.needsPassword = rootEl.dataset.needsPassword !== "false";
    if (rootEl?.dataset.version) msg.version = rootEl.dataset.version;
    if (rootEl?.dataset.revision) msg.revision = Number(rootEl.dataset.revision);
    postToParent(msg);
  }

  if (rootEl.dataset.kind === "group" || rootEl.dataset.kind === "request") {
    if (decided) postToParent({ type: "intelligence:embed-decided", decision: decided });
    else postReady();
    reportHeight();
    return;
  }

  if (rootEl.dataset.kind === "agent_token") {
    const form = document.getElementById("decide-form") as HTMLFormElement | null;
    form?.addEventListener("submit", (ev) => {
      const conflict = ev.submitter?.dataset.action === "approve" ? narrowingConflict(form) : "";
      if (conflict) stopSubmit(ev, conflict, form.querySelector("[name=scopeValue], [name=launchRepos]"));
      else guardNativeSubmit(ev);
    });
    const decidedToken = rootEl.dataset.decided ?? "";
    if (decidedToken === "approve" || decidedToken === "deny" || decidedToken === "revoke") {
      postToParent({ type: "intelligence:embed-decided", agentTokenId: rootEl.dataset.agentTokenId ?? "", decision: decidedToken });
    } else if (errEl?.textContent?.trim()) {
      postToParent({ type: "intelligence:embed-failed", agentTokenId: rootEl.dataset.agentTokenId ?? "" });
    }
    postReady();
    reportHeight();
    return;
  }

  if (rootEl.dataset.kind === "signoff") {
    // With secrets, both buttons submit the same form and carry its note.
    const reply = document.querySelector<HTMLTextAreaElement>("#reply-form textarea[name=text]");
    const note = document.querySelector<HTMLInputElement>("#approve-form input[name=text]");
    for (const id of ["approve-form", "reply-form", "decide-form"]) {
      (document.getElementById(id) as HTMLFormElement | null)?.addEventListener("submit", (ev) => {
        if (id === "approve-form" && reply?.value.trim()) {
          return stopSubmit(ev, "Your reply is not sent with an approval. Send it, or clear it to approve.", reply);
        }
        if (id === "reply-form" && note?.value.trim()) {
          return stopSubmit(ev, "Your approval note is not sent with a reply. Clear it to send the reply.", note);
        }
        guardNativeSubmit(ev);
      });
    }
    // A question's choices are forms of their own, each a whole answer.
    document.querySelectorAll<HTMLFormElement>(".choice-form").forEach((form) => form.addEventListener("submit", guardNativeSubmit));
    document.querySelector("details.reply-instead")?.addEventListener("toggle", () => reportHeight());
    document.querySelectorAll<HTMLButtonElement>("[data-toggle-secret]").forEach((btn) => {
      btn.addEventListener("click", () => {
        const field = document.getElementById(btn.dataset.toggleSecret ?? "");
        const show = btn.textContent === "Show";
        if (field instanceof HTMLInputElement) field.type = show ? "text" : "password";
        else field?.classList.toggle("masked", !show);
        btn.textContent = show ? "Hide" : "Show";
        btn.setAttribute("aria-label", (btn.getAttribute("aria-label") ?? "").replace(/^(Show|Hide)/, btn.textContent));
      });
    });
    // Disabled fields are neither required nor sent.
    const without = document.getElementById("without-secrets") as HTMLInputElement | null;
    const syncFields = (): void => {
      const fields = document.getElementById("secret-fields") as HTMLFieldSetElement | null;
      if (fields && without) fields.disabled = without.checked;
    };
    without?.addEventListener("change", syncFields);
    syncFields(); // a browser may restore the box as it was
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

  const approveForm = document.getElementById("approve-form") as HTMLFormElement | null;
  const rejectForm = document.getElementById("reject-form") as HTMLFormElement | null;

  // keepRefused holds a changed panel whose press was refused, with what the reader entered but its secrets.
  function keepRefused(): void {
    const { message, reload } = holdWords("revision");
    hold(message, reload);
    postToParent({ type: "intelligence:embed-changed", kept: true });
  }

  async function decide(action: "approve" | "reject"): Promise<void> {
    setError("");
    const payload: Record<string, unknown> = {};
    if (scheduleID) {
      payload.version = rootEl?.dataset.version ?? "";
    } else {
      const rev = Number(rootEl?.dataset.revision ?? "0");
      if (Number.isInteger(rev) && rev > 0) payload.revision = rev;
    }
    if (!scheduleID && action === "approve") {
      const secrets: Array<{ name: string; value: string }> = [];
      document.querySelectorAll<HTMLInputElement | HTMLTextAreaElement>("[data-secret-name]").forEach((input) => {
        const name = input.dataset.secretName ?? "";
        if (name && input.value !== "") {
          secrets.push({ name, value: input.value });
        }
      });
      clearSecrets();
      if (secrets.length > 0) payload.secrets = secrets;
      // The card warns, above this button, that the run's host has none of the account's logins.
      if (approveForm?.querySelector("[name=acceptNoLogins]")) payload.acceptNoLogins = true;
    } else {
      const reason = (document.getElementById("reject-reason") as HTMLInputElement | null)?.value.trim() ?? "";
      if (reason) payload.reason = reason;
    }
    setButtonsDisabled(true);
    try {
      const resp = await fetch(`${apiBase}/${action}`, {
        method: "POST",
        credentials: "omit",
        headers: {
          "Content-Type": "application/json",
          "X-Embed-Token": token,
        },
        body: JSON.stringify(payload),
      });
      if (scheduleID && (resp.status === 412 || resp.status === 409)) {
        // The schedule changed since this panel drew it: draw the new version, saying why.
        if (dirty !== "none") return keepRefused();
        postToParent({ type: "intelligence:embed-changed" });
        const u = new URL(window.location.href);
        u.searchParams.set("err", "schedule_changed");
        window.location.replace(u.toString());
        return;
      }
      if (!resp.ok) {
        const msg = await readErrorText(resp);
        if (!scheduleID && resp.status === 409) {
          if (dirty !== "none") return keepRefused();
          postToParent({ type: "intelligence:embed-changed" });
          const u = new URL(window.location.href);
          u.searchParams.set("err", "proposal_changed");
          window.location.replace(u.toString());
          return;
        }
        setError(msg);
        setButtonsDisabled(due());
        postToParent(failedMessage());
        return;
      }
      postToParent(decidedMessage(action));
      window.location.replace(window.location.href);
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
      setButtonsDisabled(due());
      postToParent(failedMessage());
    }
  }

  if (approveForm) {
    approveForm.addEventListener("submit", (ev) => {
      if (settling || submitting || due()) {
        ev.preventDefault();
        return;
      }
      if (opaqueOrigin || token.startsWith("b1.")) {
        guardNativeSubmit(ev);
        return;
      }
      ev.preventDefault();
      void decide("approve");
    });
  }

  if (rejectForm) {
    rejectForm.addEventListener("submit", (ev) => {
      for (const field of document.querySelectorAll<HTMLInputElement | HTMLTextAreaElement>("[data-secret-name]")) {
        if (field.value !== "") return stopSubmit(ev, "Clear the secret fields before declining. Only an approval sends them.", field);
      }
      const reason = document.getElementById("reject-reason") as HTMLInputElement | null;
      if (new TextEncoder().encode(reason?.value.trim() ?? "").length > MAX_REASON_BYTES) {
        return stopSubmit(ev, "Reason must be at most 2,000 bytes. Shorten it and try again.", reason);
      }
      if (settling || submitting || due()) {
        ev.preventDefault();
        return;
      }
      if (opaqueOrigin || token.startsWith("b1.")) {
        guardNativeSubmit(ev);
        return;
      }
      ev.preventDefault();
      void decide("reject");
    });
  }

  if (["approve", "reject", "undo", "keep-model", "approve-host", "keep-host", "delete"].includes(decided)) {
    postToParent(decidedMessage(decided));
  } else if (errEl?.textContent?.trim()) {
    postToParent(failedMessage());
  }
  postReady();
  reportHeight();
}

init();
