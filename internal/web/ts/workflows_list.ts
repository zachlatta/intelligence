// Workflows list page (/workflows): task composer, workflow creation/deletion/default,
// run resume controls, dictation, the Needs you bulk reply panel, and live runs table refresh.

import { bulkReplyOpen, wireBulkReply } from "./lib/bulkreply";
import { setLinkedText } from "./lib/linktext";

interface WorkflowsListData {
  starting: Record<string, unknown>;
  hosts: string[];
}

const dataEl = document.getElementById("workflows-list-data");
const listData: WorkflowsListData = (JSON.parse(dataEl?.textContent || "null") as WorkflowsListData | null) || {
  starting: {},
  hosts: [],
};
const starting = listData.starting || {};
const hosts = listData.hosts || []; // the account's, online first: a new workflow runs on the first

const err = (m: string): void => {
  const e = document.getElementById("error");
  if (!e) return;
  e.hidden = false;
  e.textContent = m;
};

async function api<T = unknown>(method: string, path: string, body?: unknown): Promise<T | null> {
  const res = await fetch(
    path,
    body === undefined
      ? { method }
      : { method, headers: { "Content-Type": "application/json" }, body: JSON.stringify(body) },
  );
  if (!res.ok) throw new Error(await res.text());
  return res.status === 204 ? null : ((await res.json()) as T);
}

wireBulkReply();

// Standing input controls (approve / withdraw / create)
document.addEventListener("click", async (event) => {
  const target = event.target;
  if (!(target instanceof Element)) return;
  const approveBtn = target.closest<HTMLButtonElement>("[data-approve-standing]");
  if (approveBtn && !approveBtn.disabled) {
    approveBtn.disabled = true;
    try {
      await api("POST", "/api/workflow-standing-inputs/" + (approveBtn.dataset.approveStanding ?? "") + "/approve", {});
      location.reload();
    } catch (e) {
      err(e instanceof Error ? e.message : String(e));
      approveBtn.disabled = false;
    }
    return;
  }
  const withdrawBtn = target.closest<HTMLButtonElement>("[data-withdraw-standing]");
  if (withdrawBtn && !withdrawBtn.disabled) {
    withdrawBtn.disabled = true;
    try {
      await api("POST", "/api/workflow-standing-inputs/" + (withdrawBtn.dataset.withdrawStanding ?? "") + "/withdraw", {});
      location.reload();
    } catch (e) {
      err(e instanceof Error ? e.message : String(e));
      withdrawBtn.disabled = false;
    }
    return;
  }
  // Needs you: a run that owed an answer and ended without one. Retry starts it again; Dismiss
  // records, with the reason typed beside it, that no answer is needed.
  const retryBtn = target.closest<HTMLButtonElement>("[data-retry-run]");
  if (retryBtn && !retryBtn.disabled) {
    retryBtn.disabled = true;
    try {
      await api("POST", "/api/workflow-runs/" + (retryBtn.dataset.retryRun ?? "") + "/retry", {});
      location.reload();
    } catch (e) {
      err(e instanceof Error ? e.message : String(e));
      retryBtn.disabled = false;
    }
    return;
  }
  const dismissBtn = target.closest<HTMLButtonElement>("[data-dismiss-unanswered]");
  if (dismissBtn && !dismissBtn.disabled) {
    const reasonEl = dismissBtn.closest("[data-unanswered-run]")?.querySelector<HTMLInputElement>("[data-dismiss-reason]");
    const reason = reasonEl?.value.trim() ?? "";
    if (!reason) {
      err("Say why no answer is needed, then Dismiss.");
      reasonEl?.focus();
      return;
    }
    dismissBtn.disabled = true;
    try {
      await api("POST", "/api/workflow-runs/" + (dismissBtn.dataset.dismissUnanswered ?? "") + "/answer-dismissal", { reason });
      location.reload();
    } catch (e) {
      err(e instanceof Error ? e.message : String(e));
      dismissBtn.disabled = false;
    }
    return;
  }
  const button = target.closest<HTMLButtonElement>("[data-resume-run]");
  if (!button || button.disabled) return;
  button.disabled = true;
  try {
    await api("POST", "/api/workflow-runs/" + (button.dataset.resumeRun ?? "") + "/resume", {});
    location.reload();
  } catch (e) {
    err(e instanceof Error ? e.message : String(e));
    button.disabled = false;
  }
});

