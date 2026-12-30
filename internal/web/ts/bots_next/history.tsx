import { useEffect, useRef, useState, type ReactNode, type RefObject } from "react";
import { fetchJSON, querySQLRows } from "../api/client";
import type { NeedsShownRequest, ShownCard } from "../api/types.gen";

// Rendering the roster, receiving an SSE snapshot or updating a badge is
// insufficient. Only report current rows in the viewport of a visible tab.
export function useShownCards(section: RefObject<HTMLElement | null>, enabled: boolean, rows: string): void {
  const sent = useRef(new Set<string>());
  useEffect(() => {
    const root = section.current;
    if (!enabled || !root || typeof IntersectionObserver === "undefined") return;
    const visible = new Set<HTMLElement>();
    const report = (): void => {
      if (document.visibilityState === "hidden" || navigator.onLine === false) return;
      const cards: ShownCard[] = [];
      for (const el of visible) {
        const { need: kind, needId: id, revision } = el.dataset;
        if (!kind || !id || !revision || kind === "topic" || kind === "unsent" || ["schedule", "devbox", "standing_input", "run_access"].includes(kind) ||
            el.closest("details:not([open]), [hidden]") || window.getComputedStyle(el).visibility === "hidden") continue;
        const key = [kind, id, revision].join(":");
        if (sent.current.has(key)) continue;
        sent.current.add(key);
        cards.push({ kind, id, revision: Number(revision) });
      }
      for (let i = 0; i < cards.length; i += 100) {
        const batch = cards.slice(i, i + 100);
        void fetchJSON<void, NeedsShownRequest>("POST", "/api/bots/needs-shown", { cards: batch }).catch(() => {
          for (const c of batch) sent.current.delete([c.kind, c.id, c.revision].join(":"));
        });
      }
    };
    const observer = new IntersectionObserver((entries) => {
      for (const entry of entries) {
        if (entry.isIntersecting && entry.intersectionRatio > 0) visible.add(entry.target as HTMLElement);
        else visible.delete(entry.target as HTMLElement);
      }
      report();
    });
    for (const el of root.querySelectorAll("[data-need]")) observer.observe(el);
    document.addEventListener("visibilitychange", report);
    // On a phone, opening a chat hides the roster without moving it.
    // Returning to the roster need not cross an intersection threshold.
    const roster = root.closest("[data-roster]");
    const changes = new window.MutationObserver(report);
    if (roster) changes.observe(roster, { attributes: true, attributeFilter: ["hidden", "class"] });
    window.addEventListener("resize", report);
    window.addEventListener("online", report);
    return () => {
      changes.disconnect();
      observer.disconnect();
      window.removeEventListener("resize", report);
      document.removeEventListener("visibilitychange", report);
      window.removeEventListener("online", report);
    };
  }, [section, enabled, rows]);
}

const weeklySQL = `WITH week AS (SELECT date_trunc('week', now() AT TIME ZONE 'UTC')::date AS start),
withdrawals AS (
 SELECT h.closed_at, coalesce(nullif(trim(p.withdraw_reason),''),nullif(trim(o.withdraw_reason),''),
   nullif(trim(t.decision_note),''),'No reason recorded') AS reason
 FROM needs_you_history h
 LEFT JOIN workflow_proposals p ON h.kind='proposal' AND p.account_id=h.account_id
   AND p.id=ANY(h.member_ids) AND p.status='withdrawn'
 LEFT JOIN bot_owner_posts o ON h.kind='decision' AND o.account_id=h.account_id AND o.id=h.id
 LEFT JOIN agent_approval_tokens t ON h.kind='permission' AND t.account_id=h.account_id AND t.id=h.id
 WHERE h.close_reason='withdrawn' AND h.closed_by<>'owner'
 AND h.closed_at >= (SELECT start::timestamp AT TIME ZONE 'UTC' FROM week)
 ORDER BY h.closed_at DESC
)
SELECT coalesce(w.closed_without_owner,0),d.reason
FROM week LEFT JOIN needs_you_weekly w ON w.week_start=week.start
LEFT JOIN withdrawals d ON true ORDER BY d.closed_at DESC`;

export function WeeklyClosures({ rows }: { rows: string }): ReactNode {
  const [result, setResult] = useState<{ count: number; reasons: string[] }>();
  useEffect(() => {
    const stop = new AbortController();
    const refresh = (): void => {
      if (document.visibilityState === "hidden") return;
      void querySQLRows(weeklySQL, { signal: stop.signal }).then((data) => {
        if (!stop.signal.aborted && data.length) setResult({
          count: Number(data[0]?.[0]),
          reasons: data.flatMap((row) => typeof row[1] === "string" ? [row[1]] : []),
        });
      }).catch(() => { /* A failed read is not a zero week. */ });
    };
    refresh();
    const timer = window.setInterval(refresh, 60000);
    document.addEventListener("visibilitychange", refresh);
    return () => {
      stop.abort();
      window.clearInterval(timer);
      document.removeEventListener("visibilitychange", refresh);
    };
  }, [rows]);
  if (!result) return null;
  return (
    <section aria-label="Weekly closures" className="mx-1 mb-3 mt-1 rounded-2xl border border-solid border-line bg-raised px-4 py-3">
      <div className="flex items-center gap-3">
        <strong className="text-3xl font-semibold tabular-nums text-fg">{result.count}</strong>
        <div className="text-[13px] font-semibold leading-snug text-fg">Closed without your action this week
          <p className="mt-0.5 text-xs font-normal text-muted">Target 0 · Since Monday UTC</p>
        </div>
      </div>
      {result.reasons.map((reason, i) => (
        <p key={i} className="mt-3 border-0 border-t border-solid border-line pt-2 text-[13px] leading-relaxed wrap-anywhere text-muted">
          <strong className="font-semibold text-fg">Withdrawn</strong> · {reason}
        </p>
      ))}
    </section>
  );
}
