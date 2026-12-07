(() => {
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
    const submitReply = async (approve) => {
      if (sending)
        return;
      const raw = reply.value.trim();
      const hasFiles = Boolean(replyAttachments?.hasFiles());
      if (!approve && !raw && !hasFiles) {
        reply.focus();
        return;
      }
      const action = send.dataset.runAction ?? "reply";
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
    const secretInputs = () => [
      ...document.querySelectorAll("#ask [data-secret-id]")
    ];
    const storeBtn = $("#store-secrets");
    const storeApproveBtn = $("#store-secrets-approve");
    const submitSecrets = async (approve) => {
      if (sending)
        return;
      const inputs = secretInputs();
      if (!inputs.length)
        return;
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
      for (const id of ["live", "steps", "run-secrets"].concat(keep ? [] : ["ask"])) {
        const n = next.getElementById(id);
        const cur = document.getElementById(id);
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
  setInterval(() => void refresh(), 4000);
})();