document.querySelectorAll<HTMLButtonElement>("[data-default-workflow]").forEach((button) => {
  button.addEventListener("click", async () => {
    button.disabled = true;
    try {
      await api("PUT", "/api/workflows/" + (button.dataset.defaultWorkflow ?? "") + "/default", {
        default: button.dataset.default === "true",
      });
      location.reload();
    } catch (e) {
      err(e instanceof Error ? e.message : String(e));
      button.disabled = false;
    }
  });
});

document.querySelectorAll<HTMLButtonElement>("[data-delete-workflow]").forEach((button) => {
  button.addEventListener("click", async () => {
    if (
      !confirm(
        "Delete the workflow “" + (button.dataset.name ?? "") + "”? Its past runs stay readable; it cannot be run again.",
      )
    ) {
      return;
    }
    button.disabled = true;
    try {
      await api("DELETE", "/api/workflows/" + (button.dataset.deleteWorkflow ?? ""));
      location.reload();
    } catch (e) {
      err(e instanceof Error ? e.message : String(e));
      button.disabled = false;
    }
  });
});

async function addWorkflow(name: string, description: string): Promise<void> {
  if (!hosts.length) {
    err("Add a host first (Account): a workflow runs on one.");
    return;
  }
  try {
    const w = await api<{ id: string }>("POST", "/api/workflows", {
      name,
      description,
      definition: { ...starting, host: hosts[0] },
    });
    if (w) location.href = "/workflows/" + w.id;
  } catch (e) {
    err(e instanceof Error ? e.message : String(e));
  }
}

document.getElementById("add-starting")?.addEventListener("click", () => {
  void addWorkflow(
    "Task from Intelligence",
    "Find the project, do the work, three gates, ask Zach only for broader changes, then land.",
  );
});
document.getElementById("new-workflow")?.addEventListener("click", () => {
  void addWorkflow("New workflow", "");
});

// Task composer submission: hold the draft steady through uploads and the API call.
const taskText = document.getElementById("task") as HTMLTextAreaElement | null;
const taskSubmit = document.getElementById("submit-task") as HTMLButtonElement | null;
const taskBox = document.getElementById("task-dictation");
const taskWorkflow = document.getElementById("task-workflow") as HTMLSelectElement | null;
const taskHost = document.getElementById("task-host") as HTMLSelectElement | null;

// the default host option names the chosen workflow's host
const taskHostDefault = (): void => {
  const host = taskWorkflow?.selectedOptions?.[0]?.dataset.host;
  const first = taskHost?.options?.[0];
  if (first) first.textContent = `Workflow’s host${host ? ` (${host})` : ""}, or another when it is full`;
};
taskWorkflow?.addEventListener("change", taskHostDefault);
taskHostDefault();

const taskError = document.getElementById("task-error");
const taskStatus = document.getElementById("task-status");
const taskImages =
  taskText && globalThis.imageAttachments
    ? globalThis.imageAttachments(taskText, taskBox ?? undefined, {
        panel: document.getElementById("task-attachments") ?? undefined,
        action: document.getElementById("task-attach-action"),
      })
    : null;

const taskSecretsList = document.getElementById("task-secrets-list");
const addTaskSecretBtn = document.getElementById("add-task-secret") as HTMLButtonElement | null;
let taskSecretSeq = 0;

