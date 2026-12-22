// Live Goal Strip and Workspace Drawer Goals tab for /bots/{slug}.
// Reads bot_goals and bot_goal_events through read-only /api/sql (and SSE BotStreamState.activeGoal);
// mutates through POST /api/bots/{id}/goals*.

import { fetchJSON, querySQLRows } from "../api/client";
import type { BotGoal, BotStreamGoal, BotStreamState } from "../api/types.gen";
import { goalEventsQuery, goalsQuery } from "./logic";

type Say = (text: string, warn?: boolean) => void;

const OPEN_STATUSES = new Set(["queued", "active", "auditing", "needs_input", "paused"]);

interface GoalView {
  id: string;
  botId: string;
  threadId: string;
  title: string;
  objective: string;
  criteria: string;
  status: string;
  createdBy: string;
  roundCount: number;
  maxRounds: number;
  stallCount: number;
  stallLimit: number;
  auditDone: boolean;
  tokensUsed: number;
  elapsedMs: number;
  lastProgress: string;
  blockedReason: string;
  pauseReason: string;
  auditSummary: string;
}

interface GoalEventView {
  id: number;
  round: number;
  kind: string;
  decision: string;
  madeProgress: boolean;
  reason: string;
  summary: string;
}

function asString(v: unknown): string {
  return v == null ? "" : String(v);
}

function asNumber(v: unknown): number {
  const n = Number(v ?? 0);
  return Number.isFinite(n) ? n : 0;
}

function rowToGoal(row: unknown[]): GoalView {
  return {
    id: asString(row[0]),
    botId: asString(row[1]),
    threadId: asString(row[2]),
    title: asString(row[3]),
    objective: asString(row[4]),
    criteria: asString(row[5]),
    status: asString(row[6]),
    createdBy: asString(row[7]),
    roundCount: asNumber(row[8]),
    maxRounds: asNumber(row[9]),
    stallCount: asNumber(row[10]),
    stallLimit: asNumber(row[11]),
    auditDone: Boolean(row[12]),
    tokensUsed: asNumber(row[13]),
    elapsedMs: asNumber(row[14]),
    lastProgress: asString(row[15]),
    blockedReason: asString(row[16]),
    pauseReason: asString(row[17]),
    auditSummary: asString(row[18]),
  };
}

function rowToGoalEvent(row: unknown[]): GoalEventView {
  return {
    id: asNumber(row[0]),
    round: asNumber(row[1]),
    kind: asString(row[2]),
    decision: asString(row[3]),
    madeProgress: Boolean(row[4]),
    reason: asString(row[5]),
    summary: asString(row[6]),
  };
}

function formatDuration(ms: number): string {
  if (!ms || ms < 1000) return "0s";
  const sec = Math.floor(ms / 1000);
  if (sec < 60) return `${sec}s`;
  const min = Math.floor(sec / 60);
  if (min < 60) return `${min}m`;
  return `${Math.floor(min / 60)}h${min % 60}m`;
}

function formatTokens(n: number): string {
  if (!n || n < 1000) return String(n || 0);
  if (n < 1_000_000) return `${(n / 1000).toFixed(1)}k`;
  return `${(n / 1_000_000).toFixed(1)}M`;
}

function statusLabel(st: string): string {
  switch (st) {
    case "active":
      return "Working";
    case "auditing":
      return "Auditing";
    case "needs_input":
      return "Needs input";
    case "queued":
      return "Queued";
    case "paused":
      return "Paused";
    case "completed":
      return "Completed";
    case "canceled":
      return "Canceled";
    default:
      return st;
  }
}

function creatorLabel(c: string): string {
  switch (c) {
    case "owner":
      return "You";
    case "bot":
      return "Self-assigned";
    case "routine":
      return "Routine";
    case "delegate":
      return "Delegated";
    default:
      return c;
  }
}

function goalStats(g: Pick<GoalView, "roundCount" | "maxRounds" | "elapsedMs" | "tokensUsed">): string {
  const parts = [`Round ${g.roundCount}/${g.maxRounds}`, formatDuration(g.elapsedMs)];
  if (g.tokensUsed > 0) parts.push(`${formatTokens(g.tokensUsed)} tok`);
  return parts.join(" · ");
}

