// Every page reads its pending proposal count through the same account-scoped SQL API.

interface SQLResponse {
  rows?: unknown[][];
}

fetch("/api/sql?q=" + encodeURIComponent("SELECT count(*) FROM workflow_proposal_status WHERE effective_status='pending'"))
  .then((r) => (r.ok ? (r.json() as Promise<SQLResponse>) : null))
  .then((data) => {
    if (!data) return;
    const count = Number(data.rows?.[0]?.[0] || 0);
    const badge = document.getElementById("proposals-count");
    if (badge) {
      badge.textContent = count ? " (" + count + ")" : "";
      badge.parentElement?.setAttribute("aria-label", "Proposals, " + count + " pending");
    }
    const sw = document.getElementById("nav-sw-proposals");
    if (sw) {
      sw.textContent = count ? String(count) : "";
      sw.hidden = !count;
    }
  })
  .catch(() => {});
