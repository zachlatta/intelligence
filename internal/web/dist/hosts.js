(() => {
  // internal/web/ts/hosts.ts
  document.getElementById("sign-out")?.addEventListener("click", async () => {
    await fetch("/api/session", { method: "DELETE" });
    location.href = "/login";
  });
  document.addEventListener("click", async (e) => {
    const target = e.target;
    if (!(target instanceof Element))
      return;
    const toggle = target.closest("button.admission-toggle");
    if (toggle) {
      const form = toggle.closest(".admission")?.querySelector("form.admission-form");
      if (form)
        form.hidden = !form.hidden;
      return;
    }
    const cancel = target.closest("button.admission-cancel");
    if (cancel) {
      const form = cancel.closest("form.admission-form");
      if (form)
        form.hidden = true;
      return;
    }
    const reset = target.closest("button.admission-reset");
    if (reset) {
      const host = reset.dataset.admissionReset ?? "";
      const status = reset.closest("form")?.querySelector(".admission-status");
      reset.disabled = true;
      try {
        const res = await fetch("/api/hosts/" + encodeURIComponent(host) + "/admission", { method: "DELETE" });
        if (!res.ok)
          throw new Error(await res.text());
        location.reload();
      } catch (err) {
        if (status) {
          status.className = "admission-status err";
          status.textContent = err instanceof Error ? err.message : String(err);
        }
        reset.disabled = false;
      }
    }
  });
  document.addEventListener("submit", async (e) => {
    const target = e.target;
    if (!(target instanceof Element))
      return;
    const form = target.closest("form.admission-form");
    if (!form)
      return;
    e.preventDefault();
    const host = form.dataset.admissionForm ?? "";
    const status = form.querySelector(".admission-status");
    const fieldVal = (name) => {
      const el = form.elements.namedItem(name);
      if (el instanceof HTMLInputElement || el instanceof HTMLTextAreaElement || el instanceof HTMLSelectElement) {
        return el.value.trim();
      }
      return "";
    };
    const optNum = (name) => {
      const raw = fieldVal(name);
      return raw === "" ? null : Number(raw);
    };
    const gib = optNum("reservedMemoryGiB");
    const body = {
      maxConcurrentRuns: optNum("maxConcurrentRuns"),
      cpuPct: optNum("cpuPct"),
      memPct: optNum("memPct"),
      memPeakPct: optNum("memPeakPct"),
      loadPerCpu: optNum("loadPerCpu"),
      reservedMemoryBytes: gib === null ? null : Math.round(gib * 1073741824),
      reservedCpus: optNum("reservedCpus"),
      note: fieldVal("note")
    };
    if (status) {
      status.className = "admission-status";
      status.textContent = "Saving…";
    }
    try {
      const res = await fetch("/api/hosts/" + encodeURIComponent(host) + "/admission", {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(body)
      });
      if (!res.ok)
        throw new Error(await res.text());
      location.reload();
    } catch (err) {
      if (status) {
        status.className = "admission-status err";
        status.textContent = err instanceof Error ? err.message : String(err);
      }
    }
  });
  setInterval(async () => {
    if (document.querySelector("button[data-archive][data-armed], button[data-archive]:disabled, form.admission-form:not([hidden])")) {
      return;
    }
    try {
      const res = await fetch(location.href, { cache: "no-store" });
      if (!res.ok)
        return;
      const next = new DOMParser().parseFromString(await res.text(), "text/html").getElementById("tree");
      const tree = document.getElementById("tree");
      if (!next || !tree)
        return;
      for (const d of next.querySelectorAll("details[id]")) {
        const cur = document.getElementById(d.id);
        if (cur instanceof HTMLDetailsElement)
          d.open = cur.open;
      }
      tree.replaceWith(next);
    } catch {}
  }, 15000);
})();
