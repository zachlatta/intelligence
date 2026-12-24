(() => {
  // internal/web/ts/lib/navbadges.ts
  var PROPOSALS_QUERY = "SELECT count(*) FROM workflow_proposal_status WHERE effective_status='pending'";
  var BOTS_UNREAD_QUERY = "SELECT count(*) FROM bot_status WHERE deleted_at IS NULL AND unread_count > 0";
  var NEEDS_YOU_QUERY = "SELECT count(*) FROM needs_you WHERE NOT older";
  var AGAIN_MS = [500, 1000, 2000];
  async function count(fetchFn, query, again) {
    try {
      const r = await fetchFn("/api/sql?q=" + encodeURIComponent(query));
      if (!r.ok)
        return null;
      const data = await r.json();
      return Number(data.rows?.[0]?.[0] || 0);
    } catch {
      const [ms, ...rest] = again;
      if (ms === undefined)
        return null;
      await new Promise((done) => setTimeout(done, ms));
      return count(fetchFn, query, rest);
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
  function showBots(needs, unread) {
    if (needs) {
      show("bots-unread", "nav-sw-bots", needs, (n) => n + " " + (n === 1 ? "thing needs" : "things need") + " you", (n) => "Bots, " + n + " " + (n === 1 ? "needs" : "need") + " you");
    } else {
      show("bots-unread", "nav-sw-bots", unread, (n) => n + " " + (n === 1 ? "bot" : "bots") + " with unread messages", (n) => "Bots, " + n + " with unread messages");
    }
  }
  async function showNavBadges(fetchFn = fetch, again = AGAIN_MS) {
    const read = (query) => count(fetchFn, query, again);
    const [proposals, bots, needs] = await Promise.all([read(PROPOSALS_QUERY), read(BOTS_UNREAD_QUERY), read(NEEDS_YOU_QUERY)]);
    if (proposals !== null) {
      show("proposals-count", "nav-sw-proposals", proposals, (n) => n + " pending " + (n === 1 ? "proposal" : "proposals"), (n) => "Proposals, " + n + " pending");
    }
    if (document.getElementById("nav-sw-bots")?.hasAttribute("data-live"))
      return;
    if (needs !== null && (needs || bots !== null))
      showBots(needs, bots ?? 0);
  }

  // internal/web/ts/proposalsbadge.ts
  showNavBadges();
})();
