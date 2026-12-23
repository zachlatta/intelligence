// Hosts page (/hosts): the live Devboxes section, sign-out, per-host admission overrides, and live
// tree refresh.

import { mountDevboxWork } from "./hosts/devbox_work";
import { mountDevboxes } from "./hosts/devboxes";
import { clearOfflineData } from "./lib/offline_clear";

const devboxes = document.getElementById("devboxes");
if (devboxes) {
  mountDevboxes(devboxes);
  mountDevboxWork(devboxes);
  // The section is hidden until its first event, so a link to /hosts#devboxes (the hard-cap
  // warning, the ephemeral badge) scrolls to it once it shows.
  if (location.hash === "#devboxes") {
    const seen = new MutationObserver(() => {
      if (!devboxes.hidden) {
        seen.disconnect();
        devboxes.scrollIntoView({ block: "start" });
      }
    });
    seen.observe(devboxes, { attributes: true, attributeFilter: ["hidden"] });
  }
}

document.getElementById("sign-out")?.addEventListener("click", async () => {
  await fetch("/api/session", { method: "DELETE" });
  await clearOfflineData();
  location.href = "/login";
});

// Per-host admission override controls (calls PUT/DELETE /api/hosts/{host}/admission).
document.addEventListener("click", async (e) => {
  const target = e.target;
  if (!(target instanceof Element)) return;

  const toggle = target.closest<HTMLButtonElement>("button.admission-toggle");
  if (toggle) {
    const form = toggle.closest(".admission")?.querySelector<HTMLFormElement>("form.admission-form");
    if (form) form.hidden = !form.hidden;
    return;
  }

  const cancel = target.closest<HTMLButtonElement>("button.admission-cancel");
  if (cancel) {
    const form = cancel.closest<HTMLFormElement>("form.admission-form");
    if (form) form.hidden = true;
    return;
  }

  const reset = target.closest<HTMLButtonElement>("button.admission-reset");
  if (reset) {
    const host = reset.dataset.admissionReset ?? "";
    const status = reset.closest("form")?.querySelector<HTMLElement>(".admission-status");
    reset.disabled = true;
    try {
      const res = await fetch("/api/hosts/" + encodeURIComponent(host) + "/admission", { method: "DELETE" });
      if (!res.ok) throw new Error(await res.text());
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
  if (!(target instanceof Element)) return;
  const form = target.closest<HTMLFormElement>("form.admission-form");
  if (!form) return;
  e.preventDefault();
  const host = form.dataset.admissionForm ?? "";
  const status = form.querySelector<HTMLElement>(".admission-status");
  const fieldVal = (name: string): string => {
    const el = form.elements.namedItem(name);
    if (el instanceof HTMLInputElement || el instanceof HTMLTextAreaElement || el instanceof HTMLSelectElement) {
      return el.value.trim();
    }
    return "";
  };
  const optNum = (name: string): number | null => {
    const raw = fieldVal(name);
    return raw === "" ? null : Number(raw);
  };
  const gib = optNum("reservedMemoryGiB");
  const minDiskGiB = optNum("minDiskFreeGiB");
  const body = {
    maxConcurrentRuns: optNum("maxConcurrentRuns"),
    cpuPct: optNum("cpuPct"),
    memPct: optNum("memPct"),
    memPeakPct: optNum("memPeakPct"),
    loadPerCpu: optNum("loadPerCpu"),
    reservedMemoryBytes: gib === null ? null : Math.round(gib * 1073741824),
    reservedCpus: optNum("reservedCpus"),
    minDiskFreeBytes: minDiskGiB === null ? null : Math.round(minDiskGiB * 1073741824),
    note: fieldVal("note"),
  };
  if (status) {
    status.className = "admission-status";
    status.textContent = "Saving…";
  }
  try {
    const res = await fetch("/api/hosts/" + encodeURIComponent(host) + "/admission", {
      method: "PUT",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(body),
    });
    if (!res.ok) throw new Error(await res.text());
    location.reload();
  } catch (err) {
    if (status) {
      status.className = "admission-status err";
      status.textContent = err instanceof Error ? err.message : String(err);
    }
  }
});

// Refresh the tree in place every 15 seconds, keeping whatever the reader opened or closed.
setInterval(async () => {
  if (
    document.querySelector(
      "button[data-archive][data-armed], button[data-archive]:disabled, form.admission-form:not([hidden])",
    )
  ) {
    return; // an archive or admission edit in hand
  }
  try {
    const res = await fetch(location.href, { cache: "no-store" });
    if (!res.ok) return;
    const next = new DOMParser().parseFromString(await res.text(), "text/html").getElementById("tree");
    const tree = document.getElementById("tree");
    if (!next || !tree) return;
    for (const d of next.querySelectorAll<HTMLDetailsElement>("details[id]")) {
      const cur = document.getElementById(d.id);
      if (cur instanceof HTMLDetailsElement) d.open = cur.open;
    }
    tree.replaceWith(next);
  } catch {
    // ignore transient refresh failures
  }
}, 15000);
