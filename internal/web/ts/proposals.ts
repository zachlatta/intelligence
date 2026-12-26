// Workflow proposal review page: discussion thread refresh, dictation, launch secrets, and review actions.

import { setLinkedText } from "./lib/linktext";

const mainEl = document.querySelector<HTMLElement>("main[data-proposal-id]");
const proposalID = mainEl?.dataset.proposalId ?? "";
const proposalRevision = Number(mainEl?.dataset.proposalRevision ?? "0");

// Use the run page's server-rendered refresh pattern. Replace only the thread,
// leaving the form, its focus and the question being written alone.
let refreshingThread = false;
let threadTimer: ReturnType<typeof setTimeout> | null = null;
let threadRevision = 0;

function hasPendingAnswers(): boolean {
  return document.getElementById("proposal-thread")?.dataset.pending === "true";
}

function refreshAfterWrite(): Promise<void> {
  // Preserve pending state if the post finishes in a hidden tab or while an
  // older refresh is still in flight. That older response must not stop polling.
  threadRevision++;
  const thread = document.getElementById("proposal-thread");
  if (thread) thread.dataset.pending = "true";
  return refreshThread();
}

function scheduleThreadRefresh(): void {
  if (threadTimer !== null) clearTimeout(threadTimer);
  threadTimer = null;
  if (!document.hidden && hasPendingAnswers()) {
    threadTimer = setTimeout(refreshThread, 4000);
  }
}

async function refreshThread(): Promise<void> {
  if (refreshingThread || document.hidden) return;
  if (threadTimer !== null) clearTimeout(threadTimer);
  threadTimer = null;
  refreshingThread = true;
  const revision = threadRevision;
  try {
    const res = await fetch(location.href, { cache: "no-store" });
    if (!res.ok || res.redirected) throw new Error("Replies could not update. Retrying automatically.");
    const next = new DOMParser().parseFromString(await res.text(), "text/html").getElementById("proposal-thread");
    if (!next) throw new Error("Replies could not update. Retrying automatically.");
    if (revision !== threadRevision) return;
    globalThis.localTime?.scan(next); // as the page shows it, so an unchanged thread compares equal
    const current = document.getElementById("proposal-thread");
    if (current && (current.innerHTML !== next.innerHTML || current.dataset.pending !== next.dataset.pending)) {
      current.replaceWith(next);
    }
    const commentErr = document.getElementById("comment-error");
    if (!hasPendingAnswers() && commentErr) commentErr.textContent = "";
    const updateEl = document.getElementById("thread-update");
    if (updateEl) updateEl.textContent = "";
  } catch {
    const updateEl = document.getElementById("thread-update");
    if (updateEl) updateEl.textContent = "Replies could not update. Retrying automatically.";
  } finally {
    refreshingThread = false;
    scheduleThreadRefresh();
  }
}

scheduleThreadRefresh();
document.addEventListener("visibilitychange", () => {
  if (document.hidden) {
    if (threadTimer !== null) clearTimeout(threadTimer);
    threadTimer = null;
  } else if (hasPendingAnswers()) {
    void refreshThread();
  }
});

const commentForm = document.getElementById("proposal-comment") as HTMLFormElement | null;
if (commentForm) {
  commentForm.onsubmit = async (event) => {
    event.preventDefault();
    const form = event.currentTarget as HTMLFormElement;
    const button = form.querySelector<HTMLButtonElement>("button");
    const text = form.querySelector<HTMLTextAreaElement>("textarea");
    const mic = document.getElementById("dictate") as HTMLButtonElement | null;
    if (!button || !text) return;
    button.disabled = true;
    if (mic) mic.disabled = true;
    text.readOnly = true;
    const errEl = document.getElementById("comment-error");
    if (errEl) errEl.textContent = "";
    try {
      const res = await fetch("/api/workflow-proposals/" + proposalID + "/comments", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ text: text.value }),
      });
      if (!res.ok) throw new Error(await res.text());
      text.value = "";
      await refreshAfterWrite();
    } catch (e) {
      if (errEl) errEl.textContent = e instanceof Error ? e.message : String(e);
    } finally {
      button.disabled = false;
      if (mic) mic.disabled = false;
      text.readOnly = false;
    }
  };

  if (typeof window.dictation === "function" && commentForm.dataset.dictation) {
    const submit = commentForm.querySelector<HTMLButtonElement>("button[type=submit]");
    const error = document.getElementById("comment-error");
    window.dictation({
      text: document.getElementById("comment-text"),
      tokenPath: commentForm.dataset.dictation,
      mic: document.getElementById("dictate"),
      row: commentForm.querySelector(".form-actions"),
      label: () => submit?.textContent ?? "",
      send: () => commentForm.requestSubmit(),
      onstart: () => {
        if (error) error.textContent = "";
      },
      active: () => !submit?.disabled,
      warn: (msg: string) => {
        if (error) error.textContent = msg;
      },
    });
  }
}

