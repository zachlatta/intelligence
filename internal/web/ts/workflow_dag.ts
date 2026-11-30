// The workflow map: every unfinished run and pending proposal with its dependency edges, as an
// interactive graph (workflow_dag/view.ts). It publishes window.workflowDag for Grimm and mounts
// itself into any [data-workflow-dag] element, as on /workflows. State is read with read-only SQL
// (workflow_graph_nodes, workflow_graph_edges); the map changes nothing.

import { mountDag, type DagController } from "./workflow_dag/view";
import { STATE_META } from "./workflow_dag/model";

export interface WorkflowDagAPI {
  mount: typeof mountDag;
}

window.workflowDag = { mount: mountDag };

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

async function fetchCount(count: HTMLElement | null, needs: HTMLElement | null): Promise<void> {
  try {
    const r = await fetch("/api/sql", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ query: "SELECT state FROM workflow_graph_nodes", limit: 2000 }),
    });
    const data = (await r.json()) as { rows?: unknown[][] };
    const rows = data.rows || [];
    if (count) count.textContent = String(rows.length);
    const n = rows.filter((row) => STATE_META[String(row[0]) as keyof typeof STATE_META]?.legend === "Needs you").length;
    if (needs) { needs.hidden = n === 0; needs.textContent = `${n} need${n === 1 ? "s" : ""} you`; }
  } catch { /* the badge stays as it was */ }
}

if (document.readyState === "loading") document.addEventListener("DOMContentLoaded", autoMount);
else autoMount();
