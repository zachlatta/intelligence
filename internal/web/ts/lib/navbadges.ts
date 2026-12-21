// Every signed-in page's menu shows the pending proposals and the bots with unread messages
// (bot_status.unread_count, README: Bots), each read through the account's own /api/sql.

export const PROPOSALS_QUERY = "SELECT count(*) FROM workflow_proposal_status WHERE effective_status='pending'";
export const BOTS_UNREAD_QUERY = "SELECT count(*) FROM bot_status WHERE deleted_at IS NULL AND unread_count > 0";

interface SQLResponse {
  rows?: unknown[][];
}

async function count(fetchFn: typeof fetch, query: string): Promise<number | null> {
  try {
    const r = await fetchFn("/api/sql?q=" + encodeURIComponent(query));
    if (!r.ok) return null;
    const data = (await r.json()) as SQLResponse;
    return Number(data.rows?.[0]?.[0] || 0);
  } catch {
    return null;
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

/** showNavBadges fills the menu's proposal and unread-bot counts; a failed read leaves them as they are. */
export async function showNavBadges(fetchFn: typeof fetch = fetch): Promise<void> {
  const [proposals, bots] = await Promise.all([count(fetchFn, PROPOSALS_QUERY), count(fetchFn, BOTS_UNREAD_QUERY)]);
  if (proposals !== null) {
    show("proposals-count", "nav-sw-proposals", proposals, (n) => n + " pending " + (n === 1 ? "proposal" : "proposals"),
      (n) => "Proposals, " + n + " pending");
  }
  if (bots !== null) {
    show("bots-unread", "nav-sw-bots", bots, (n) => n + " " + (n === 1 ? "bot" : "bots") + " with unread messages",
      (n) => "Bots, " + n + " with unread messages");
  }
}