document.getElementById("discussion")?.addEventListener("click", async (event) => {
  const target = event.target;
  if (!(target instanceof Element)) return;
  const button = target.closest<HTMLButtonElement>("[data-retry-answer]");
  if (!button) return;
  button.disabled = true;
  const errEl = document.getElementById("comment-error");
  if (errEl) errEl.textContent = "";
  try {
    const res = await fetch(
      "/api/workflow-proposals/" + proposalID + "/questions/" + (button.dataset.retryAnswer ?? "") + "/retry",
      {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: "{}",
      },
    );
    if (!res.ok) throw new Error(await res.text());
    await refreshAfterWrite();
  } catch (e) {
    if (errEl) errEl.textContent = e instanceof Error ? e.message : String(e);
    button.disabled = false;
  }
});

// Launch secrets and approve/reject/reopen/undo actions.
(() => {
  const box = document.getElementById("launch-secrets-box");
  const approveBtn = document.querySelector<HTMLButtonElement>('[data-action="approve"]');
  const adhocWrap = document.getElementById("adhoc-secrets");
  const addBtn = document.getElementById("add-launch-secret") as HTMLButtonElement | null;
  const baseApproveLabel = approveBtn ? approveBtn.textContent ?? "" : "";
  let adhocSeq = 0;

  function toggleMask(input: HTMLElement | null, btn: HTMLElement): void {
    if (!input) return;
    if (input instanceof HTMLTextAreaElement) {
      const masked = input.classList.toggle("masked");
      btn.textContent = masked ? "Show" : "Hide";
    } else if (input instanceof HTMLInputElement) {
      const hidden = input.type === "password";
      input.type = hidden ? "text" : "password";
      btn.textContent = hidden ? "Hide" : "Show";
    }
  }

  function updateApproveLabel(): void {
    if (!box || !approveBtn) return;
    let count = 0;
    box.querySelectorAll<HTMLInputElement | HTMLTextAreaElement>("[data-launch-secret-name]").forEach((el) => {
      if (el.value !== "") count++;
    });
    box.querySelectorAll("[data-adhoc-row]").forEach((row) => {
      const val = row.querySelector<HTMLInputElement | HTMLTextAreaElement>("[data-adhoc-value]");
      if (val && val.value !== "") count++;
    });
    approveBtn.textContent =
      count > 0 ? `${baseApproveLabel} (${count} ${count === 1 ? "secret" : "secrets"})` : baseApproveLabel;
  }

  function makeValueInput(id: string, multiline: boolean): HTMLInputElement | HTMLTextAreaElement {
    if (multiline) {
      const el = document.createElement("textarea");
      el.id = id;
      el.dataset.adhocValue = "true";
      el.setAttribute("autocorrect", "off");
      el.setAttribute("autocapitalize", "off");
      el.spellcheck = false;
      el.className = "secret-multiline masked";
      el.rows = 3;
      el.autocomplete = "off";
      el.placeholder = "Secret value (several lines allowed)";
      return el;
    }
    const el = document.createElement("input");
    el.id = id;
    el.dataset.adhocValue = "true";
    el.setAttribute("autocorrect", "off");
    el.setAttribute("autocapitalize", "off");
    el.spellcheck = false;
    el.type = "password";
    el.autocomplete = "new-password";
    el.placeholder = "Secret value";
    return el;
  }

  function addAdhocRow(): void {
    if (!adhocWrap) return;
    const id = "adhoc-secret-val-" + ++adhocSeq;
    const row = document.createElement("div");
    row.className = "adhoc-secret-row";
    row.dataset.adhocRow = "true";
    const head = document.createElement("div");
    head.className = "adhoc-secret-head";
    const nameInput = document.createElement("input");
    nameInput.type = "text";
    nameInput.dataset.adhocName = "true";
    nameInput.placeholder = "Secret name (e.g. Stripe API key)";
    nameInput.autocomplete = "off";
    const mlLabel = document.createElement("label");
    mlLabel.className = "adhoc-secret-ml";
    const mlCheck = document.createElement("input");
    mlCheck.type = "checkbox";
    mlCheck.dataset.adhocMultiline = "true";
    mlLabel.append(mlCheck, " Multiline");
    const rmBtn = document.createElement("button");
    rmBtn.type = "button";
    rmBtn.className = "btn sm ghost";
    rmBtn.textContent = "Remove";
    rmBtn.onclick = () => {
      const val = row.querySelector<HTMLInputElement | HTMLTextAreaElement>("[data-adhoc-value]");
      if (val) val.value = "";
      row.remove();
      updateApproveLabel();
    };
    head.append(nameInput, mlLabel, rmBtn);

    const valRow = document.createElement("div");
    valRow.className = "secret-input-row";
    const valInput = makeValueInput(id, false);
    const toggleBtn = document.createElement("button");
    toggleBtn.type = "button";
    toggleBtn.className = "btn sm ghost";
    toggleBtn.textContent = "Show";
    toggleBtn.onclick = () => toggleMask(row.querySelector<HTMLElement>("[data-adhoc-value]"), toggleBtn);
    mlCheck.onchange = () => {
      const prev = row.querySelector<HTMLInputElement | HTMLTextAreaElement>("[data-adhoc-value]");
      const cur = prev ? prev.value : "";
      const next = makeValueInput(id, mlCheck.checked);
      next.value = cur;
      if (prev) prev.replaceWith(next);
      toggleBtn.textContent = "Show";
    };
    valRow.append(valInput, toggleBtn);
    row.append(head, valRow);
    adhocWrap.append(row);
    nameInput.focus();
  }

  if (box) {
    box.addEventListener("click", (ev) => {
      const target = ev.target;
      if (!(target instanceof Element)) return;
      const btn = target.closest<HTMLElement>("[data-toggle-secret]");
      if (!btn) return;
      toggleMask(document.getElementById(btn.dataset.toggleSecret ?? ""), btn);
    });
    box.addEventListener("input", updateApproveLabel);
    if (addBtn) addBtn.onclick = addAdhocRow;
  }

  interface LaunchSecret {
    name: string;
    value: string;
    multiline: boolean;
  }

  function collectLaunchSecrets(): LaunchSecret[] {
    if (!box) return [];
    const out: LaunchSecret[] = [];
    box.querySelectorAll<HTMLInputElement | HTMLTextAreaElement>("[data-launch-secret-name]").forEach((el) => {
      if (el.value !== "") {
        out.push({
          name: el.dataset.launchSecretName ?? "",
          value: el.value,
          multiline: el.dataset.launchSecretMultiline === "true",
        });
      }
    });
    box.querySelectorAll("[data-adhoc-row]").forEach((row) => {
      const nameEl = row.querySelector<HTMLInputElement>("[data-adhoc-name]");
      const valEl = row.querySelector<HTMLInputElement | HTMLTextAreaElement>("[data-adhoc-value]");
      const mlEl = row.querySelector<HTMLInputElement>("[data-adhoc-multiline]");
      const name = (nameEl?.value || "").trim();
      const val = valEl?.value || "";
      if (!name && !val) return;
      if (!name || !val) throw new Error("Each added secret needs both a name and a value (or remove the row).");
      out.push({ name, value: val, multiline: !!mlEl?.checked });
    });
    return out;
  }

  function clearLaunchSecrets(): void {
    if (!box) return;
    box.querySelectorAll<HTMLInputElement | HTMLTextAreaElement>("[data-launch-secret-name], [data-adhoc-value]").forEach((el) => {
      el.value = "";
    });
    updateApproveLabel();
  }

  document.querySelectorAll<HTMLButtonElement>("[data-action]").forEach((button) => {
    button.onclick = async () => {
      const action = button.dataset.action ?? "";
      const errEl = document.querySelector("#error");
      if (errEl) errEl.textContent = "";
      let payload: Record<string, unknown> = {};
      if (action === "approve" && Number.isInteger(proposalRevision) && proposalRevision > 0) {
        payload.revision = proposalRevision;
      }
      // The page warns, above this button, that the run's host has none of the account's logins.
      if (button.dataset.acceptNoLogins !== undefined) payload.acceptNoLogins = true;
      if (action === "approve" && box) {
        try {
          const secrets = collectLaunchSecrets();
          if (secrets.length > 0) payload.secrets = secrets;
        } catch (e) {
          if (errEl) errEl.textContent = e instanceof Error ? e.message : String(e);
          return;
        }
      }
      document.querySelectorAll<HTMLButtonElement>("[data-action]").forEach((b) => {
        b.disabled = true;
      });
      try {
        const res = await fetch("/api/workflow-proposals/" + proposalID + "/" + action, {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify(payload),
        });
        if (!res.ok) throw new Error(await res.text());
        clearLaunchSecrets();
        location.reload();
      } catch (e) {
        if (errEl) setLinkedText(errEl, e instanceof Error ? e.message : String(e));
        document.querySelectorAll<HTMLButtonElement>("[data-action]").forEach((b) => {
          b.disabled = false;
        });
      }
    };
  });
})();

