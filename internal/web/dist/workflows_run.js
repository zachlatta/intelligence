(() => {
  // internal/web/ts/api/sse.ts
  function openSSEStream(url, opts) {
    const es = new EventSource(url);
    if (opts.onOpen) {
      es.onopen = () => {
        opts.onOpen?.();
      };
    }
    if (opts.onError) {
      es.onerror = (ev) => {
        opts.onError?.(ev);
      };
    }
    for (const eventName of opts.events) {
      es.addEventListener(eventName, (ev) => {
        const me = ev;
        const lastEventId = me?.lastEventId || "";
        const handler = opts.on?.[eventName];
        if (!opts.onEvent && !handler)
          return;
        const data = JSON.parse(me.data);
        if (opts.onEvent) {
          opts.onEvent({ type: eventName, data, lastEventId });
        }
        if (handler) {
          handler(data, lastEventId);
        }
      });
    }
    return {
      get raw() {
        return es;
      },
      get readyState() {
        return es.readyState;
      },
      close() {
        es.close();
      }
    };
  }

  // internal/web/ts/workflows_run/chat.ts
  var NEAR_END = 48;
  function moveTitle(e) {
    const step = e.stepTitle ? e.stepTitle : "the step";
    switch (e.kind) {
      case "next":
        return e.toStepTitle ? `✓ ${step} → ${e.toStepTitle}` : `✓ ${step} done`;
      case "skip":
        return e.toStepTitle ? `↷ Skipped ${step} → ${e.toStepTitle}` : `↷ Skipped ${step}`;
      case "back":
        return `↩ Sent back to ${e.toStepTitle || "an earlier step"}`;
      case "done":
        return "✓ Run finished";
      case "fail":
        return "✕ Run failed";
      case "cancel":
        return "Run canceled";
      case "ask":
        return e.toStepTitle ? `? Asked you ahead, for ${e.toStepTitle}` : `? Asking you${e.stepTitle ? ` at ${e.stepTitle}` : ""}`;
      case "reply":
        return "↪ Reply sent";
      case "signoff_approved":
        return "✓ Sign-off approved";
      case "denied":
        return "✕ Denied";
      case "signoff_required":
        return "Sign-off needs you";
      case "started":
        return "Run started";
      case "submitted":
        return "Submitted";
      case "workspace":
        return "Orchestrator started";
      case "stalled":
        return "Stalled";
      case "resume":
        return "Resumed";
      default:
        return e.kind;
    }
  }
  function shortLabel(a) {
    if (a.role === "orchestrator")
      return "Orchestrator";
    if (a.role === "project")
      return "Project finder";
    return a.title || a.id;
  }
  function at(el) {
    return Number(el.dataset.at || 0);
  }
  function mountRunChat(section, opts) {
    const scroller = section.querySelector("#chat-scroll");
    const log = section.querySelector("#chat-log");
    const tabs = section.querySelector("#agent-tabs");
    const jump = section.querySelector("#jump-latest");
    const status = section.querySelector("#stream-status");
    const dot = section.querySelector("#stream-dot");
    const activity = section.querySelector("#show-activity");
    const transcriptLink = section.querySelector("#open-transcript");
    const fmt = opts.formatTime ?? ((d) => d.toLocaleTimeString(undefined, { hour: "numeric", minute: "2-digit" }));
    const agents = new Map;
    let selected = "";
    let following = true;
    let unseen = 0;
    let stream = null;
    let finished = false;
    let lastState = null;
    let order = 0;
    const setStatus = (text, live) => {
      if (status)
        status.textContent = text;
      if (dot) {
        dot.classList.toggle("on", live === true);
        dot.classList.toggle("off", live === false);
      }
    };
    const atEnd = () => !scroller || scroller.scrollHeight - scroller.scrollTop - scroller.clientHeight <= NEAR_END;
    const toEnd = () => {
      if (scroller)
        scroller.scrollTop = scroller.scrollHeight;
    };
    const showJump = () => {
      if (!jump)
        return;
      jump.hidden = following;
      jump.textContent = unseen > 0 ? `${unseen} new · Jump to latest ↓` : "Jump to latest ↓";
    };
    scroller?.addEventListener("scroll", () => {
      following = atEnd();
      if (following)
        unseen = 0;
      showJump();
    });
    jump?.addEventListener("click", () => {
      following = true;
      unseen = 0;
      toEnd();
      showJump();
    });
    activity?.addEventListener("change", () => {
      section.classList.toggle("show-activity", activity.checked);
      if (following)
        toEnd();
    });
    const visible = (el) => {
      if (!selected)
        return true;
      if (el.dataset.agent)
        return el.dataset.agent === selected;
      return el.classList.contains("ci-move");
    };
    const relink = () => {
      if (!log)
        return;
      let prevAgent = "";
      for (const child of Array.from(log.children)) {
        const el = child;
        if (el.hidden)
          continue;
        const agent = el.classList.contains("ci-block") ? el.dataset.agent || "" : "";
        el.classList.toggle("cont", agent !== "" && agent === prevAgent);
        prevAgent = agent;
      }
    };
    const place = (el) => {
      if (!log)
        return;
      el.dataset.order = String(++order);
      el.hidden = !visible(el);
      const t = at(el);
      let after = log.lastElementChild;
      while (after && at(after) > t)
        after = after.previousElementSibling;
      if (after)
        after.after(el);
      else
        log.prepend(el);
    };
    const agentLabel = (id) => {
      const a = agents.get(id);
      if (!a)
        return id;
      return shortLabel(a);
    };
    const header = (agent, when) => {
      const who = document.createElement("div");
      who.className = "ci-who";
      const name = document.createElement("span");
      name.className = "ci-agent";
      const a = agents.get(agent);
      if (a?.role === "orchestrator")
        name.classList.add("orchestrator");
      const link = document.createElement("a");
      link.href = a?.url || "#";
      link.textContent = agentLabel(agent);
      name.append(link);
      who.append(name);
      if (when) {
        const t = document.createElement("time");
        t.dateTime = when.toISOString();
        t.textContent = fmt(when);
        who.append(t);
      }
      return who;
    };
    const added = (n) => {
      relink();
      if (n === 0)
        return;
      if (following) {
        toEnd();
      } else {
        unseen += n;
        showJump();
      }
    };
    const onBlocks = (b) => {
      if (!log)
        return;
      for (const el of Array.from(log.querySelectorAll(".ci-block, .ci-earlier"))) {
        if (el.dataset.agent !== b.agentId)
          continue;
        if (b.reset || el.classList.contains("ci-block") && Number(el.dataset.seq) >= b.from)
          el.remove();
      }
      let fresh = 0;
      let prevAt = 0;
      for (const blk of b.blocks) {
        const el = document.createElement("div");
        el.className = "ci ci-block";
        el.dataset.agent = b.agentId;
        el.dataset.seq = String(blk.seq);
        el.dataset.kind = blk.kind;
        const when = blk.at ? new Date(blk.at) : null;
        const t = when ? when.getTime() : prevAt;
        prevAt = t;
        el.dataset.at = String(t);
        el.append(header(b.agentId, when));
        const body = document.createElement("div");
        body.innerHTML = blk.html;
        el.append(...Array.from(body.childNodes));
        place(el);
        fresh++;
      }
      if (b.truncated && b.blocks.length > 0) {
        const first = b.blocks[0];
        const el = document.createElement("p");
        el.className = "ci ci-earlier";
        el.dataset.agent = b.agentId;
        el.dataset.at = String(first?.at ? new Date(first.at).getTime() - 1 : 0);
        const a = document.createElement("a");
        a.href = b.url;
        a.textContent = `Earlier from ${agentLabel(b.agentId)}: open the full transcript ↗`;
        el.append(a);
        place(el);
      }
      added(b.reset ? 0 : fresh);
      if (b.reset && following)
        toEnd();
    };
    const onEvent = (e) => {
      if (!log || log.querySelector(`[data-event-id="${e.id}"]`))
        return;
      const el = document.createElement("div");
      el.dataset.eventId = String(e.id);
      el.dataset.at = String(new Date(e.at).getTime());
      const html = document.createElement("div");
      html.innerHTML = e.html;
      if (e.transition) {
        el.className = `ci ci-move mv-${e.kind}`;
        const mv = document.createElement("div");
        mv.className = "mv";
        const title = document.createElement("span");
        title.className = "mv-title";
        title.textContent = moveTitle(e);
        const text = document.createElement("span");
        text.className = "mv-text";
        text.append(...Array.from(html.childNodes));
        const t = document.createElement("time");
        t.dateTime = e.at;
        t.className = "ev-time";
        t.textContent = fmt(new Date(e.at));
        mv.append(title, text, t);
        el.append(mv);
      } else {
        el.className = `ci ci-event${e.kind === "status" ? " status" : ""}`;
        const t = document.createElement("time");
        t.dateTime = e.at;
        t.className = "ev-time";
        t.textContent = fmt(new Date(e.at));
        el.append(t, ...Array.from(html.childNodes));
      }
      place(el);
      added(e.kind === "status" && !section.classList.contains("show-activity") ? 0 : 1);
      if (e.transition)
        opts.onRunChange?.(lastState ?? {});
    };
    const renderTabs = () => {
      if (!tabs)
        return;
      const make = (id, label, running) => {
        const b = document.createElement("button");
        b.type = "button";
        b.className = "agent-tab";
        b.setAttribute("role", "tab");
        b.dataset.agent = id;
        b.setAttribute("aria-selected", String(id === selected));
        if (id) {
          const d = document.createElement("span");
          d.className = running ? "ag-dot on" : "ag-dot";
          b.append(d);
        }
        b.append(label);
        return b;
      };
      const list = [make("", "All agents", false)];
      for (const a of agents.values()) {
        const b = make(a.id, shortLabel(a), a.status === "running");
        b.title = `${a.title || a.id} · ${a.provider}${a.model ? ` · ${a.model}` : ""} · ${a.status}`;
        list.push(b);
      }
      tabs.replaceChildren(...list);
    };
    const select = (agent) => {
      selected = agents.has(agent) ? agent : "";
      for (const b of Array.from(tabs?.querySelectorAll(".agent-tab") ?? [])) {
        b.setAttribute("aria-selected", String((b.dataset.agent || "") === selected));
      }
      for (const child of Array.from(log?.children ?? [])) {
        const el = child;
        el.hidden = !visible(el);
      }
      const a = agents.get(selected);
      if (transcriptLink) {
        const target = a ?? Array.from(agents.values()).find((x) => x.role === "orchestrator");
        if (target) {
          transcriptLink.href = target.url;
          transcriptLink.hidden = false;
          transcriptLink.textContent = `Open ${a ? `${shortLabel(a)}'s` : "the orchestrator's"} full transcript ↗`;
        }
      }
      relink();
      following = true;
      unseen = 0;
      toEnd();
      showJump();
    };
    tabs?.addEventListener("click", (ev) => {
      const b = ev.target?.closest(".agent-tab");
      if (b)
        select(b.dataset.agent || "");
    });
    const onAgents = (list) => {
      agents.clear();
      for (const a of list)
        agents.set(a.id, a);
      renderTabs();
      if (selected && !agents.has(selected))
        select("");
      for (const el of Array.from(log?.querySelectorAll(".ci-block .ci-agent a") ?? [])) {
        const id = el.closest(".ci-block")?.dataset.agent || "";
        if (agents.has(id))
          el.textContent = agentLabel(id);
      }
    };
    const onRun = (s) => {
      const changed = lastState !== null && (lastState.status !== s.status || lastState.step !== s.step || lastState.currentActivity !== s.currentActivity);
      lastState = s;
      if (changed)
        opts.onRunChange?.(s);
    };
    stream = openSSEStream(`/api/workflow-runs/${encodeURIComponent(opts.run)}/stream`, {
      events: ["run", "agents", "run_event", "blocks", "ready", "done"],
      onOpen: () => setStatus("Live", true),
      onError: () => {
        if (!finished)
          setStatus("Reconnecting…", false);
      },
      on: {
        run: onRun,
        agents: (d) => onAgents(d.agents),
        run_event: onEvent,
        blocks: onBlocks,
        ready: (s) => {
          onRun(s);
          setStatus(s.terminal ? "Run finished" : "Live", !s.terminal);
          following = true;
          toEnd();
        },
        done: (s) => {
          finished = true;
          onRun(s);
          setStatus("Run finished", false);
          stream?.close();
        }
      }
    });
    return {
      get stream() {
        return stream;
      },
      get following() {
        return following;
      },
      get selected() {
        return selected;
      },
      select,
      jumpToLatest: () => jump?.click(),
      close: () => {
        finished = true;
        stream?.close();
      }
    };
  }

  // internal/web/ts/workflows_run.ts
  var mainEl = document.querySelector("main[data-run-id]");
  var run = mainEl?.dataset.runId ?? "";
  var $ = (s) => document.querySelector(s);
  var err = (m) => {
    const e = $("#error");
    if (!e)
      return;
    e.hidden = !m;
    e.textContent = m || "";
  };
  var sending = false;
  var refreshVersion = 0;
  var replyAttachments = null;
  var drafts = new Map;
  async function post(path, body) {
    const res = await fetch(path, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(body)
    });
    if (!res.ok)
      throw new Error(await res.text());
  }
  function bind() {
    const resumeBtn = $("#resume");
    if (resumeBtn) {
      resumeBtn.onclick = async (event) => {
        const button = event.currentTarget;
        if (button.disabled)
          return;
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
    const retryBtn = $("#retry");
    if (retryBtn) {
      retryBtn.onclick = async (event) => {
        const button = event.currentTarget;
        if (button.disabled)
          return;
        button.disabled = true;
        err("");
        try {
          const res = await fetch(`/api/workflow-runs/${run}/retry`, {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: "{}"
          });
          if (!res.ok)
            throw new Error(await res.text());
          const data = await res.json();
          location.href = "/workflow-runs/" + data.id;
        } catch (e) {
          err(e instanceof Error ? e.message : String(e));
          button.disabled = false;
        }
      };
    }
    const startAnywayBtn = $("#start-anyway");
    if (startAnywayBtn) {
      startAnywayBtn.onclick = async (ev) => {
        if (!confirm("Start this run anyway despite its blocked dependency?"))
          return;
        const btn = ev.currentTarget;
        btn.disabled = true;
        try {
          await post(`/api/workflow-runs/${run}/start-anyway`, {});
          refresh(true);
        } catch (e) {
          err(e instanceof Error ? e.message : String(e));
          btn.disabled = false;
        }
      };
    }
    const startNowBtn = $("#start-now");
    if (startNowBtn) {
      startNowBtn.onclick = async (ev) => {
        const btn = ev.currentTarget;
        btn.disabled = true;
        try {
          await post(`/api/workflow-runs/${run}/start`, {});
          refresh(true);
        } catch (e) {
          err(e instanceof Error ? e.message : String(e));
          btn.disabled = false;
        }
      };
    }
    const cancelBtn = $("#cancel");
    if (cancelBtn) {
      cancelBtn.onclick = async () => {
        if (!confirm("Cancel this run? Its orchestrator is stopped; the worktree stays."))
          return;
        try {
          await post(`/api/workflow-runs/${run}/cancel`, {});
          refresh(true);
        } catch (e) {
          err(e instanceof Error ? e.message : String(e));
        }
      };
    }
    document.querySelectorAll("[data-withdraw-standing]").forEach((btn) => {
      btn.onclick = async () => {
        btn.disabled = true;
        try {
          await post(`/api/workflow-standing-inputs/${btn.dataset.withdrawStanding ?? ""}/withdraw`, {});
          refresh(true);
        } catch (e) {
          err(e instanceof Error ? e.message : String(e));
          btn.disabled = false;
        }
      };
    });
    document.querySelectorAll("[data-delete-secret]").forEach((btn) => {
      btn.onclick = async () => {
        if (!confirm("Delete this secret? Agents on the run's host can no longer fetch it."))
          return;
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
    const reply = $("#ask textarea:not([data-secret-id])");
    const send = $("#send");
    const approveBtn = $("#approve-signoff");
    const prefill = $("#ask-prefill");
    const dismissBtn = prefill?.querySelector("[data-dismiss-prefill]");
    if (prefill && dismissBtn) {
      dismissBtn.onclick = async () => {
        dismissBtn.disabled = true;
        err("");
        try {
          await post(`/api/workflow-prefills/${encodeURIComponent(dismissBtn.dataset.dismissPrefill ?? "")}/dismiss`, {});
          if (reply && reply.value === (prefill.dataset.prefillText ?? ""))
            reply.value = "";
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
        panel: $("#reply-attachments") ?? undefined
      });
    }
    reply.onkeydown = (e) => {
      if (e.key === "Enter" && (e.metaKey || e.ctrlKey) && !e.isComposing) {
        e.preventDefault();
        send.click();
      }
    };
    const secretInputs = () => [
      ...document.querySelectorAll("#ask [data-secret-id]")
    ];
    const hideSecretsConfirm = () => {
      const box = $("#secrets-confirm");
      if (box)
        box.hidden = true;
    };
    const storeBtn = $("#store-secrets");
    const storeApproveBtn = $("#store-secrets-approve");
    const submitReply = async (approve, withoutSecrets = false) => {
      if (sending)
        return;
      const raw = reply.value.trim();
      const hasFiles = Boolean(replyAttachments?.hasFiles());
      if (!approve && !raw && !hasFiles) {
        reply.focus();
        return;
      }
      const action = send.dataset.runAction ?? "reply";
      if (action === "reply" && !withoutSecrets && holdForSecrets(approve))
        return;
      hideSecretsConfirm();
      err("");
      const savedNote = $("#input-saved");
      if (savedNote)
        savedNote.hidden = true;
      sending = send.disabled = reply.readOnly = true;
      if (approveBtn)
        approveBtn.disabled = true;
      replyAttachments?.setDisabled(true);
      try {
        const text = replyAttachments ? await replyAttachments.prompt(raw) : raw;
        if (action === "follow-up") {
          const modelSel = $("#follow-up-model");
          const val = modelSel?.value ?? "";
          const slash = val.indexOf("/");
          const body = slash > 0 ? { text, provider: val.slice(0, slash), model: val.slice(slash + 1) } : { text };
          const res = await fetch(`/api/workflow-runs/${run}/follow-up`, {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify(body)
          });
          if (!res.ok)
            throw new Error(await res.text());
          const data = await res.json();
          location.href = "/workflow-runs/" + data.id;
          return;
        }
        const body = approve ? { text, approve: true } : { text };
        await post(`/api/workflow-runs/${run}/${action}`, body);
        reply.value = "";
        replyAttachments?.clear();
        if (action === "input" && savedNote)
          savedNote.hidden = false;
        await refresh(true);
      } catch (e) {
        err(e instanceof Error ? e.message : String(e));
      } finally {
        sending = send.disabled = reply.readOnly = false;
        if (approveBtn)
          approveBtn.disabled = false;
        replyAttachments?.setDisabled(false);
      }
    };
    send.onclick = () => void submitReply(false);
    if (approveBtn)
      approveBtn.onclick = () => void submitReply(true);
    const holdForSecrets = (approve) => {
      const inputs = secretInputs().filter((i) => !i.disabled);
      if (!inputs.length)
        return false;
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
      const store = box.querySelector("#secrets-confirm-store");
      const without = box.querySelector("#secrets-confirm-send");
      if (store) {
        store.textContent = inputs.length === 1 ? "Store secret" : "Store secrets";
        store.onclick = () => {
          hideSecretsConfirm();
          inputs[0]?.scrollIntoView?.({ block: "center" });
          inputs[0]?.focus();
        };
      }
      if (without)
        without.onclick = () => void submitReply(approve, true);
      box.hidden = false;
      store?.focus();
      return true;
    };
    document.querySelectorAll("[data-toggle-secret]").forEach((btn) => {
      btn.onclick = () => {
        const inp = document.getElementById(btn.dataset.toggleSecret ?? "");
        if (!inp)
          return;
        let show;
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
    const submitSecrets = async (approve) => {
      if (sending)
        return;
      const inputs = secretInputs();
      if (!inputs.length)
        return;
      hideSecretsConfirm();
      const secrets = [];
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
      if (savedNote)
        savedNote.hidden = true;
      sending = send.disabled = reply.readOnly = true;
      if (approveBtn)
        approveBtn.disabled = true;
      if (storeBtn)
        storeBtn.disabled = true;
      if (storeApproveBtn)
        storeApproveBtn.disabled = true;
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
        if (approveBtn)
          approveBtn.disabled = false;
        if (storeBtn)
          storeBtn.disabled = false;
        if (storeApproveBtn)
          storeApproveBtn.disabled = false;
        inputs.forEach((i) => {
          i.readOnly = false;
        });
        replyAttachments?.setDisabled(false);
      }
    };
    if (storeBtn)
      storeBtn.onclick = () => void submitSecrets(false);
    if (storeApproveBtn)
      storeApproveBtn.onclick = () => void submitSecrets(true);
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
        warn: (msg) => err(msg)
      });
    }
  }
  function keepOpen(cur, next) {
    const mine = cur.querySelectorAll("details");
    const theirs = next.querySelectorAll("details");
    if (mine.length !== theirs.length)
      return;
    mine.forEach((d, i) => {
      const n = theirs[i];
      if (n)
        n.open = d.open;
    });
  }
  async function refresh(all) {
    if (sending && !all)
      return;
    const version = ++refreshVersion;
    try {
      const res = await fetch(location.href, { cache: "no-store" });
      if (!res.ok)
        return;
      const next = new DOMParser().parseFromString(await res.text(), "text/html");
      if (version !== refreshVersion || sending && !all)
        return;
      globalThis.localTime?.scan(next);
      document.title = next.title;
      const reply = $("#ask textarea:not([data-secret-id])");
      const nextReply = next.getElementById("ask")?.querySelector("textarea:not([data-secret-id])");
      const listening = Boolean(reply && reply.classList.contains("listening"));
      const hasFiles = Boolean(replyAttachments?.hasFiles());
      const hasSecretInput = [
        ...document.querySelectorAll("#ask [data-secret-id]")
      ].some((i) => i.value || document.activeElement === i);
      const untouchedDraft = Boolean(reply && reply.value && reply.value === $("#ask-prefill")?.dataset.prefillText && document.activeElement !== reply);
      const writing = hasSecretInput || Boolean(reply && (reply.value && !untouchedDraft || hasFiles || document.activeElement === reply));
      const sameAsk = Boolean(reply && nextReply && reply.id === nextReply.id) && ($("#note")?.innerHTML ?? "") === (next.getElementById("note")?.innerHTML ?? "") && ($("#ask-prefill")?.outerHTML ?? "") === (next.getElementById("ask-prefill")?.outerHTML ?? "") && ($("#ask .card-head")?.innerHTML ?? "") === (next.querySelector("#ask .card-head")?.innerHTML ?? "");
      const keep = listening || hasSecretInput && !all || sameAsk && !all || reply?.id === nextReply?.id && writing && !all;
      for (const id of ["live", "run-side", "steps", "run-secrets"].concat(keep ? [] : ["ask"])) {
        const n = next.getElementById(id);
        const cur = document.getElementById(id);
        if (n && cur)
          keepOpen(cur, n);
        if (n && cur && n.innerHTML !== cur.innerHTML) {
          if (id === "ask") {
            if (reply)
              drafts.set(reply.id, untouchedDraft ? "" : reply.value);
            if (nextReply)
              nextReply.value = drafts.get(nextReply.id) || nextReply.value;
            replyAttachments?.clear();
            replyAttachments = null;
          }
          cur.replaceWith(n);
        }
      }
      bind();
    } catch {}
  }
  bind();
  var chat = null;
  var soon;
  var chatSection = $("#chat");
  if (chatSection && run && typeof EventSource !== "undefined") {
    chat = mountRunChat(chatSection, {
      run,
      onRunChange: () => {
        clearTimeout(soon);
        soon = setTimeout(() => void refresh(), 250);
      },
      formatTime: globalThis.localTime ? (d) => globalThis.localTime?.format("time", d) ?? "" : undefined
    });
  }
  var ticks = 0;
  setInterval(() => {
    ticks++;
    if (chat?.stream?.readyState === 1 && ticks % 5 !== 0)
      return;
    refresh();
  }, 4000);
})();
