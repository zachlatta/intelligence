(() => {
  // internal/web/ts/lib/navbadges.ts
  var PROPOSALS_QUERY = "SELECT count(*) FROM workflow_proposal_status WHERE effective_status='pending'";
  var BOTS_UNREAD_QUERY = "SELECT count(*) FROM bot_status WHERE deleted_at IS NULL AND unread_count > 0";
  async function count(fetchFn, query) {
    try {
      const r = await fetchFn("/api/sql?q=" + encodeURIComponent(query));
      if (!r.ok)
        return null;
      const data = await r.json();
      return Number(data.rows?.[0]?.[0] || 0);
    } catch {
      return null;
    }
  }
  function show(menuCount, switcher, n, title, aria) {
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
  async function showNavBadges(fetchFn = fetch) {
    const [proposals, bots] = await Promise.all([count(fetchFn, PROPOSALS_QUERY), count(fetchFn, BOTS_UNREAD_QUERY)]);
    if (proposals !== null) {
      show("proposals-count", "nav-sw-proposals", proposals, (n) => n + " pending " + (n === 1 ? "proposal" : "proposals"), (n) => "Proposals, " + n + " pending");
    }
    if (bots !== null) {
      show("bots-unread", "nav-sw-bots", bots, (n) => n + " " + (n === 1 ? "bot" : "bots") + " with unread messages", (n) => "Bots, " + n + " with unread messages");
    }
  }

  // internal/web/ts/proposalsbadge.ts
  showNavBadges();
})();