// A prefill (an MCP client's suggestion): Apply edits writes the edited fields to the
// pending run proposal, Dismiss drops it. Neither approves anything.
async function errorText(res: Response): Promise<string> {
  const body = await res.text();
  try {
    const parsed = JSON.parse(body) as { error?: string };
    if (parsed && typeof parsed.error === "string") return parsed.error;
  } catch {
    // plain text
  }
  return body.trim();
}

(() => {
  const box = document.getElementById("prefill");
  if (!box) return;
  const errEl = document.getElementById("prefill-error");
  const field = (id: string): string =>
    document.querySelector<HTMLInputElement | HTMLTextAreaElement>("#" + id)?.value ?? "";
  const buttons = (): HTMLButtonElement[] => [
    ...box.querySelectorAll<HTMLButtonElement>("[data-prefill-apply], [data-dismiss-prefill]"),
  ];
  const send = async (path: string, body: unknown): Promise<void> => {
    if (errEl) errEl.textContent = "";
    buttons().forEach((b) => {
      b.disabled = true;
    });
    try {
      const res = await fetch(path, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(body),
      });
      if (!res.ok) throw new Error(await errorText(res));
      location.reload();
    } catch (e) {
      if (errEl) errEl.textContent = e instanceof Error ? e.message : String(e);
      buttons().forEach((b) => {
        b.disabled = false;
      });
    }
  };
  box.querySelector<HTMLButtonElement>("[data-prefill-apply]")?.addEventListener("click", () => {
    void send("/api/workflow-proposals/" + proposalID + "/edit", {
      summary: field("prefill-summary"),
      input: field("prefill-input"),
      repo: field("prefill-repo"),
      host: field("prefill-host"),
    });
  });
  const dismiss = box.querySelector<HTMLButtonElement>("[data-dismiss-prefill]");
  dismiss?.addEventListener("click", () => {
    void send("/api/workflow-prefills/" + encodeURIComponent(dismiss.dataset.dismissPrefill ?? "") + "/dismiss", {});
  });
})();