function makeSecretValueEl(id: string, multiline: boolean): HTMLInputElement | HTMLTextAreaElement {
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

function addSecretRow(container: HTMLElement | null): void {
  if (!container) return;
  const id = "launch-secret-" + ++taskSecretSeq;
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
    const v = row.querySelector<HTMLInputElement | HTMLTextAreaElement>("[data-adhoc-value]");
    if (v) v.value = "";
    row.remove();
  };
  head.append(nameInput, mlLabel, rmBtn);
  const valRow = document.createElement("div");
  valRow.className = "secret-input-row";
  const valInput = makeSecretValueEl(id, false);
  const toggleBtn = document.createElement("button");
  toggleBtn.type = "button";
  toggleBtn.className = "btn sm ghost";
  toggleBtn.textContent = "Show";
  toggleBtn.onclick = () => {
    const cur = row.querySelector<HTMLInputElement | HTMLTextAreaElement>("[data-adhoc-value]");
    if (!cur) return;
    if (cur instanceof HTMLTextAreaElement) {
      toggleBtn.textContent = cur.classList.toggle("masked") ? "Show" : "Hide";
    } else {
      const show = cur.type === "password";
      cur.type = show ? "text" : "password";
      toggleBtn.textContent = show ? "Hide" : "Show";
    }
  };
  mlCheck.onchange = () => {
    const prev = row.querySelector<HTMLInputElement | HTMLTextAreaElement>("[data-adhoc-value]");
    const curVal = prev ? prev.value : "";
    const next = makeSecretValueEl(id, mlCheck.checked);
    next.value = curVal;
    if (prev) prev.replaceWith(next);
    toggleBtn.textContent = "Show";
  };
  valRow.append(valInput, toggleBtn);
  row.append(head, valRow);
  container.append(row);
  nameInput.focus();
}

interface LaunchSecret {
  name: string;
  value: string;
  multiline: boolean;
}

function collectSecretRows(container: HTMLElement | null): LaunchSecret[] {
  if (!container) return [];
  const out: LaunchSecret[] = [];
  container.querySelectorAll("[data-adhoc-row]").forEach((row) => {
    const name = (row.querySelector<HTMLInputElement>("[data-adhoc-name]")?.value || "").trim();
    const val = row.querySelector<HTMLInputElement | HTMLTextAreaElement>("[data-adhoc-value]")?.value || "";
    const ml = !!row.querySelector<HTMLInputElement>("[data-adhoc-multiline]")?.checked;
    if (!name && !val) return;
    if (!name || !val) throw new Error("Each added secret needs both a name and a value (or remove the row).");
    out.push({ name, value: val, multiline: ml });
  });
  return out;
}

function clearSecretRows(container: HTMLElement | null): void {
  if (!container) return;
  container.querySelectorAll<HTMLInputElement | HTMLTextAreaElement>("[data-adhoc-value]").forEach((el) => {
    el.value = "";
  });
}

addTaskSecretBtn?.addEventListener("click", () => addSecretRow(taskSecretsList));

let taskSending = false;
const taskWarning = (message: string): void => {
  if (!taskError) return;
  setLinkedText(taskError, message);
  taskError.hidden = !message;
};
const taskReady = (): void => {
  if (taskSubmit && taskText) taskSubmit.disabled = taskSending || !taskText.value.trim();
};
taskText?.addEventListener("input", taskReady);
if (taskText) taskReady();

// A burst devbox has none of the account's logins: say so as soon as it is picked. Submitting with
// the warning on screen is what accepts it.
const taskHostWarning = document.getElementById("task-host-warning");
const showHostWarning = (): void => {
  if (!taskHostWarning) return;
  taskHostWarning.textContent = taskHost?.selectedOptions[0]?.dataset.warning ?? "";
  taskHostWarning.hidden = !taskHostWarning.textContent;
};
taskHost?.addEventListener("change", showHostWarning);
showHostWarning(); // a reload may keep the choice

