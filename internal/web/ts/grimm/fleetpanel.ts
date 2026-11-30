// The Fleet tab on the page: it renders the session's runs, workers and manager from the stream's
// state and workflow_runs events, and files each thread update row and notice under the worker or
// run it is about. An update's subjects are read through /api/sql (grimm_update_subjects); the
// chat on a phone leaves those rows out (thread.ts chatShows).

import { $, sql, sqlText } from "./dom";
import { FleetTimeline } from "./fleet";
import { FleetView } from "./fleetview";
import { S } from "./state";
import type { GrimmHostRow, GrimmThreadItem, GrimmUpdateSubject, GrimmWorkflowItem } from "./types";

export const fleetTimeline = new FleetTimeline();
let fleetView: FleetView | null = null;
const fleetPending = new Map<string, GrimmThreadItem>();
let fleetFlushQueued = false;

export function fleetViewForTests(): FleetView | null {
  return fleetView;
}

export function renderFleet(): void {
  if (!fleetView) return;
  fleetView.render({
    session: S.session, workers: S.workers, runs: S.runs, quota: S.quota,
    hostReading: S.hostReading, events: fleetTimeline,
  });
}

export function fleetSetRuns(items: GrimmWorkflowItem[]): void {
  S.runs = items;
  renderFleet();
}

export function fleetTick(): void {
  if (fleetView) fleetView.tick();
}

async function fleetResolve(): Promise<void> {
  fleetFlushQueued = false;
  const batch = [...fleetPending.values()];
  fleetPending.clear();
  const ids = batch.map((it) => it.item_id).filter((id) => /^m[0-9]+$/.test(id));
  const bySubject = new Map<string, GrimmUpdateSubject[]>();
  let ok = true;
  if (ids.length && S.id) {
    try {
      const rows = await sql(`SELECT to_jsonb(u) FROM grimm_update_subjects u WHERE u.session_id = ${sqlText(S.id)} AND u.item_id IN (${ids.map(sqlText).join(",")}) ORDER BY u.wakeup_id`);
      for (const r of rows) {
        const sub = r[0] as GrimmUpdateSubject | null;
        if (!sub || !sub.item_id) continue;
        let list = bySubject.get(sub.item_id);
        if (!list) { list = []; bySubject.set(sub.item_id, list); }
        list.push(sub);
      }
    } catch (_) {
      ok = false; // file the summaries under the manager rather than lose them
    }
  }
  for (const it of batch) {
    const cur = S.items.get(it.item_id) || it;
    fleetTimeline.fileUpdate(cur, ok ? bySubject.get(it.item_id) || [] : []);
  }
  renderFleet();
}

// fleetThreadItems takes thread rows as they arrive: notices are filed at once, update rows once
// their subjects are read. A row already filed with the same body is skipped.
export function fleetThreadItems(items: readonly GrimmThreadItem[], _reset: boolean): void {
  let changed = false;
  for (const it of items) {
    if (it.kind !== "update" && it.kind !== "notice") continue;
    if (fleetTimeline.filedAs(it.item_id) === (it.body || "")) continue;
    if (it.kind === "notice") {
      fleetTimeline.fileNotice(it);
      changed = true;
    } else {
      fleetPending.set(it.item_id, it);
    }
  }
  if (fleetPending.size && !fleetFlushQueued) {
    fleetFlushQueued = true;
    queueMicrotask(() => { void fleetResolve(); });
  }
  if (changed) renderFleet();
}

export function bindFleet(onQuotaMore: () => void): void {
  const list = $("#g-fleet-list");
  if (!list) return;
  fleetView = new FleetView({
    list,
    hosts: $("#g-fleet-hosts"),
    quota: $("#g-fleet-quota"),
    count: $("#g-fleet-count"),
    empty: $("#g-fleet-empty"),
  });
  document.addEventListener("grimm:host-row", (e) => {
    const row = (e as CustomEvent<GrimmHostRow | null>).detail;
    if (!row || typeof row !== "object") return;
    S.hostReading = row;
    renderFleet();
  });
  $("#g-fleet-quota")?.addEventListener("click", (e) => {
    const target = e.target as Element | null;
    if (target && typeof target.closest === "function" && target.closest(".g-fl-q, .g-fl-qmore")) onQuotaMore();
  });
  renderFleet();
}
