// The workflow map: every unfinished run and pending proposal with its dependency edges, as an
// interactive graph (workflow_dag/view.ts). It mounts itself into any [data-workflow-dag] element,
// as on /workflows. State is read with read-only SQL
// (workflow_graph_nodes, workflow_graph_edges); the map changes nothing. data-dag-stream names the
// stream that wakes it the moment a run, proposal or dependency changes (it polls as a fallback),
// and data-dag-live-panel opens each clicked card's own live page beside it.

import { querySQLRows } from "./api/client";
import { openSSEStream } from "./api/sse";
import { mountDag, type DagController, type DagOptions } from "./workflow_dag/view";
import { STATE_META } from "./workflow_dag/model";

const COLLAPSE_KEY = "workflow-map-collapsed";

function autoMount(): void {
  for (const el of document.querySelectorAll<HTMLElement>("[data-workflow-dag]")) {
    if (el.dataset.dagMounted) continue;
    el.dataset.dagMounted = "1";
    const section = el.closest<HTMLElement>("section") || document.body;
    const count = section.querySelector<HTMLElement>("[data-dag-count]");
    const needs = section.querySelector<HTMLElement>("[data-dag-needs]");
    const toggle = section.querySelector<HTMLButtonElement>("[data-dag-toggle]");
    let ctl: DagController | null = null;
    const start = (): void => {
      if (ctl) return;
      ctl = mountDag(el, {
        pollMs: Number(el.dataset.dagPoll || 5000),
        expandable: el.dataset.dagExpandable !== "false",
        livePanel: el.dataset.dagLivePanel !== undefined,
        wake: el.dataset.dagStream && typeof EventSource !== "undefined" ? mapStream(el.dataset.dagStream) : undefined,
        onUpdate: (u) => {
          if (count) count.textContent = String(u.count);
          if (needs) {
            needs.hidden = u.needsYou === 0;
            needs.textContent = `${u.needsYou} need${u.needsYou === 1 ? "s" : ""} you`;
          }
        },
      });
    };
    if (toggle) {
      const set = (collapsed: boolean): void => {
        el.hidden = collapsed;
        toggle.setAttribute("aria-expanded", String(!collapsed));
        toggle.textContent = collapsed ? "Show map" : "Hide map";
        try { localStorage.setItem(COLLAPSE_KEY, collapsed ? "1" : ""); } catch { /* private mode */ }
        if (!collapsed) { start(); setTimeout(() => ctl?.fit(false), 0); }
      };
      let collapsed = false;
      try { collapsed = localStorage.getItem(COLLAPSE_KEY) === "1"; } catch { /* private mode */ }
      toggle.addEventListener("click", () => set(!el.hidden));
      set(collapsed);
      if (collapsed) {
        // Keep the count current while the map is folded away.
        void fetchCount(count, needs);
      }
    } else {
      start();
    }
  }
}

// mapStream follows the map stream: `ready` once it listens (and again after each reconnect), then
// `changed` whenever the map may have. Neither carries state; each asks for a fresh SQL read.
function mapStream(url: string): NonNullable<DagOptions["wake"]> {
  return (onWake, onLive) => {
    const s = openSSEStream<{ ready: Record<string, never>; changed: Record<string, never> }>(url, {
      events: ["ready", "changed"],
      on: {
        ready: () => onLive(true),
        changed: () => onWake(),
      },
      onError: () => onLive(false),
    });
    return { close: () => s.close() };
  };
}

async function fetchCount(count: HTMLElement | null, needs: HTMLElement | null): Promise<void> {
  try {
    const rows = await querySQLRows("SELECT state FROM workflow_graph_nodes", { limit: 2000 });
    if (count) count.textContent = String(rows.length);
    const n = rows.filter((row) => STATE_META[String(row[0]) as keyof typeof STATE_META]?.legend === "Needs you").length;
    if (needs) { needs.hidden = n === 0; needs.textContent = `${n} need${n === 1 ? "s" : ""} you`; }
  } catch { /* the badge stays as it was */ }
}

if (document.readyState === "loading") document.addEventListener("DOMContentLoaded", autoMount);
else autoMount();
