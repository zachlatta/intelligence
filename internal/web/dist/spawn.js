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

  // internal/web/ts/spawn.ts
  var form = document.getElementById("spawn");
  if (form) {
    let fieldVal = function(name) {
      const el = form.elements.namedItem(name);
      if (el instanceof HTMLInputElement || el instanceof HTMLTextAreaElement || el instanceof HTMLSelectElement) {
        return el.value;
      }
      return "";
    }, agentArgs = function() {
      const a = { provider: fieldVal("provider"), prompt: promptEl.value };
      for (const k of ["model", "thinking", "mode", "title"]) {
        const v = fieldVal(k).trim();
        if (v)
          a[k] = v;
      }
      return a;
    }, spawnArgs = function() {
      if (kind === "create_workspace") {
        const dir = repo?.value || cwd?.value.trim() || "";
        if (!dir)
          throw new Error("Choose a repository or type a directory.");
        const agent = agentArgs();
        const args = { cwd: dir, agent };
        if (agent.title)
          args.title = agent.title;
        if (worktree?.checked) {
          args.worktree = true;
          const branch = document.getElementById("branch")?.value.trim() ?? "";
          const base = document.getElementById("base")?.value.trim() ?? "";
          if (branch)
            args.branch = branch;
          if (base)
            args.base = base;
        }
        return args;
      }
      return { workspaceId: form.dataset.workspace, ...agentArgs() };
    }, say = function(text, warn) {
      if (!out)
        return;
      out.textContent = text;
      out.className = warn ? "progress warn" : "progress meta";
    };
    const { host = "", commands = "", kind = "" } = form.dataset;
    const progressSQL = form.dataset.progressSql ?? "";
    const promptEl = form.elements.namedItem("prompt");
    const attachments = globalThis.imageAttachments ? globalThis.imageAttachments(promptEl, form) : null;
    const out = document.getElementById("progress");
    providerPickers(form, "default");
    const repo = document.getElementById("repo");
    const cwd = document.getElementById("cwd");
    const worktree = form.querySelector("[name=worktree]");
    if (repo && cwd) {
      repo.addEventListener("change", () => {
        cwd.hidden = repo.value !== "";
      });
    }
    if (worktree) {
      worktree.addEventListener("change", () => {
        const wf = document.getElementById("worktree-fields");
        if (wf)
          wf.hidden = !worktree.checked;
      });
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
    async function follow(id) {
      if (!/^[0-9a-f-]{36}$/.test(id))
        throw new Error("the server returned a bad command id");
      for (;; ) {
        const [row] = await sql(progressSQL.replaceAll("$ID", id));
        const [status, error, , agent, reported] = row || [];
        if (status === "failed" || status === "expired") {
          throw new Error(error || "the command " + status);
        }
        if (reported && agent) {
          location.href = "/hosts/" + encodeURIComponent(host) + "/agents/" + encodeURIComponent(agent);
          return;
        }
        say(status === "succeeded" ? "Started. Waiting for the host to report it…" : status === "queued" ? "Waiting for the host to connect…" : "The host is starting it…");
        await new Promise((r) => setTimeout(r, 1000));
      }
    }
    form.addEventListener("submit", async (e) => {
      e.preventDefault();
      const button = form.querySelector(".form-actions .primary");
      if (!button || button.disabled)
        return;
      button.disabled = true;
      say("Sending…");
      try {
        const args = spawnArgs();
        const agent = kind === "create_workspace" ? args.agent : args;
        if (attachments) {
          agent.prompt = await attachments.prompt(agent.prompt ?? "");
        }
        const res = await fetch(commands, {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ kind, args })
        });
        if (res.status === 401) {
          location.href = "/login?next=" + encodeURIComponent(location.pathname);
          return;
        }
        if (!res.ok)
          throw new Error(await res.text());
        await follow((await res.json()).id);
      } catch (err) {
        say(err instanceof Error ? err.message : String(err), true);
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
