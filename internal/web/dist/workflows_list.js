(() => {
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
  document.addEventListener("click", async (event) => {
    const target = event.target;
    if (!(target instanceof Element))
      return;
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
      first.textContent = host ? `Workflow’s host (${host})` : "Workflow’s host";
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
    taskError.textContent = message;
    taskError.hidden = !message;
  };
  var taskReady = () => {
    if (taskSubmit && taskText)
      taskSubmit.disabled = taskSending || !taskText.value.trim();
  };
  taskText?.addEventListener("input", taskReady);
  if (taskText)
    taskReady();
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
  setInterval(async () => {
    const t = document.getElementById("task");
    if (t && (t.value || document.activeElement === t))
      return;
    try {
      const res = await fetch(location.href, { cache: "no-store" });
      if (!res.ok)
        return;
      const page = new DOMParser().parseFromString(await res.text(), "text/html");
      for (const id of ["runs", "waiting-runs", "active-runs"]) {
        const next = page.getElementById(id);
        const cur = document.getElementById(id);
        if (next && cur)
          cur.replaceWith(next);
      }
    } catch {}
  }, 1e4);
})();
