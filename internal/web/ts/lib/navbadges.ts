// Every signed-in page's menu shows the pending proposals and the bots with unread messages
// (bot_status.unread_count, README: Bots), or, when anything waits on the owner (needs_you, README:
// Needs you), how many things do. Each is read through the account's own /api/sql.

export const PROPOSALS_QUERY = "SELECT count(*) FROM needs_you WHERE kind = 'proposal'";
export const BOTS_UNREAD_QUERY = "SELECT count(*) FROM bot_status WHERE deleted_at IS NULL AND unread_count > 0";
export const NEEDS_YOU_QUERY = "SELECT (SELECT count(*) FROM needs_you WHERE NOT older) + (SELECT count(*) FROM workflow_schedules WHERE (status='pending_approval' OR status='paused' AND approved_at IS NULL OR pending_model IS NOT NULL OR pending_host IS NOT NULL) AND updated_at >= now()-interval '7 days') + (SELECT count(*) FROM pending_review_requests WHERE asked_at >= now()-interval '7 days')";

/** A count whose connection was lost is asked for again after each of these (ms): a phone that changes networks drops it. */
const AGAIN_MS = [500, 1000, 2000];

interface SQLResponse {
  rows?: unknown[][];
}

async function count(fetchFn: typeof fetch, query: string, again: number[]): Promise<number | null> {
  try {
    const r = await fetchFn("/api/sql?q=" + encodeURIComponent(query));
    if (!r.ok) return null;
    const data = (await r.json()) as SQLResponse;
    return Number(data.rows?.[0]?.[0] || 0);
  } catch {
    const [ms, ...rest] = again;
    if (ms === undefined) return null;
    await new Promise((done) => setTimeout(done, ms));
    return count(fetchFn, query, rest);
  }
}

function show(menuCount: string, switcher: string, n: number, title: (n: number) => string, aria: (n: number) => string): void {
  const badge = document.getElementById(menuCount);
  if (badge) {
    badge.textContent = n ? " (" + n + ")" : "";
    badge.parentElement?.setAttribute("aria-label", aria(n));
  }
  const sw = document.getElementById(switcher);
  if (sw) {
    sw.textContent = n ? String(n) : "";
    sw.title = n ? title(n) : "";
    sw.hidden = !n;
  }
}

function showBots(needs: number, unread: number): void {
  if (needs) {
    show("bots-unread", "nav-sw-bots", needs, (n) => n + " " + (n === 1 ? "thing needs" : "things need") + " you",
      (n) => "Bots, " + n + " " + (n === 1 ? "needs" : "need") + " you");
  } else {
    show("bots-unread", "nav-sw-bots", unread, (n) => n + " " + (n === 1 ? "bot" : "bots") + " with unread messages",
      (n) => "Bots, " + n + " with unread messages");
  }
}

/** followBotsBadge shows what a live page knows of its bots; no read of showNavBadges replaces it from then on. */
export function followBotsBadge(needs: number, unread: number): void {
  document.getElementById("nav-sw-bots")?.setAttribute("data-live", "");
  showBots(needs, unread);
}

/** showNavBadges fills the menu's proposal and bot counts; a failed read leaves them as they are. */
export async function showNavBadges(fetchFn: typeof fetch = fetch, again = AGAIN_MS): Promise<void> {
  const read = (query: string): Promise<number | null> => count(fetchFn, query, again);
  const [proposals, bots, needs] = await Promise.all([read(PROPOSALS_QUERY), read(BOTS_UNREAD_QUERY), read(NEEDS_YOU_QUERY)]);
  if (proposals !== null) {
    show("proposals-count", "nav-sw-proposals", proposals, (n) => n + " pending " + (n === 1 ? "proposal" : "proposals"),
      (n) => "Proposals, " + n + " pending");
  }
  if (document.getElementById("nav-sw-bots")?.hasAttribute("data-live")) return;
  if (needs !== null && (needs || bots !== null)) showBots(needs, bots ?? 0);
}
