// Worker trees, rolled up: a worker's descendants (archived ones too, from the parent links), their
// statuses, and the one line the Team panel's cards and the phone's Fleet rows show for a worker's
// place in its tree, as `ctl roster` writes it.

import type { GrimmWorker } from "./types";

// A subtree's statuses, rolled up: working (starting or running), idle, failed, archived, and how
// many of its workers need the human.
export interface TreeCounts { working: number; idle: number; failed: number; archived: number; attention: number }

export function countTree(ws: GrimmWorker[]): TreeCounts {
  const c: TreeCounts = { working: 0, idle: 0, failed: 0, archived: 0, attention: 0 };
  for (const w of ws) {
    if (w.status === "running" || w.status === "starting") c.working++;
    else if (w.status === "idle") c.idle++;
    else if (w.status === "archived") c.archived++;
    else c.failed++;
    if (w.requires_attention && w.status !== "archived") c.attention++;
  }
  return c;
}

// allDescendants are every worker below name, archived ones too, from the parent links.
export function allDescendants(name: string, all: readonly GrimmWorker[]): GrimmWorker[] {
  const out: GrimmWorker[] = [];
  const seen = new Set<string>([name]);
  const walk = (n: string): void => {
    for (const w of all) {
      if (w.parent === n && !seen.has(w.name)) { seen.add(w.name); out.push(w); walk(w.name); }
    }
  };
  walk(name);
  return out;
}

// treeLine is a worker's place in its tree among all (the session's workers), as `ctl roster` writes it: a hire budget as used and
// left, its subtree's live (working, idle, failed) and archived counts, and for an archived
// sub-worker the parent it was under. "" for a flat worker.
export function treeLine(w: GrimmWorker, all: readonly GrimmWorker[]): string {
  const parts: string[] = [];
  if (w.status === "archived" && w.parent) parts.push(`under ${w.parent}`);
  const left = w.hire_budget ?? 0;
  const granted = Math.max(w.hire_budget_granted ?? 0, left);
  if (granted > 0) parts.push(`budget ${granted - left}/${granted} used, ${left} left`);
  const below = allDescendants(w.name, all);
  if (below.length) {
    const c = countTree(below);
    const live = [c.working ? `${c.working} working` : "", c.idle ? `${c.idle} idle` : "", c.failed ? `${c.failed} failed` : ""].filter(Boolean);
    let text = `sub-workers: ${c.working + c.idle + c.failed} live${live.length ? ` (${live.join(", ")})` : ""}`;
    if (c.archived) text += `, ${c.archived} archived`;
    parts.push(text);
  }
  return parts.join(" · ");
}
