// The bulk reply panel in Needs you on /workflows (section#bulk-reply): the human checks several
// waiting runs, edits each reply (an MCP client's drafted reply, or one shared reply copied in) and
// sends them with one POST /api/workflow-runs/replies. The server sends each through the run page's
// reply path; this shows each run's outcome on its row, so one refusal does not hide the others.

import type { BulkReplyItem, BulkReplyResponse } from "../api/types.gen";

const panelOf = (doc: Document): HTMLElement | null => doc.getElementById("bulk-reply");

// bulkReplyOpen says whether the panel is open, so the page's refresh leaves it alone.
export function bulkReplyOpen(doc: Document = document): boolean {
  const p = panelOf(doc);
  return !!p && !p.hidden;
}

const items = (panel: HTMLElement): HTMLElement[] => [...panel.querySelectorAll<HTMLElement>("[data-bulk-run]")];
const check = (item: HTMLElement): HTMLInputElement | null => item.querySelector<HTMLInputElement>("[data-bulk-check]");
const text = (item: HTMLElement): HTMLTextAreaElement | null => item.querySelector<HTMLTextAreaElement>("[data-bulk-text]");
const sent = (item: HTMLElement): boolean => item.classList.contains("sent");

function say(item: HTMLElement, msg: string, tone: "ok" | "warn" | ""): void {
  const out = item.querySelector<HTMLElement>("[data-bulk-result]");
  if (!out) return;
  out.textContent = msg;
  out.className = "bulk-result" + (tone ? " " + tone : "");
}

function status(panel: HTMLElement, msg: string): void {
  const out = panel.querySelector<HTMLElement>("[data-bulk-status]");
  if (out) out.textContent = msg;
}

function open(panel: HTMLElement, mode: string): void {
  for (const item of items(panel)) {
    const c = check(item);
    if (c && !sent(item)) c.checked = mode === "prefilled" && item.hasAttribute("data-prefilled");
  }
  panel.hidden = false;
  panel.scrollIntoView?.({ block: "start" });
  panel.querySelector<HTMLElement>("h3")?.focus?.();
}

const resultText: Record<string, string> = {
  sent: "Sent ✓",
  conflict: "Not sent: ",
  not_found: "Not sent: ",
  needs_individual: "Not sent: ",
  error: "Not sent: ",
};

async function send(panel: HTMLElement, button: HTMLButtonElement): Promise<void> {
  const picked = items(panel).filter((i) => !sent(i) && check(i)?.checked);
  if (picked.length === 0) {
    status(panel, "Check at least one run.");
    return;
  }
  const empty = picked.filter((i) => !(text(i)?.value ?? "").trim());
  for (const i of picked) say(i, "", "");
  if (empty.length > 0) {
    for (const i of empty) say(i, "Type a reply, or uncheck this run.", "warn");
    status(panel, empty.length === 1 ? "One checked run has no reply." : `${empty.length} checked runs have no reply.`);
    return;
  }
  const replies: BulkReplyItem[] = picked.map((i) => ({ runId: i.dataset.bulkRun ?? "", text: text(i)?.value ?? "" }));
  button.disabled = true;
  panel.setAttribute("aria-busy", "true");
  status(panel, `Sending ${replies.length}…`);
  try {
    const res = await fetch("/api/workflow-runs/replies", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ replies }),
    });
    if (!res.ok) {
      status(panel, "Nothing sent: " + (await res.text()).trim());
      return;
    }
    const body = (await res.json()) as BulkReplyResponse;
    let ok = 0;
    for (const r of body.results) {
      const item = picked.find((i) => i.dataset.bulkRun === r.runId);
      if (!item) continue;
      if (r.status === "sent") {
        ok++;
        item.classList.add("sent");
        const c = check(item);
        if (c) {
          c.checked = false;
          c.disabled = true;
        }
        const t = text(item);
        if (t) t.readOnly = true;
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

// wireBulkReply handles the panel's controls with one listener on doc, so they keep working when
// the page's refresh replaces Needs you. reload runs on Close after anything was sent.
export function wireBulkReply(doc: Document = document, reload: () => void = () => location.reload()): void {
  doc.addEventListener("click", (event) => {
    const target = event.target;
    if (!(target instanceof Element)) return;
    const panel = panelOf(doc);
    if (!panel) return;
    const opener = target.closest<HTMLElement>("[data-bulk-reply]");
    if (opener) {
      open(panel, opener.dataset.bulkReply ?? "");
      return;
    }
    if (!panel.contains(target)) return;
    if (target.closest("[data-bulk-all], [data-bulk-none]")) {
      const on = !!target.closest("[data-bulk-all]");
      for (const i of items(panel)) {
        const c = check(i);
        if (c && !sent(i)) c.checked = on;
      }
    } else if (target.closest("[data-bulk-apply]")) {
      const shared = panel.querySelector<HTMLTextAreaElement>("#bulk-shared-text")?.value ?? "";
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
      if (items(panel).some(sent)) reload();
    } else {
      const b = target.closest<HTMLButtonElement>("[data-bulk-send]");
      if (b && !b.disabled) void send(panel, b);
    }
  });
}