// Grouped bot_update approval/rejection with per-bot checkboxes, per-bot outcomes, and per-bot Undo.
(() => {
  const card = document.getElementById("bot-group-card");
  if (!card) return;
  const approveBtn = document.getElementById("group-approve-btn") as HTMLButtonElement | null;
  const rejectBtn = document.getElementById("group-reject-btn") as HTMLButtonElement | null;
  const countEl = document.getElementById("group-selected-count");
  const errEl = document.getElementById("error");

  const memberRows = (): HTMLElement[] => [...card.querySelectorAll<HTMLElement>("[data-group-member]")];
  const selectedMembers = (): Array<{ id: string; revision: number; row: HTMLElement }> => {
    const out: Array<{ id: string; revision: number; row: HTMLElement }> = [];
    for (const row of memberRows()) {
      const id = row.dataset.groupMember ?? "";
      const cb = row.querySelector<HTMLInputElement>("[data-member-check]");
      if (id && cb && !cb.disabled && cb.checked) {
        out.push({ id, revision: Number(row.dataset.memberRevision ?? "0"), row });
      }
    }
    return out;
  };

  const syncCounts = (): void => {
    const sel = selectedMembers();
    if (countEl) countEl.textContent = String(sel.length);
    if (approveBtn) {
      approveBtn.textContent = sel.length > 0 ? `Approve (${sel.length})` : "Approve";
      approveBtn.disabled = sel.length === 0;
    }
    if (rejectBtn) rejectBtn.disabled = sel.length === 0;
  };

  card.addEventListener("change", (ev) => {
    if (ev.target instanceof HTMLInputElement && ev.target.dataset.memberCheck !== undefined) {
      syncCounts();
    }
  });

  const renderOutcome = (row: HTMLElement, id: string, status: string, message?: string): void => {
    const slot = row.querySelector<HTMLElement>(`[data-member-outcome="${id}"]`);
    const cb = row.querySelector<HTMLInputElement>("[data-member-check]");
    if (!slot) return;
    slot.replaceChildren();
    slot.className = "group-member-outcome";
    if (status === "approved") {
      if (cb) cb.disabled = true;
      slot.classList.add("ok");
      slot.append(document.createTextNode("Applied"));
      const undoBtn = document.createElement("button");
      undoBtn.type = "button";
      undoBtn.className = "btn sm";
      undoBtn.textContent = "Undo";
      undoBtn.dataset.memberUndo = id;
      undoBtn.onclick = async () => {
        undoBtn.disabled = true;
        if (errEl) errEl.textContent = "";
        try {
          const res = await fetch("/api/workflow-proposals/" + encodeURIComponent(id) + "/undo", {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: "{}",
          });
          if (!res.ok) throw new Error(await errorText(res));
          slot.replaceChildren(document.createTextNode("Undone"));
          slot.className = "group-member-outcome left-out";
        } catch (e) {
          if (errEl) errEl.textContent = e instanceof Error ? e.message : String(e);
          undoBtn.disabled = false;
        }
      };
      slot.append(undoBtn);
    } else if (status === "rejected") {
      if (cb) cb.disabled = true;
      slot.classList.add("left-out");
      slot.textContent = "Not now";
    } else if (status === "left_out") {
      slot.classList.add("left-out");
      slot.textContent = "Left open";
    } else {
      slot.classList.add("bad");
      slot.textContent = message ? `Failed: ${message}` : `Failed (${status})`;
    }
  };

  const runBatch = async (action: "approve" | "reject"): Promise<void> => {
    const sel = selectedMembers();
    if (sel.length === 0) return;
    if (errEl) errEl.textContent = "";
    if (approveBtn) approveBtn.disabled = true;
    if (rejectBtn) rejectBtn.disabled = true;
    const ids = sel.map((m) => m.id);
    const revisions: Record<string, number> = {};
    for (const m of sel) {
      if (m.revision > 0) revisions[m.id] = m.revision;
    }
    const selSet = new Set(ids);
    const url = action === "approve" ? "/api/workflow-proposals/approve-batch" : "/api/workflow-proposals/reject-batch";
    const body = action === "approve" ? { ids, revisions } : { ids, revisions, reason: "Not now" };
    try {
      const res = await fetch(url, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(body),
      });
      if (!res.ok) throw new Error(await errorText(res));
      const data = (await res.json()) as { results?: Array<{ id: string; status: string; message?: string }> };
      const byId = new Map((data.results ?? []).map((r) => [r.id, r]));
      for (const row of memberRows()) {
        const id = row.dataset.groupMember ?? "";
        const r = byId.get(id);
        if (r) {
          renderOutcome(row, id, r.status, r.message);
        } else if (!selSet.has(id)) {
          const cb = row.querySelector<HTMLInputElement>("[data-member-check]");
          if (cb && !cb.disabled) renderOutcome(row, id, "left_out");
        }
      }
    } catch (e) {
      if (errEl) errEl.textContent = e instanceof Error ? e.message : String(e);
    } finally {
      syncCounts();
    }
  };

  approveBtn?.addEventListener("click", () => void runBatch("approve"));
  rejectBtn?.addEventListener("click", () => void runBatch("reject"));
  syncCounts();
})();

