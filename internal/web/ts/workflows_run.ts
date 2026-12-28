// Workflow run detail page (/workflow-runs/{id}): the live chat of its agents (workflows_run/chat),
// live refresh of the sections around it, resume/retry/start/cancel, reply/additional input with
// attachments and dictation, temporary secrets, and a V2 run's Access panel (workflows_run/access).

import { mountAccess } from "./workflows_run/access";
import { mountRunChat, type RunChat } from "./workflows_run/chat";

const mainEl = document.querySelector<HTMLElement>("main[data-run-id]");
const run = mainEl?.dataset.runId ?? "";
const $ = <T extends Element = HTMLElement>(s: string): T | null => document.querySelector<T>(s);
const err = (m: string): void => {
  const e = $("#error");
  if (!e) return;
  e.hidden = !m;
  e.textContent = m || "";
};

let sending = false;
let refreshVersion = 0;
let replyAttachments: ReturnType<NonNullable<typeof globalThis.imageAttachments>> | null = null;
const drafts = new Map<string, string>();
// Until the setup file's change is read an approval is refused: nothing done here offers one.
const approvalWaits = (): boolean => $("#signoff-environment")?.dataset.state === "unread";

async function post(path: string, body: unknown): Promise<void> {
  const res = await fetch(path, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
  if (!res.ok) throw new Error(await res.text());
}

function bind(): void {
  const resumeBtn = $<HTMLButtonElement>("#resume");
  if (resumeBtn) {
    resumeBtn.onclick = async (event) => {
      const button = event.currentTarget as HTMLButtonElement;
      if (button.disabled) return;
      button.disabled = true;
      try {
        await post(`/api/workflow-runs/${run}/resume`, {});
        await refresh(true);
      } catch (e) {
        err(e instanceof Error ? e.message : String(e));
        button.disabled = false;
      }
    };
  }

  for (const [id, body] of [
    ["#retry", {}],
    ["#retry-without-environment", { withoutEnvironment: true }],
  ] as const) {
    const retryBtn = $<HTMLButtonElement>(id);
    if (!retryBtn) continue;
    retryBtn.onclick = async (event) => {
      const button = event.currentTarget as HTMLButtonElement;
      if (button.disabled) return;
      button.disabled = true;
      err("");
      try {
        const res = await fetch(`/api/workflow-runs/${run}/retry`, {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify(body),
        });
        if (!res.ok) throw new Error(await res.text());
        const data = (await res.json()) as { id: string };
        location.href = "/workflow-runs/" + data.id;
      } catch (e) {
        err(e instanceof Error ? e.message : String(e));
        button.disabled = false;
      }
    };
  }

  const startAnywayBtn = $<HTMLButtonElement>("#start-anyway");
  if (startAnywayBtn) {
    startAnywayBtn.onclick = async (ev) => {
      if (!confirm("Start this run anyway despite its blocked dependency?")) return;
      const btn = ev.currentTarget as HTMLButtonElement;
      btn.disabled = true;
      try {
        await post(`/api/workflow-runs/${run}/start-anyway`, {});
        void refresh(true);
      } catch (e) {
        err(e instanceof Error ? e.message : String(e));
        btn.disabled = false;
      }
    };
  }

  const startNowBtn = $<HTMLButtonElement>("#start-now");
  if (startNowBtn) {
    startNowBtn.onclick = async (ev) => {
      const btn = ev.currentTarget as HTMLButtonElement;
      btn.disabled = true;
      try {
        await post(`/api/workflow-runs/${run}/start`, {});
        void refresh(true);
      } catch (e) {
        err(e instanceof Error ? e.message : String(e));
        btn.disabled = false;
      }
    };
  }

  const cancelBtn = $<HTMLButtonElement>("#cancel");
  if (cancelBtn) {
    cancelBtn.onclick = async () => {
      if (!confirm("Cancel this run? Its orchestrator is stopped; the worktree stays.")) return;
      try {
        await post(`/api/workflow-runs/${run}/cancel`, {});
        void refresh(true);
      } catch (e) {
        err(e instanceof Error ? e.message : String(e));
      }
    };
  }

  document.querySelectorAll<HTMLButtonElement>("[data-withdraw-standing]").forEach((btn) => {
    btn.onclick = async () => {
      btn.disabled = true;
      try {
        await post(`/api/workflow-standing-inputs/${btn.dataset.withdrawStanding ?? ""}/withdraw`, {});
        void refresh(true);
      } catch (e) {
        err(e instanceof Error ? e.message : String(e));
        btn.disabled = false;
      }
    };
  });

  document.querySelectorAll<HTMLFormElement>("[data-close-live-check]").forEach((form) => {
    form.onsubmit = async (ev) => {
      ev.preventDefault();
      const value = (name: string) => form.querySelector<HTMLInputElement>(`[name=${name}]`)?.value.trim() ?? "";
      const btn = form.querySelector("button");
      if (btn) btn.disabled = true;
      try {
        await post(`/api/live-checks/${form.dataset.closeLiveCheck ?? ""}/close`, { result: value("result"), link: value("link") });
        void refresh(true);
      } catch (e) {
        err(e instanceof Error ? e.message : String(e));
        if (btn) btn.disabled = false;
      }
    };
  });

  document.querySelectorAll<HTMLButtonElement>("[data-delete-secret]").forEach((btn) => {
    btn.onclick = async () => {
      if (!confirm("Delete this secret? Agents on the run's host can no longer fetch it.")) return;
      btn.disabled = true;
      try {
        await post(`/api/workflow-runs/${run}/secrets/${btn.dataset.deleteSecret ?? ""}/delete`, {});
        await refresh(true);
      } catch (e) {
        err(e instanceof Error ? e.message : String(e));
        btn.disabled = false;
      }
    };
  });

  const reply = $<HTMLTextAreaElement>("#ask textarea:not([data-secret-id])");
  const send = $<HTMLButtonElement>("#send");
  const approveBtn = $<HTMLButtonElement>("#approve-signoff");

  // A prefill's Dismiss drops the suggestion, and its drafted reply unless the human edited it.
  const prefill = $("#ask-prefill");
  const dismissBtn = prefill?.querySelector<HTMLButtonElement>("[data-dismiss-prefill]");
  if (prefill && dismissBtn) {
    dismissBtn.onclick = async () => {
      dismissBtn.disabled = true;
      err("");
      try {
        await post(`/api/workflow-prefills/${encodeURIComponent(dismissBtn.dataset.dismissPrefill ?? "")}/dismiss`, {});
        if (reply && reply.value === (prefill.dataset.prefillText ?? "")) reply.value = "";
        prefill.remove();
        await refresh();
      } catch (e) {
        err(e instanceof Error ? e.message : String(e));
        dismissBtn.disabled = false;
      }
    };
  }
  if (!reply || !send) {
    replyAttachments = null;
    return;
  }

  if (globalThis.imageAttachments && !reply.dataset.attachments) {
    reply.dataset.attachments = "on";
    replyAttachments = globalThis.imageAttachments(reply, reply.closest("section") || reply.parentElement || undefined, {
      panel: $("#reply-attachments") ?? undefined,
    });
  }

  reply.onkeydown = (e) => {
    if (e.key === "Enter" && (e.metaKey || e.ctrlKey) && !e.isComposing) {
      e.preventDefault();
      send.click();
    }
  };

  const secretInputs = (): (HTMLInputElement | HTMLTextAreaElement)[] => [
    ...document.querySelectorAll<HTMLInputElement | HTMLTextAreaElement>("#ask [data-secret-id]"),
  ];
  const hideSecretsConfirm = (): void => {
    const box = $("#secrets-confirm");
    if (box) box.hidden = true;
  };
  const storeBtn = $<HTMLButtonElement>("#store-secrets");
  const storeApproveBtn = $<HTMLButtonElement>("#store-secrets-approve");

  const holdKind = $<HTMLSelectElement>("#hold-kind");
  const holdRun = $<HTMLInputElement>("#hold-run");
  if (holdKind && holdRun) {
    const showRun = (): void => {
      holdRun.hidden = holdKind.value === "";
    };
    holdKind.onchange = showRun;
    showRun(); // a reload may keep the choice
  }
  // signoffHold is the hold chosen beside Approve sign-off, "" for none, null when its run is missing.
  const signoffHold = (): string | null => {
    if (!holdKind?.value) return "";
    const id = /[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}|^[0-9a-f]{8}[0-9a-f-]*$/i.exec(holdRun?.value.trim() ?? "")?.[0];
    if (!id) return null;
    return holdKind.value === "watch" ? `land after run ${id}'s watch ends` : `land after run ${id} lands`;
  };

  const submitReply = async (approve: boolean, withoutSecrets = false): Promise<void> => {
    if (sending) return;
    const raw = reply.value.trim();
    const hasFiles = Boolean(replyAttachments?.hasFiles());
    if (!approve && !raw && !hasFiles) {
      reply.focus();
      return;
    }
    const action = send.dataset.runAction ?? "reply";
    const hold = approve ? signoffHold() : "";
    if (hold === null) {
      err("Name the run this one should land after: paste its id or link.");
      $("#hold-run")?.focus();
      return;
    }
    // A plain reply dismisses the secrets the ask is waiting for: never drop them unasked.
    if (action === "reply" && !withoutSecrets && holdForSecrets(approve)) return;
    hideSecretsConfirm();
    err("");
    const savedNote = $("#input-saved");
    if (savedNote) savedNote.hidden = true;
    sending = send.disabled = reply.readOnly = true;
    if (approveBtn) approveBtn.disabled = true;
    replyAttachments?.setDisabled(true);
    try {
      const text = replyAttachments ? await replyAttachments.prompt(raw) : raw;
      if (action === "follow-up") {
        const modelSel = $<HTMLSelectElement>("#follow-up-model");
        const val = modelSel?.value ?? "";
        const slash = val.indexOf("/");
        const body =
          slash > 0
            ? { text, provider: val.slice(0, slash), model: val.slice(slash + 1) }
            : { text };
        const res = await fetch(`/api/workflow-runs/${run}/follow-up`, {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify(body),
        });
        if (!res.ok) throw new Error(await res.text());
        const data = (await res.json()) as { id: string };
        location.href = "/workflow-runs/" + data.id;
        return;
      }
      const body = approve ? { text, approve: true, ...(hold ? { hold } : {}) } : { text };
      await post(`/api/workflow-runs/${run}/${action}`, body);
      reply.value = "";
      replyAttachments?.clear();
      if (action === "input" && savedNote) savedNote.hidden = false;
      await refresh(true);
    } catch (e) {
      err(e instanceof Error ? e.message : String(e));
    } finally {
      sending = send.disabled = reply.readOnly = false;
      if (approveBtn) approveBtn.disabled = approvalWaits();
      replyAttachments?.setDisabled(false);
    }
  };
  send.onclick = () => void submitReply(false);
  if (approveBtn) approveBtn.onclick = () => void submitReply(true);

  // holdForSecrets stops a plain reply while the ask has requested secrets Zach can store: with
  // some filled in, it says to store them or clear them; with all blank, it asks first, with
  // storing them as the primary action. It reports whether it stopped the reply.
  const holdForSecrets = (approve: boolean): boolean => {
    const inputs = secretInputs().filter((i) => !i.disabled);
    if (!inputs.length) return false;
    const storeLabel = storeBtn?.textContent?.trim() || "Store secrets";
    if (inputs.some((i) => i.value)) {
      hideSecretsConfirm();
      err(`Press "${storeLabel}" to store the secret values you entered, or clear them to send a plain reply.`);
      return true;
    }
    err("");
    const names = inputs.map((i) => i.dataset.secretName || i.labels?.[0]?.textContent?.trim() || "a secret");
    let box = $("#secrets-confirm");
    if (!box) {
      box = document.createElement("div");
      box.id = "secrets-confirm";
      box.className = "secrets-confirm";
      box.setAttribute("role", "alert");
      const msg = document.createElement("p");
      msg.className = "secrets-confirm-text";
      const store = document.createElement("button");
      store.type = "button";
      store.id = "secrets-confirm-store";
      store.className = "btn primary sm";
      const without = document.createElement("button");
      without.type = "button";
      without.id = "secrets-confirm-send";
      without.className = "btn sm";
      without.textContent = "Send without them";
      const actions = document.createElement("div");
      actions.className = "secrets-confirm-actions";
      actions.append(store, without);
      box.append(msg, actions);
      (reply.closest(".reply-host") ?? reply).before(box);
    }
    const msg = box.querySelector(".secrets-confirm-text");
    if (msg) {
      msg.textContent = `${inputs.length} requested secret(s) are still empty: ${names.join(", ")}. Send the reply without them?`;
    }
    const store = box.querySelector<HTMLButtonElement>("#secrets-confirm-store");
    const without = box.querySelector<HTMLButtonElement>("#secrets-confirm-send");
    if (store) {
      store.textContent = inputs.length === 1 ? "Store secret" : "Store secrets";
      store.onclick = () => {
        hideSecretsConfirm();
        inputs[0]?.scrollIntoView?.({ block: "center" });
        inputs[0]?.focus();
      };
    }
    if (without) without.onclick = () => void submitReply(approve, true);
    box.hidden = false;
    store?.focus();
    return true;
  };

  document.querySelectorAll<HTMLButtonElement>("[data-toggle-secret]").forEach((btn) => {
    btn.onclick = () => {
      const inp = document.getElementById(btn.dataset.toggleSecret ?? "");
      if (!inp) return;
      let show: boolean;
      if (inp instanceof HTMLTextAreaElement) {
        show = inp.classList.toggle("masked") === false;
      } else if (inp instanceof HTMLInputElement) {
        show = inp.type === "password";
        inp.type = show ? "text" : "password";
      } else {
        return;
      }
      btn.textContent = show ? "Hide" : "Show";
    };
  });

  const submitSecrets = async (approve: boolean): Promise<void> => {
    if (sending) return;
    const inputs = secretInputs();
    if (!inputs.length) return;
    hideSecretsConfirm();
    const secrets: { id: string; value: string }[] = [];
    for (const inp of inputs) {
      if (!inp.value) {
        err("Enter a value for every requested secret before storing.");
        inp.focus();
        return;
      }
      secrets.push({ id: inp.dataset.secretId ?? "", value: inp.value });
    }
    const raw = reply.value.trim();
    err("");
    const savedNote = $("#input-saved");
    if (savedNote) savedNote.hidden = true;
    sending = send.disabled = reply.readOnly = true;
    if (approveBtn) approveBtn.disabled = true;
    if (storeBtn) storeBtn.disabled = true;
    if (storeApproveBtn) storeApproveBtn.disabled = true;
    inputs.forEach((i) => {
      i.readOnly = true;
    });
    replyAttachments?.setDisabled(true);
    try {
      const text = raw && replyAttachments ? await replyAttachments.prompt(raw) : raw;
      const body = approve ? { secrets, text, approve: true } : { secrets, text };
      await post(`/api/workflow-runs/${run}/secrets`, body);
      inputs.forEach((i) => {
        i.value = "";
      });
      reply.value = "";
      replyAttachments?.clear();
      await refresh(true);
    } catch (e) {
      err(e instanceof Error ? e.message : String(e));
    } finally {
      sending = send.disabled = reply.readOnly = false;
      if (approveBtn) approveBtn.disabled = approvalWaits();
      if (storeBtn) storeBtn.disabled = false;
      if (storeApproveBtn) storeApproveBtn.disabled = approvalWaits();
      inputs.forEach((i) => {
        i.readOnly = false;
      });
      replyAttachments?.setDisabled(false);
    }
  };
  if (storeBtn) storeBtn.onclick = () => void submitSecrets(false);
  if (storeApproveBtn) storeApproveBtn.onclick = () => void submitSecrets(true);

  // dictation into the reply, once for each reply box (a refresh can bring a new one); a replaced
  // box's shortcuts stop acting once it leaves the page
  if (typeof window.dictation === "function" && !reply.dataset.dictating && reply.parentElement?.dataset.dictation) {
    reply.dataset.dictating = "on";
    window.dictation({
      text: reply,
      tokenPath: reply.parentElement.dataset.dictation,
      mic: document.getElementById("dictate"),
      row: send.parentElement,
      label: () => send.textContent ?? "",
      send: () => send.click(),
      active: () => reply.isConnected && !sending,
      onstart: () => err(""),
      warn: (msg: string) => err(msg),
    });
  }
}

// keepOpen opens and closes next's <details> as the reader left cur's, matched in order, so a
// refresh keeps the steps and history they unfolded.
function keepOpen(cur: Element, next: Element): void {
  const mine = cur.querySelectorAll("details");
  const theirs = next.querySelectorAll("details");
  if (mine.length !== theirs.length) return;
  mine.forEach((d, i) => {
    const n = theirs[i];
    if (n) n.open = d.open;
  });
}

// A question that stays on the page, with what is typed under it, still learns what the server has read of
// the setup file since: what it says of the file, and whether an approval waits for it.
function syncEnvironment(next: Document): void {
  const cur = $("#signoff-environment");
  const now = next.getElementById("signoff-environment");
  const buttons = ["approve-signoff", "store-secrets-approve"].map((id) => ({
    mine: document.getElementById(id) as HTMLButtonElement | null,
    theirs: next.getElementById(id) as HTMLButtonElement | null,
  }));
  if (cur?.outerHTML !== now?.outerHTML) {
    if (cur && now) cur.replaceWith(now);
    else if (now) $("#note")?.after(now);
    else cur?.remove();
  }
  if (sending) return; // the send in flight sets them when it ends
  for (const { mine, theirs } of buttons) {
    if (mine) mine.disabled = theirs ? theirs.disabled : approvalWaits();
  }
}

// Keep the page current and retain drafts when the run switches between input and reply.
async function refresh(all?: boolean): Promise<void> {
  if (sending && !all) return;
  const version = ++refreshVersion;
  try {
    const res = await fetch(location.href, { cache: "no-store" });
    if (!res.ok) return;
    const next = new DOMParser().parseFromString(await res.text(), "text/html");
    if (version !== refreshVersion || (sending && !all)) return;
    globalThis.localTime?.scan(next); // as the page shows it, so an unchanged section compares equal
    document.title = next.title;
    const reply = $<HTMLTextAreaElement>("#ask textarea:not([data-secret-id])");
    const nextReply = next.getElementById("ask")?.querySelector<HTMLTextAreaElement>("textarea:not([data-secret-id])");
    const listening = Boolean(reply && reply.classList.contains("listening"));
    const hasFiles = Boolean(replyAttachments?.hasFiles());
    const hasSecretInput = [
      ...document.querySelectorAll<HTMLInputElement | HTMLTextAreaElement>("#ask [data-secret-id]"),
    ].some((i) => i.value || document.activeElement === i);
    // A prefill's drafted reply, untouched, is the page's and not the human's: a newer one replaces it.
    const untouchedDraft = Boolean(
      reply && reply.value && reply.value === $("#ask-prefill")?.dataset.prefillText && document.activeElement !== reply,
    );
    const writing =
      hasSecretInput || Boolean(reply && ((reply.value && !untouchedDraft) || hasFiles || document.activeElement === reply));
    const sameAsk =
      Boolean(reply && nextReply && reply.id === nextReply.id) &&
      ($("#note")?.innerHTML ?? "") === (next.getElementById("note")?.innerHTML ?? "") &&
      ($("#ask-prefill")?.outerHTML ?? "") === (next.getElementById("ask-prefill")?.outerHTML ?? "") &&
      ($("#ask .card-head")?.innerHTML ?? "") === (next.querySelector("#ask .card-head")?.innerHTML ?? "");
    const keep =
      listening || (hasSecretInput && !all) || (sameAsk && !all) || (reply?.id === nextReply?.id && writing && !all);
    if (keep && sameAsk) syncEnvironment(next);
    // run-side holds steps and run-secrets; a page without it (or a test's) has them alone
    for (const id of ["live", "run-side", "steps", "run-secrets"].concat(keep ? [] : ["ask"])) {
      const n = next.getElementById(id);
      const cur = document.getElementById(id);
      if (n && cur) keepOpen(cur, n);
      if (n && cur && n.innerHTML !== cur.innerHTML) {
        if (id === "ask") {
          if (reply) drafts.set(reply.id, untouchedDraft ? "" : reply.value);
          // A draft the human wrote wins; otherwise keep what the page drafted (a prefill's reply).
          if (nextReply) nextReply.value = drafts.get(nextReply.id) || nextReply.value;
          replyAttachments?.clear();
          replyAttachments = null;
        }
        cur.replaceWith(n);
      }
    }
    bind();
  } catch {
    // ignore transient refresh failures
  }
}

bind();

// A V2 run's Access panel keeps its own state (it is outside the sections refresh swaps) and reads
// again when the run changes, as well as on its Refresh and after each change it makes.
const accessSection = $("#run-access");
const access = accessSection ? mountAccess(accessSection) : null;
let accessSoon: ReturnType<typeof setTimeout> | undefined;

// The chat follows the run's stream; a change to the run (its state, or a move) refreshes the
// sections around it at once. Without the stream (it is reconnecting) the page refreshes every 4
// seconds; with it, every 20, for the times that age.
let chat: RunChat | null = null;
let soon: ReturnType<typeof setTimeout> | undefined;
const chatSection = $("#chat");
if (chatSection && run && typeof EventSource !== "undefined") {
  chat = mountRunChat(chatSection, {
    run,
    onRunChange: () => {
      clearTimeout(soon);
      soon = setTimeout(() => void refresh(), 250);
      if (access) {
        clearTimeout(accessSoon);
        accessSoon = setTimeout(() => void access.reload(), 1000);
      }
    },
    formatTime: globalThis.localTime ? (d: Date) => globalThis.localTime?.format("time", d) ?? "" : undefined,
  });
}
let ticks = 0;
setInterval(() => {
  ticks++;
  if (chat?.stream?.readyState === 1 && ticks % 5 !== 0) return;
  void refresh();
}, 4000);
