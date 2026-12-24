(() => {
  // internal/web/ts/workflow_schedules.ts
  var progress = document.getElementById("progress");
  function say(text, warn) {
    if (!progress) {
      if (warn)
        alert(text);
      return;
    }
    progress.textContent = text;
    progress.className = warn ? "progress warn" : "progress meta";
  }
  async function api(method, path, body) {
    const init = { method, headers: { "Content-Type": "application/json" } };
    if (body !== undefined)
      init.body = JSON.stringify(body);
    const res = await fetch(path, init);
    if (res.status === 401) {
      location.href = "/login?next=" + encodeURIComponent(location.pathname);
      return new Promise(() => {});
    }
    if (!res.ok)
      throw new Error((await res.text()).trim() || res.statusText);
    return res;
  }
  var base = "/api/workflow-schedules/";
  async function act(action, id) {
    const path = base + encodeURIComponent(id);
    if (action === "delete") {
      await api("DELETE", path);
      return "";
    }
    const res = await api("POST", path + "/" + action, {});
    if (action === "run") {
      const { runId } = await res.json();
      return runId ?? "";
    }
    return "";
  }
  document.addEventListener("click", async (e) => {
    const target = e.target;
    if (!(target instanceof Element))
      return;
    const b = target.closest("button[data-ws-action]");
    if (!b)
      return;
    if (b.dataset.confirm && !confirm(b.dataset.confirm))
      return;
    const action = b.dataset.wsAction ?? "";
    const buttons = document.querySelectorAll("button[data-ws-action]");
    buttons.forEach((x) => {
      x.disabled = true;
    });
    say("Sending…");
    try {
      const run = await act(action, b.dataset.schedule ?? "");
      if (run)
        location.href = "/workflow-runs/" + run;
      else if (action === "delete" && document.querySelector("main[data-page=wfschedule]"))
        location.href = "/schedules";
      else
        location.reload();
    } catch (err) {
      say(err instanceof Error ? err.message : String(err), true);
      buttons.forEach((x) => {
        x.disabled = false;
      });
    }
  });
  function localValue(iso) {
    const d = new Date(iso);
    if (isNaN(d.getTime()))
      return "";
    const pad = (n) => String(n).padStart(2, "0");
    return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}T${pad(d.getHours())}:${pad(d.getMinutes())}`;
  }
  function field(form, name) {
    const el = form.elements.namedItem(name);
    if (el instanceof HTMLInputElement || el instanceof HTMLTextAreaElement || el instanceof HTMLSelectElement)
      return el.value.trim();
    return "";
  }
  function scheduleBody(form, patch) {
    const body = {
      name: field(form, "name"),
      workflowId: field(form, "workflowId"),
      input: form.elements.namedItem("input")?.value ?? "",
      host: field(form, "host"),
      repo: field(form, "repo"),
      provider: field(form, "provider"),
      model: field(form, "model"),
      thinking: field(form, "thinking"),
      overlap: field(form, "overlap") || "skip",
      queuePriority: field(form, "queuePriority") || "scheduled"
    };
    const mayEnd = form.elements.namedItem("runsMayEnd");
    if (mayEnd instanceof HTMLInputElement)
      body.runsMayEnd = mayEnd.checked;
    const cadence = form.querySelector("[name=cadence]:checked")?.value ?? "cron";
    if (cadence === "every")
      body.every = field(form, "every");
    else if (cadence === "at") {
      const at = field(form, "at");
      if (at)
        body.at = new Date(at).toISOString();
    } else {
      body.cron = field(form, "cron");
      body.timezone = field(form, "timezone") || Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC";
    }
    const catchUp = field(form, "catchUp");
    if (catchUp || patch)
      body.catchUp = catchUp || "1h";
    const maxRuns = field(form, "maxRuns");
    if (maxRuns)
      body.maxRuns = Number(maxRuns);
    else if (patch)
      body.maxRuns = 0;
    const expires = field(form, "expiresAt");
    if (expires)
      body.expiresAt = new Date(expires).toISOString();
    else if (patch)
      body.expiresAt = "";
    if (!patch) {
      for (const k of ["host", "repo", "provider", "model", "thinking"])
        if (body[k] === "")
          delete body[k];
    }
    return body;
  }
  function setUp(form) {
    const show = () => {
      const kind = form.querySelector("[name=cadence]:checked")?.value ?? "cron";
      form.querySelectorAll("[data-cadence]").forEach((el) => {
        el.hidden = el.dataset.cadence !== kind;
      });
    };
    form.querySelectorAll("[name=cadence]").forEach((r) => r.addEventListener("change", show));
    show();
    form.querySelectorAll("input[data-utc]").forEach((el) => {
      if (el.dataset.utc)
        el.value = localValue(el.dataset.utc);
    });
    const tz = form.elements.namedItem("timezone");
    if (tz instanceof HTMLInputElement && !tz.value)
      tz.placeholder = Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC";
    form.addEventListener("submit", async (e) => {
      e.preventDefault();
      const submit = form.querySelector("button[type=submit]");
      if (submit)
        submit.disabled = true;
      say("Saving…");
      try {
        if (form.dataset.wsForm === "update") {
          await api("PUT", base + encodeURIComponent(form.dataset.schedule ?? ""), scheduleBody(form, true));
          location.reload();
          return;
        }
        const res = await api("POST", "/api/workflow-schedules", scheduleBody(form, false));
        const { id } = await res.json();
        const runNow = form.elements.namedItem("runNow");
        if (runNow instanceof HTMLInputElement && runNow.checked) {
          const run = await act("run", id);
          if (run) {
            location.href = "/workflow-runs/" + run;
            return;
          }
        }
        location.href = "/schedules/" + id;
      } catch (err) {
        say(err instanceof Error ? err.message : String(err), true);
        if (submit)
          submit.disabled = false;
      }
    });
  }
  document.querySelectorAll("form[data-ws-form]").forEach(setUp);
})();