taskSubmit?.addEventListener("click", async () => {
  if (!taskText || !taskWorkflow || !taskHost || !taskBox || !taskStatus) return;
  const input = taskText.value.trim();
  if (taskSending || !input || taskText.readOnly) return;
  let secrets: LaunchSecret[] = [];
  try {
    secrets = collectSecretRows(taskSecretsList);
  } catch (e) {
    taskWarning(e instanceof Error ? e.message : String(e));
    return;
  }
  taskSending = true;
  taskReady();
  taskWarning("");
  taskText.readOnly = true;
  taskWorkflow.disabled = true;
  taskHost.disabled = true;
  taskImages?.setDisabled(true);
  if (addTaskSecretBtn) addTaskSecretBtn.disabled = true;
  taskBox.setAttribute("aria-busy", "true");
  taskSubmit.textContent = "Submitting…";
  taskStatus.textContent = "Submitting your task…";
  const mic = document.getElementById("dictate") as HTMLButtonElement | null;
  if (mic) mic.disabled = true;
  try {
    const payload: Record<string, unknown> = {
      workflowId: taskWorkflow.value,
      host: taskHost.value,
      input: taskImages ? await taskImages.prompt(input) : input,
    };
    if (secrets.length > 0) payload.secrets = secrets;
    if (taskHostWarning && !taskHostWarning.hidden) payload.acceptNoLogins = true;
    const r = await api<{ id: string }>("POST", "/api/workflow-runs", payload);
    clearSecretRows(taskSecretsList);
    if (r) location.href = "/workflow-runs/" + r.id;
  } catch (e) {
    taskWarning(e instanceof Error ? e.message : String(e));
    taskStatus.textContent = "";
    taskSending = false;
    taskText.readOnly = false;
    taskWorkflow.disabled = false;
    taskHost.disabled = false;
    taskImages?.setDisabled(false);
    if (addTaskSecretBtn && document.getElementById("task-secrets-area")?.dataset.secretsConfigured === "true") {
      addTaskSecretBtn.disabled = false;
    }
    if (mic) mic.disabled = false;
    taskBox.setAttribute("aria-busy", "false");
    taskSubmit.textContent = "Submit task";
    taskReady();
  }
});

if (typeof window.dictation === "function" && taskBox?.dataset.dictation && taskSubmit && taskText) {
  window.dictation({
    text: taskText,
    tokenPath: taskBox.dataset.dictation,
    mic: document.getElementById("dictate"),
    row: taskBox.querySelector(".task-actions"),
    label: () => taskSubmit.textContent ?? "",
    send: () => taskSubmit.click(),
    onstart: () => {
      if (taskError) {
        taskError.hidden = true;
        taskError.textContent = "";
      }
    },
    active: () => !taskSending,
    warn: taskWarning,
  });
}

document.addEventListener("submit", async (event) => {
  const form = event.target;
  if (!(form instanceof HTMLFormElement) || form.id !== "standing-input-form") return;
  event.preventDefault();
  const textEl = form.querySelector<HTMLTextAreaElement>("#standing-text");
  const expiresEl = form.querySelector<HTMLSelectElement>("#standing-expires");
  const wfEl = form.querySelector<HTMLSelectElement>("#standing-workflow");
  const repoEl = form.querySelector<HTMLInputElement>("#standing-repo");
  const btn = form.querySelector<HTMLButtonElement>('button[type="submit"]');
  if (!textEl || !expiresEl || !btn || btn.disabled) return;
  btn.disabled = true;
  try {
    await api("POST", "/api/workflow-standing-inputs", {
      text: textEl.value,
      expires: expiresEl.value,
      workflowId: wfEl?.value ?? "",
      repo: repoEl?.value ?? "",
    });
    location.reload();
  } catch (e) {
    err(e instanceof Error ? e.message : String(e));
    btn.disabled = false;
  }
});

// keep the runs current while nobody is typing a task
function standingFormOpen(): boolean {
  const d = document.getElementById("standing-input-details") as HTMLDetailsElement | null;
  if (d?.open) return true;
  // a Dismiss reason being typed would be lost with the section it is in
  return Array.from(document.querySelectorAll<HTMLInputElement>("[data-dismiss-reason]")).some(
    (el) => el.value !== "" || document.activeElement === el,
  );
}

setInterval(async () => {
  const t = document.getElementById("task") as HTMLTextAreaElement | null;
  if (t && (t.value || document.activeElement === t)) return;
  if (bulkReplyOpen() || standingFormOpen()) return; // the human is reviewing replies or editing a standing input
  try {
    const res = await fetch(location.href, { cache: "no-store" });
    if (!res.ok) return;
    const page = new DOMParser().parseFromString(await res.text(), "text/html");
    if (bulkReplyOpen() || standingFormOpen()) return; // opened while the fetch was in flight: keep its edits
    for (const id of ["runs", "waiting-runs", "active-runs"]) {
      const next = page.getElementById(id);
      const cur = document.getElementById(id);
      if (next && cur) cur.replaceWith(next);
    }
  } catch {
    // ignore transient refresh failures
  }
}, 10000);
