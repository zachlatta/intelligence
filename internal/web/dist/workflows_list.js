(() => {
  // internal/web/ts/lib/bulkreply.ts
  var panelOf = (doc) => doc.getElementById("bulk-reply");
  function bulkReplyOpen(doc = document) {
    const p = panelOf(doc);
    return !!p && !p.hidden;
  }
  var items = (panel) => [...panel.querySelectorAll("[data-bulk-run]")];
  var check = (item) => item.querySelector("[data-bulk-check]");
  var text = (item) => item.querySelector("[data-bulk-text]");
  var sent = (item) => item.classList.contains("sent");
  function say(item, msg, tone) {
    const out = item.querySelector("[data-bulk-result]");
    if (!out)
      return;
    out.textContent = msg;
    out.className = "bulk-result" + (tone ? " " + tone : "");
  }
  function status(panel, msg) {
    const out = panel.querySelector("[data-bulk-status]");
    if (out)
      out.textContent = msg;
  }
  function open(panel, mode) {
    for (const item of items(panel)) {
      const c = check(item);
      if (c && !sent(item))
        c.checked = mode === "prefilled" && item.hasAttribute("data-prefilled");
    }
    panel.hidden = false;
    panel.scrollIntoView?.({ block: "start" });
    panel.querySelector("h3")?.focus?.();
  }
  var resultText = {
    sent: "Sent ✓",
    conflict: "Not sent: ",
    not_found: "Not sent: ",
    needs_individual: "Not sent: ",
    error: "Not sent: "
  };
  async function send(panel, button) {
    const picked = items(panel).filter((i) => !sent(i) && check(i)?.checked);
    if (picked.length === 0) {
      status(panel, "Check at least one run.");
      return;
    }
    const empty = picked.filter((i) => !(text(i)?.value ?? "").trim());
    for (const i of picked)
      say(i, "", "");
    if (empty.length > 0) {
      for (const i of empty)
        say(i, "Type a reply, or uncheck this run.", "warn");
      status(panel, empty.length === 1 ? "One checked run has no reply." : `${empty.length} checked runs have no reply.`);
      return;
    }
    const replies = picked.map((i) => ({ runId: i.dataset.bulkRun ?? "", text: text(i)?.value ?? "" }));
    button.disabled = true;
    panel.setAttribute("aria-busy", "true");
    status(panel, `Sending ${replies.length}…`);
    try {
      const res = await fetch("/api/workflow-runs/replies", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ replies })
      });
      if (!res.ok) {
        status(panel, "Nothing sent: " + (await res.text()).trim());
        return;
      }
      const body = await res.json();
      let ok = 0;
      for (const r of body.results) {
        const item = picked.find((i) => i.dataset.bulkRun === r.runId);
        if (!item)
          continue;
        if (r.status === "sent") {
          ok++;
          item.classList.add("sent");
          const c = check(item);
          if (c) {
            c.checked = false;
            c.disabled = true;
          }
          const t = text(item);
          if (t)
            t.readOnly = true;
          say(item, resultText.sent ?? "Sent", "ok");
        } else {
          say(item, (resultText[r.status] ?? "Not sent: ") + (r.message || r.status), "warn");
        }
      }
      const failed = body.results.length - ok;
      status(panel, failed === 0 ? `Sent ${ok}.` : `Sent ${ok}; ${failed} not sent (see each run).`);
    } catch (e) {
      status(panel, "Nothing sent: " + (e instanceof Error ? e.message : String(e)));
    } finally {
      button.disabled = false;
      panel.removeAttribute("aria-busy");
    }
  }
  function wireBulkReply(doc = document, reload = () => location.reload()) {
    doc.addEventListener("click", (event) => {
      const target = event.target;
      if (!(target instanceof Element))
        return;
      const panel = panelOf(doc);
      if (!panel)
        return;
      const opener = target.closest("[data-bulk-reply]");
      if (opener) {
        open(panel, opener.dataset.bulkReply ?? "");
        return;
      }
      if (!panel.contains(target))
        return;
      if (target.closest("[data-bulk-all], [data-bulk-none]")) {
        const on = !!target.closest("[data-bulk-all]");
        for (const i of items(panel)) {
          const c = check(i);
          if (c && !sent(i))
            c.checked = on;
        }
      } else if (target.closest("[data-bulk-apply]")) {
        const shared = panel.querySelector("#bulk-shared-text")?.value ?? "";
        if (!shared.trim()) {
          status(panel, "Type the shared reply first.");
          return;
        }
        let n = 0;
        for (const i of items(panel)) {
          const t = text(i);
          if (t && !sent(i) && check(i)?.checked) {
            t.value = shared;
            n++;
          }
        }
        status(panel, n === 0 ? "Check the runs to use it for." : `Used for ${n} checked run${n === 1 ? "" : "s"}.`);
      } else if (target.closest("[data-bulk-close]")) {
        panel.hidden = true;
        if (items(panel).some(sent))
          reload();
      } else {
        const b = target.closest("[data-bulk-send]");
        if (b && !b.disabled)
          send(panel, b);
      }
    });
  }

  // internal/web/ts/lib/linktext.ts
  var LINK = /https:\/\/github\.com\/[^\s<>"']*[^\s<>"'.,;:)]/g;
  function setLinkedText(el, msg) {
    const parts = [];
    let at = 0;
    for (const m of msg.matchAll(LINK)) {
      parts.push(msg.slice(at, m.index));
      const a = document.createElement("a");
      a.href = m[0];
      a.target = "_blank";
      a.rel = "noopener noreferrer";
      a.textContent = m[0];
      parts.push(a);
      at = m.index + m[0].length;
    }
    parts.push(msg.slice(at));
    el.replaceChildren(...parts);
  }

  // internal/web/ts/workflows_list.ts
  var dataEl = document.getElementById("workflows-list-data");
  var listData = JSON.parse(dataEl?.textContent || "null") || {
    starting: {},
    hosts: []
  };
  var starting = listData.starting || {};
  var hosts = listData.hosts || [];
  var err = (m) => {
    const e = document.getElementById("error");
    if (!e)
      return;
    e.hidden = false;
    e.textContent = m;
  };
  async function api(method, path, body) {
    const res = await fetch(path, body === undefined ? { method } : { method, headers: { "Content-Type": "application/json" }, body: JSON.stringify(body) });
    if (!res.ok)
      throw new Error(await res.text());
    return res.status === 204 ? null : await res.json();
  }
  wireBulkReply();
  document.addEventListener("click", async (event) => {
    const target = event.target;
    if (!(target instanceof Element))
      return;
    const approveBtn = target.closest("[data-approve-standing]");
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
    const withdrawBtn = target.closest("[data-withdraw-standing]");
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
    const retryBtn = target.closest("[data-retry-run]");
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
    const dismissBtn = target.closest("[data-dismiss-unanswered]");
    if (dismissBtn && !dismissBtn.disabled) {
      const reasonEl = dismissBtn.closest("[data-unanswered-run]")?.querySelector("[data-dismiss-reason]");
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
    const button = target.closest("[data-resume-run]");
    if (!button || button.disabled)
      return;
    button.disabled = true;
    try {
      await api("POST", "/api/workflow-runs/" + (button.dataset.resumeRun ?? "") + "/resume", {});
      location.reload();
    } catch (e) {
      err(e instanceof Error ? e.message : String(e));
      button.disabled = false;
    }
  });
  document.querySelectorAll("[data-default-workflow]").forEach((button) => {
    button.addEventListener("click", async () => {
      button.disabled = true;
      try {
        await api("PUT", "/api/workflows/" + (button.dataset.defaultWorkflow ?? "") + "/default", {
          default: button.dataset.default === "true"
        });
        location.reload();
      } catch (e) {
        err(e instanceof Error ? e.message : String(e));
        button.disabled = false;
      }
    });
  });
  document.querySelectorAll("[data-delete-workflow]").forEach((button) => {
    button.addEventListener("click", async () => {
      if (!confirm("Delete the workflow “" + (button.dataset.name ?? "") + "”? Its past runs stay readable; it cannot be run again.")) {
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
  async function addWorkflow(name, description) {
    if (!hosts.length) {
      err("Add a host first (Account): a workflow runs on one.");
      return;
    }
    try {
      const w = await api("POST", "/api/workflows", {
        name,
        description,
        definition: { ...starting, host: hosts[0] }
      });
      if (w)
        location.href = "/workflows/" + w.id;
    } catch (e) {
      err(e instanceof Error ? e.message : String(e));
    }
  }
  document.getElementById("add-starting")?.addEventListener("click", () => {
    addWorkflow("Task from Intelligence", "Find the project, do the work, three gates, ask Zach only for broader changes, then land.");
  });
  document.getElementById("new-workflow")?.addEventListener("click", () => {
    addWorkflow("New workflow", "");
  });
  var taskText = document.getElementById("task");
  var taskSubmit = document.getElementById("submit-task");
  var taskBox = document.getElementById("task-dictation");
  var taskWorkflow = document.getElementById("task-workflow");
  var taskHost = document.getElementById("task-host");
  var taskHostDefault = () => {
    const host = taskWorkflow?.selectedOptions?.[0]?.dataset.host;
    const first = taskHost?.options?.[0];
    if (first)
      first.textContent = `Workflow’s host${host ? ` (${host})` : ""}, or another when it is full`;
  };
  taskWorkflow?.addEventListener("change", taskHostDefault);
  taskHostDefault();
  var taskError = document.getElementById("task-error");
  var taskStatus = document.getElementById("task-status");
  var taskImages = taskText && globalThis.imageAttachments ? globalThis.imageAttachments(taskText, taskBox ?? undefined, {
    panel: document.getElementById("task-attachments") ?? undefined,
    action: document.getElementById("task-attach-action")
  }) : null;
  var taskSecretsList = document.getElementById("task-secrets-list");
  var addTaskSecretBtn = document.getElementById("add-task-secret");
  var taskSecretSeq = 0;
  function makeSecretValueEl(id, multiline) {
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
  function addSecretRow(container) {
    if (!container)
      return;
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
      const v = row.querySelector("[data-adhoc-value]");
      if (v)
        v.value = "";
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
      const cur = row.querySelector("[data-adhoc-value]");
      if (!cur)
        return;
      if (cur instanceof HTMLTextAreaElement) {
        toggleBtn.textContent = cur.classList.toggle("masked") ? "Show" : "Hide";
      } else {
        const show = cur.type === "password";
        cur.type = show ? "text" : "password";
        toggleBtn.textContent = show ? "Hide" : "Show";
      }
    };
    mlCheck.onchange = () => {
      const prev = row.querySelector("[data-adhoc-value]");
      const curVal = prev ? prev.value : "";
      const next = makeSecretValueEl(id, mlCheck.checked);
      next.value = curVal;
      if (prev)
        prev.replaceWith(next);
      toggleBtn.textContent = "Show";
    };
    valRow.append(valInput, toggleBtn);
    row.append(head, valRow);
    container.append(row);
    nameInput.focus();
  }
  function collectSecretRows(container) {
    if (!container)
      return [];
    const out = [];
    container.querySelectorAll("[data-adhoc-row]").forEach((row) => {
      const name = (row.querySelector("[data-adhoc-name]")?.value || "").trim();
      const val = row.querySelector("[data-adhoc-value]")?.value || "";
      const ml = !!row.querySelector("[data-adhoc-multiline]")?.checked;
      if (!name && !val)
        return;
      if (!name || !val)
        throw new Error("Each added secret needs both a name and a value (or remove the row).");
      out.push({ name, value: val, multiline: ml });
    });
    return out;
  }
  function clearSecretRows(container) {
    if (!container)
      return;
    container.querySelectorAll("[data-adhoc-value]").forEach((el) => {
      el.value = "";
    });
  }
  addTaskSecretBtn?.addEventListener("click", () => addSecretRow(taskSecretsList));
  var taskSending = false;
  var taskWarning = (message) => {
    if (!taskError)
      return;
    setLinkedText(taskError, message);
    taskError.hidden = !message;
  };
  var taskReady = () => {
    if (taskSubmit && taskText)
      taskSubmit.disabled = taskSending || !taskText.value.trim();
  };
  taskText?.addEventListener("input", taskReady);
  if (taskText)
    taskReady();
  var taskHostWarning = document.getElementById("task-host-warning");
  var showHostWarning = () => {
    if (!taskHostWarning)
      return;
    taskHostWarning.textContent = taskHost?.selectedOptions[0]?.dataset.warning ?? "";
    taskHostWarning.hidden = !taskHostWarning.textContent;
  };
  taskHost?.addEventListener("change", showHostWarning);
  showHostWarning();
  taskSubmit?.addEventListener("click", async () => {
    if (!taskText || !taskWorkflow || !taskHost || !taskBox || !taskStatus)
      return;
    const input = taskText.value.trim();
    if (taskSending || !input || taskText.readOnly)
      return;
    let secrets = [];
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
    if (addTaskSecretBtn)
      addTaskSecretBtn.disabled = true;
    taskBox.setAttribute("aria-busy", "true");
    taskSubmit.textContent = "Submitting…";
    taskStatus.textContent = "Submitting your task…";
    const mic = document.getElementById("dictate");
    if (mic)
      mic.disabled = true;
    try {
      const payload = {
        workflowId: taskWorkflow.value,
        host: taskHost.value,
        input: taskImages ? await taskImages.prompt(input) : input
      };
      if (secrets.length > 0)
        payload.secrets = secrets;
      if (taskHostWarning && !taskHostWarning.hidden)
        payload.acceptNoLogins = true;
      const r = await api("POST", "/api/workflow-runs", payload);
      clearSecretRows(taskSecretsList);
      if (r)
        location.href = "/workflow-runs/" + r.id;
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
      if (mic)
        mic.disabled = false;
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
      warn: taskWarning
    });
  }
  document.addEventListener("submit", async (event) => {
    const form = event.target;
    if (!(form instanceof HTMLFormElement) || form.id !== "standing-input-form")
      return;
    event.preventDefault();
    const textEl = form.querySelector("#standing-text");
    const expiresEl = form.querySelector("#standing-expires");
    const wfEl = form.querySelector("#standing-workflow");
    const repoEl = form.querySelector("#standing-repo");
    const btn = form.querySelector('button[type="submit"]');
    if (!textEl || !expiresEl || !btn || btn.disabled)
      return;
    btn.disabled = true;
    try {
      await api("POST", "/api/workflow-standing-inputs", {
        text: textEl.value,
        expires: expiresEl.value,
        workflowId: wfEl?.value ?? "",
        repo: repoEl?.value ?? ""
      });
      location.reload();
    } catch (e) {
      err(e instanceof Error ? e.message : String(e));
      btn.disabled = false;
    }
  });
  function standingFormOpen() {
    const d = document.getElementById("standing-input-details");
    if (d?.open)
      return true;
    return Array.from(document.querySelectorAll("[data-dismiss-reason]")).some((el) => el.value !== "" || document.activeElement === el);
  }
  setInterval(async () => {
    const t = document.getElementById("task");
    if (t && (t.value || document.activeElement === t))
      return;
    if (bulkReplyOpen() || standingFormOpen())
      return;
    try {
      const res = await fetch(location.href, { cache: "no-store" });
      if (!res.ok)
        return;
      const page = new DOMParser().parseFromString(await res.text(), "text/html");
      if (bulkReplyOpen() || standingFormOpen())
        return;
      for (const id of ["runs", "waiting-runs", "active-runs"]) {
        const next = page.getElementById(id);
        const cur = document.getElementById(id);
        if (next && cur)
          cur.replaceWith(next);
      }
    } catch {}
  }, 1e4);
})();