/** renderGoalStrip updates the slim live Goal Strip beneath the chat header from SSE state. */
export function renderGoalStrip(root: HTMLElement, state: BotStreamState): void {
  const strip = root.querySelector<HTMLElement>("#bot-goal-strip");
  const countEl = root.querySelector<HTMLElement>("[data-goals-count]");
  if (countEl) {
    if (state.openGoals > 0) {
      countEl.textContent = String(state.openGoals);
      countEl.hidden = false;
    } else {
      countEl.textContent = "";
      countEl.hidden = true;
    }
  }
  if (!strip) return;
  const g: BotStreamGoal | null | undefined = state.activeGoal;
  if (!g) {
    strip.hidden = true;
    delete strip.dataset.goalId;
    delete strip.dataset.goalStatus;
    return;
  }
  strip.hidden = false;
  strip.dataset.goalId = g.id;
  strip.dataset.goalStatus = g.status;
  strip.classList.toggle("is-needs-input", g.status === "needs_input");
  const dot = strip.querySelector<HTMLElement>("[data-goal-strip-dot]");
  if (dot) dot.className = `goal-dot ${g.status}`;
  const st = strip.querySelector<HTMLElement>("[data-goal-strip-status]");
  if (st) st.textContent = statusLabel(g.status);
  const title = strip.querySelector<HTMLElement>("[data-goal-strip-title]");
  if (title) title.textContent = g.title;
  const meta = strip.querySelector<HTMLElement>("[data-goal-strip-meta]");
  if (meta) {
    meta.textContent = g.status === "needs_input" && g.blockedReason ? g.blockedReason : goalStats(g);
  }
  const btn = strip.querySelector<HTMLButtonElement>("[data-goal-strip-action]");
  if (btn) btn.textContent = g.status === "needs_input" ? "Resume" : "Pause";
}

function buildGoalCard(g: GoalView, open: boolean, slug: string): HTMLElement {
  const art = document.createElement("article");
  art.className = "goal-card";
  art.dataset.goalCard = g.id;

  const head = document.createElement("div");
  head.className = "goal-card-head";
  const h3 = document.createElement("h3");
  h3.className = "goal-card-title";
  const link = document.createElement("a");
  link.href = `/bots/${encodeURIComponent(slug)}?thread=${encodeURIComponent(g.threadId)}`;
  link.dataset.goalThread = "";
  link.title = "Open the goal's thread";
  link.textContent = g.title;
  h3.append(link);
  const shortId = document.createElement("span");
  shortId.className = "meta mono";
  shortId.textContent = g.id.slice(0, 8);
  head.append(h3, shortId);

  const badges = document.createElement("div");
  badges.className = "goal-badges";
  const stBadge = document.createElement("span");
  stBadge.className = `goal-badge ${g.status}`;
  stBadge.textContent = statusLabel(g.status);
  const crBadge = document.createElement("span");
  crBadge.className = "goal-badge";
  crBadge.textContent = creatorLabel(g.createdBy);
  badges.append(stBadge, crBadge);

  const stats = document.createElement("div");
  stats.className = "goal-stats";
  stats.textContent = goalStats(g);

  art.append(head, badges, stats);

  const addSection = (label: string, text: string): void => {
    if (!text) return;
    const sec = document.createElement("div");
    sec.className = "goal-section";
    const strong = document.createElement("strong");
    strong.textContent = label;
    sec.append(strong, document.createTextNode(text));
    art.append(sec);
  };

  if (open) {
    addSection("Objective", g.objective);
    addSection("Verifiable criteria", g.criteria);
    if (g.blockedReason) addSection("Needs input", g.blockedReason);
    else addSection("Latest progress", g.lastProgress);

    const acts = document.createElement("div");
    acts.className = "goal-acts";
    const addBtn = (op: string, label: string): void => {
      const b = document.createElement("button");
      b.type = "button";
      b.className = "btn sm";
      b.dataset.goalOp = op;
      b.dataset.goalId = g.id;
      b.textContent = label;
      acts.append(b);
    };
    if (g.status === "active" || g.status === "auditing" || g.status === "queued") addBtn("pause", "Pause");
    if (g.status === "paused" || g.status === "needs_input" || g.status === "queued") addBtn("resume", "Resume");
    addBtn("cancel", "Cancel");
    art.append(acts);
  } else {
    if (g.auditSummary) addSection("Audit summary", g.auditSummary);
    else addSection("Last progress", g.lastProgress);
  }

  const timeline = document.createElement("details");
  timeline.className = "goal-timeline";
  timeline.dataset.goalTimeline = g.id;
  const sum = document.createElement("summary");
  sum.textContent = "Activity timeline";
  const ul = document.createElement("ul");
  ul.className = "goal-events";
  ul.dataset.goalEvents = "";
  timeline.append(sum, ul);
  art.append(timeline);

  return art;
}

