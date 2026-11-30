(() => {
  // internal/web/ts/lib/pickers.ts
  function providerPickers(form, blank) {
    const catalogEl = document.getElementById("provider-catalog");
    const catalog = JSON.parse(catalogEl?.textContent || "null") || {};
    const OTHER = "\x00other";
    const { defaultProvider, defaultModel, defaultMode } = form.dataset;
    const named = blank === "default";
    const providerSelect = form.elements.namedItem("provider");
    const thinkingSelect = form.elements.namedItem("thinking");
    const modelInput = form.elements.namedItem("model");
    const modeInput = form.elements.namedItem("mode");
    const genericThinking = [...thinkingSelect.options].map((o) => o.value).filter(Boolean);
    const pickers = {};
    const option = (select, value, text, title) => {
      const o = document.createElement("option");
      o.value = value;
      o.textContent = text;
      if (title)
        o.title = title;
      select.append(o);
    };
    for (const [name, input] of [
      ["model", modelInput],
      ["mode", modeInput]
    ]) {
      const select = document.createElement("select");
      select.id = input.id + "-pick";
      select.setAttribute("aria-label", name);
      input.before(select);
      select.addEventListener("change", () => {
        const other = select.value === OTHER;
        input.hidden = !other;
        input.value = other ? "" : select.value;
        if (other)
          input.focus();
        if (name === "model")
          thinking();
      });
      pickers[name] = { input, select, label: input.labels?.[0] ?? null };
    }
    modelInput.addEventListener("input", () => thinking());
    function fill(name, items, def, current) {
      const { input, select, label } = pickers[name];
      if (!items || !items.length) {
        select.hidden = true;
        input.hidden = false;
        input.value = current;
        input.style.marginTop = "";
        if (label)
          label.htmlFor = input.id;
        return;
      }
      if (label)
        label.htmlFor = select.id;
      select.replaceChildren();
      const d = items.find((i) => i.id === def);
      option(select, "", named && d ? blank + " · " + (d.label || d.id) : blank);
      for (const i of items) {
        option(select, i.id, i.label || i.id, [i.id, i.description].filter(Boolean).join(" · "));
      }
      option(select, OTHER, "other…");
      const known = current === "" || items.some((i) => i.id === current);
      select.value = known ? current : OTHER;
      select.hidden = false;
      input.hidden = known;
      input.value = current;
      input.style.marginTop = ".4rem";
    }
    function thinking() {
      const p = catalog[providerSelect.value] || {};
      const models = p.models || [];
      const id = modelInput.value.trim();
      const m = id ? models.find((x) => x.id === id) : models.find((x) => x.default);
      const levels = m && m.thinking && m.thinking.length ? m.thinking : genericThinking;
      const current = thinkingSelect.value;
      thinkingSelect.replaceChildren();
      option(thinkingSelect, "", named && m && m.defaultThinking ? blank + " · " + m.defaultThinking : blank);
      for (const l of levels)
        option(thinkingSelect, l, l);
      thinkingSelect.value = levels.includes(current) ? current : "";
    }
    function provider(initial) {
      const p = catalog[providerSelect.value] || {};
      const def = providerSelect.value === defaultProvider;
      const model = initial ? modelInput.value : def ? defaultModel || "" : "";
      const mode = initial ? modeInput.value : def ? defaultMode || "" : "";
      fill("model", p.models, ((p.models || []).find((m) => m.default) || {}).id, model);
      fill("mode", p.modes, p.defaultMode, mode);
      thinking();
    }
    providerSelect.addEventListener("change", () => provider(false));
    provider(true);
  }

  // internal/web/ts/schedules.ts
  var mainEl = document.querySelector("main[data-command-sql]");
  var commandSQL = mainEl?.dataset.commandSql || document.body.dataset.commandSql || "";
  var pageKind = mainEl?.dataset.page || document.body.dataset.page || "";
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
  async function sql(query) {
    const res = await fetch("/api/sql", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ query })
    });
    const body = await res.json();
    if (!res.ok)
      throw new Error(body.error || "SQL query failed");
    return body.rows ?? [];
  }
  async function command(host, kind, args) {
    const res = await fetch("/api/hosts/" + encodeURIComponent(host) + "/commands", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ kind, args })
    });
    if (res.status === 401) {
      location.href = "/login?next=" + encodeURIComponent(location.pathname);
      return new Promise(() => {});
    }
    if (!res.ok)
      throw new Error(await res.text());
    const { id } = await res.json();
    if (!/^[0-9a-f-]{36}$/.test(id))
      throw new Error("the server returned a bad command id");
    for (;; ) {
      const [row] = await sql(commandSQL.replaceAll("$ID", id));
      const [status, error, schedule] = row || [];
      if (status === "succeeded")
        return schedule ?? "";
      if (status === "failed" || status === "expired")
        throw new Error(error || "the command " + status);
      say(status === "queued" ? "Waiting for " + host + " to connect…" : host + " is on it…");
      await new Promise((r) => setTimeout(r, 700));
    }
  }
  document.addEventListener("click", async (e) => {
    const target = e.target;
    if (!(target instanceof Element))
      return;
    const b = target.closest("button[data-kind]");
    if (!b)
      return;
    if (b.dataset.confirm && !confirm(b.dataset.confirm))
      return;
    const buttons = document.querySelectorAll("button[data-kind]");
    buttons.forEach((x) => {
      x.disabled = true;
    });
    say("Sending…");
    try {
      await command(b.dataset.host ?? "", b.dataset.kind ?? "", { scheduleId: b.dataset.id });
      if (b.dataset.kind === "delete_schedule" && pageKind === "schedule")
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
  function cadenceFields(form) {
    const kind = () => form.querySelector("[name=cadence]:checked")?.value ?? "cron";
    const show = () => {
      const everyEl = form.querySelector("#every-fields");
      const cronEl = form.querySelector("#cron-fields");
      if (everyEl)
        everyEl.hidden = kind() !== "every";
      if (cronEl)
        cronEl.hidden = kind() !== "cron";
    };
    form.querySelectorAll("[name=cadence]").forEach((r) => r.addEventListener("change", show));
    const tz = form.elements.namedItem("timezone");
    if (tz && !tz.value)
      tz.value = Intl.DateTimeFormat().resolvedOptions().timeZone || "";
    show();
    return kind;
  }
  function expiry(input) {
    return input.value ? new Date(input.value).toISOString().replace(/\.\d+Z$/, "Z") : "";
  }
  document.querySelectorAll("input[type=datetime-local][data-utc]").forEach((i) => {
    if (!i.dataset.utc)
      return;
    const d = new Date(i.dataset.utc);
    const p = (n) => String(n).padStart(2, "0");
    i.value = `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())}T${p(d.getHours())}:${p(d.getMinutes())}`;
  });
  function fieldValue(form, name) {
    const el = form.elements.namedItem(name);
    if (el instanceof HTMLInputElement || el instanceof HTMLTextAreaElement || el instanceof HTMLSelectElement) {
      return el.value;
    }
    return "";
  }
  var edit = document.getElementById("edit");
  if (edit) {
    const kind = cadenceFields(edit);
    providerPickers(edit, "unchanged");
    edit.addEventListener("submit", async (e) => {
      e.preventDefault();
      const o = edit.dataset;
      const args = { scheduleId: o.id };
      const agent = {};
      if (fieldValue(edit, "name").trim() !== o.name)
        args.name = fieldValue(edit, "name").trim();
      if (fieldValue(edit, "prompt") !== o.prompt)
        args.prompt = fieldValue(edit, "prompt");
      if (kind() === "every" && fieldValue(edit, "every").trim() !== o.every)
        args.every = fieldValue(edit, "every").trim();
      if (kind() === "cron" && (fieldValue(edit, "cron").trim() !== o.cron || fieldValue(edit, "timezone").trim() !== o.timezone)) {
        args.cron = fieldValue(edit, "cron").trim();
        if (fieldValue(edit, "timezone").trim())
          args.timezone = fieldValue(edit, "timezone").trim();
      }
      for (const [k, d] of [
        ["provider", "provider"],
        ["model", "model"],
        ["thinking", "thinking"],
        ["mode", "mode"],
        ["cwd", "cwd"],
        ["isolation", "isolation"]
      ]) {
        const v = fieldValue(edit, k).trim();
        if (v && v !== o[d])
          agent[k] = v;
      }
      const archiveEl = edit.elements.namedItem("archiveOnFinish");
      if (archiveEl.checked !== (o.archive === "true"))
        agent.archiveOnFinish = archiveEl.checked;
      if (Object.keys(agent).length)
        args.agent = agent;
      const maxRunsVal = fieldValue(edit, "maxRuns");
      if (maxRunsVal !== o.maxRuns)
        args.maxRuns = maxRunsVal ? Number(maxRunsVal) : 0;
      const expiresInput = edit.elements.namedItem("expiresAt");
      const exp = expiry(expiresInput);
      if (exp !== o.expires)
        args.expiresAt = exp;
      if (Object.keys(args).length === 1) {
        say("Nothing changed.");
        return;
      }
      const button = edit.querySelector("button[type=submit]");
      if (button)
        button.disabled = true;
      say("Saving…");
      try {
        await command(o.host ?? "", "update_schedule", args);
        location.reload();
      } catch (err) {
        say(err instanceof Error ? err.message : String(err), true);
        if (button)
          button.disabled = false;
      }
    });
    if (typeof window.dictation === "function" && edit.dataset.dictation) {
      window.dictation({
        text: edit.elements.namedItem("prompt"),
        tokenPath: edit.dataset.dictation,
        mic: document.getElementById("dictate"),
        row: edit.querySelector(".form-actions"),
        label: () => "Done",
        insertOnly: true,
        warn: (msg) => say(msg, true)
      });
    }
  }
  var form = document.getElementById("schedule");
  if (form) {
    const kind = cadenceFields(form);
    const dir = form.elements.namedItem("dir");
    const cwd = form.elements.namedItem("cwd");
    dir.addEventListener("change", () => {
      cwd.hidden = dir.value !== "";
    });
    providerPickers(form, "default");
    const promptEl = form.elements.namedItem("prompt");
    if (promptEl.labels?.[0])
      promptEl.labels[0].textContent = "What should each run do?";
    form.addEventListener("submit", async (e) => {
      e.preventDefault();
      const button = form.querySelector("button[type=submit]");
      try {
        const where = dir.value || cwd.value.trim();
        if (!where)
          throw new Error("Choose a directory or type one.");
        const archiveEl = form.elements.namedItem("archiveOnFinish");
        const runNowEl = form.elements.namedItem("runNow");
        const agent = {
          provider: fieldValue(form, "provider"),
          cwd: where,
          isolation: fieldValue(form, "isolation"),
          archiveOnFinish: archiveEl.checked
        };
        for (const k of ["model", "thinking", "mode", "title"]) {
          const v = fieldValue(form, k).trim();
          if (v)
            agent[k] = v;
        }
        const args = { prompt: promptEl.value, agent, runNow: runNowEl.checked };
        if (fieldValue(form, "name").trim())
          args.name = fieldValue(form, "name").trim();
        if (kind() === "every") {
          args.every = fieldValue(form, "every").trim();
        } else {
          args.cron = fieldValue(form, "cron").trim();
          if (fieldValue(form, "timezone").trim())
            args.timezone = fieldValue(form, "timezone").trim();
        }
        if (fieldValue(form, "maxRuns"))
          args.maxRuns = Number(fieldValue(form, "maxRuns"));
        const expiresInput = form.elements.namedItem("expiresAt");
        if (expiresInput.value)
          args.expiresAt = expiry(expiresInput);
        if (button)
          button.disabled = true;
        say("Sending…");
        const host = form.dataset.host ?? "";
        const id = await command(host, "create_schedule", args);
        location.href = "/hosts/" + encodeURIComponent(host) + "/schedules/" + encodeURIComponent(id);
      } catch (err) {
        say(err instanceof Error ? err.message : String(err), true);
        if (button)
          button.disabled = false;
      }
    });
    if (typeof window.dictation === "function" && form.dataset.dictation) {
      const start = form.querySelector(".form-actions .primary");
      window.dictation({
        text: promptEl,
        tokenPath: form.dataset.dictation,
        mic: document.getElementById("dictate"),
        row: form.querySelector(".form-actions"),
        label: () => start?.textContent ?? "",
        send: () => form.requestSubmit(),
        warn: (msg) => say(msg, true)
      });
    }
  }
})();