// A message proposed for Channels (channel_post): Save edits makes a new revision of it, to be reviewed again.
(() => {
  const form = document.getElementById("edit-post-form") as HTMLFormElement | null;
  if (!form) return;
  const errEl = document.getElementById("edit-post-error");
  const field = (id: string): string =>
    form.querySelector<HTMLInputElement | HTMLTextAreaElement>("#" + id)?.value ?? "";
  const approve = document.querySelector<HTMLButtonElement>('[data-action="approve"]');
  // what is approved is the saved message, never an edit that is not saved
  const syncApprove = (): void => {
    const changed = [...form.querySelectorAll<HTMLInputElement | HTMLTextAreaElement>("input, textarea")].some((f) => f.value !== f.defaultValue);
    if (!approve) return;
    approve.disabled = changed;
    approve.title = changed ? "Save your edits first" : "";
  };
  form.addEventListener("input", syncApprove);
  syncApprove(); // a reload can bring back a draft
  form.addEventListener("submit", async (event) => {
    event.preventDefault();
    const button = form.querySelector<HTMLButtonElement>("button[type=submit]");
    if (errEl) errEl.textContent = "";
    if (button) button.disabled = true;
    try {
      const res = await fetch("/api/workflow-proposals/" + proposalID + "/edit", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ post: { text: field("post-text"), topic: field("post-topic"), channel: field("post-channel") } }),
      });
      if (!res.ok) throw new Error(await errorText(res));
      form.querySelectorAll<HTMLInputElement | HTMLTextAreaElement>("input, textarea").forEach((f) => {
        f.defaultValue = f.value;
      });
      location.reload();
    } catch (e) {
      if (errEl) errEl.textContent = e instanceof Error ? e.message : String(e);
      if (button) button.disabled = false;
    }
  });
})();