/** mountGoals wires the Goal Strip actions and Workspace Drawer Goals tab. */
export function mountGoals(root: HTMLElement, botId: string, say: Say): { refresh(): Promise<void> } {
  const base = `/api/bots/${encodeURIComponent(botId)}/goals`;
  const slug = root.dataset.botSlug ?? botId;
  const listEl = root.querySelector<HTMLElement>("#bot-goals-list");
  const strip = root.querySelector<HTMLElement>("#bot-goal-strip");

  const runAction = async (goalId: string, op: string): Promise<void> => {
    try {
      await fetchJSON("POST", `${base}/${encodeURIComponent(goalId)}/${op}`, {});
      say(`Goal ${op}d.`);
      await refresh();
    } catch (err) {
      say(err instanceof Error ? err.message : String(err), true);
    }
  };

  const refresh = async (): Promise<void> => {
    if (!listEl) return;
    try {
      const rows = await querySQLRows(goalsQuery(botId), { limit: 50 });
      const goals = rows.map(rowToGoal);
      const open = goals.filter((g) => OPEN_STATUSES.has(g.status));
      const history = goals.filter((g) => !OPEN_STATUSES.has(g.status));
      listEl.replaceChildren();
      if (open.length === 0) {
        const p = document.createElement("p");
        p.className = "meta";
        p.textContent = "No open goals yet. Type /goal <objective> in chat or use + New goal above.";
        listEl.append(p);
      } else {
        for (const g of open) listEl.append(buildGoalCard(g, true, slug));
      }
      if (history.length > 0) {
        const det = document.createElement("details");
        det.className = "goal-history";
        const sum = document.createElement("summary");
        sum.textContent = `Completed & canceled (${history.length})`;
        det.append(sum);
        for (const g of history) det.append(buildGoalCard(g, false, slug));
        listEl.append(det);
      }
    } catch (err) {
      say(err instanceof Error ? err.message : String(err), true);
    }
  };

  // Strip 1-click Pause / Resume button.
  strip?.querySelector<HTMLButtonElement>("[data-goal-strip-action]")?.addEventListener("click", () => {
    const id = strip.dataset.goalId ?? "";
    if (!id) return;
    const op = strip.dataset.goalStatus === "needs_input" ? "resume" : "pause";
    void runAction(id, op);
  });

  // Drawer + New goal form.
  const form = root.querySelector<HTMLFormElement>("[data-goal-form]");
  form?.addEventListener("submit", async (e) => {
    e.preventDefault();
    const fd = new FormData(form);
    const objective = String(fd.get("objective") ?? "").trim();
    if (!objective) return;
    const title = String(fd.get("title") ?? "").trim();
    const criteria = String(fd.get("criteria") ?? "").trim();
    try {
      await fetchJSON<BotGoal>("POST", base, { objective, title, criteria });
      form.reset();
      const details = form.closest("details");
      if (details) details.open = false;
      say("Goal created: it works in a thread of its own.");
      await refresh();
    } catch (err) {
      say(err instanceof Error ? err.message : String(err), true);
    }
  });

  // Delegate Pause / Resume / Cancel clicks and timeline expansion inside #bot-goals-list.
  listEl?.addEventListener("click", (e) => {
    const btn = (e.target as HTMLElement | null)?.closest<HTMLButtonElement>("[data-goal-op]");
    if (!btn) return;
    const id = btn.dataset.goalId ?? "";
    const op = btn.dataset.goalOp ?? "";
    if (id && (op === "pause" || op === "resume" || op === "cancel")) {
      void runAction(id, op);
    }
  });

  listEl?.addEventListener(
    "toggle",
    (e) => {
      const det = e.target;
      if (!(det instanceof HTMLDetailsElement) || !det.open) return;
      const goalId = det.dataset.goalTimeline;
      if (!goalId || det.dataset.loaded === "1") return;
      det.dataset.loaded = "1";
      const ul = det.querySelector<HTMLUListElement>("[data-goal-events]");
      if (!ul) return;
      ul.innerHTML = '<li class="meta">Loading…</li>';
      void querySQLRows(goalEventsQuery(goalId), { limit: 30 })
        .then((rows) => {
          ul.replaceChildren();
          const events = rows.map(rowToGoalEvent);
          if (events.length === 0) {
            const li = document.createElement("li");
            li.className = "meta";
            li.textContent = "No events yet.";
            ul.append(li);
            return;
          }
          for (const ev of events.slice(0, 20)) {
            const li = document.createElement("li");
            const k = document.createElement("span");
            k.className = "goal-ev-kind";
            k.textContent = ev.round > 0 ? `R${ev.round} ${ev.kind}` : ev.kind;
            const s = document.createElement("span");
            s.textContent = ev.summary || ev.reason || ev.decision;
            li.append(k, s);
            ul.append(li);
          }
        })
        .catch(() => {
          ul.innerHTML = '<li class="meta">Could not load events.</li>';
        });
    },
    true,
  );

  // Refresh when the Goals tab is clicked.
  root.querySelector<HTMLButtonElement>('[data-tab="goals"]')?.addEventListener("click", () => {
    void refresh();
  });

  return { refresh };
}
