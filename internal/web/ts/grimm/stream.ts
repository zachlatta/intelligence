// The session's stream (/api/grimm/sessions/{id}/stream): server-sent events woken by the server's
// change hub. A reconnect sends the last event id back and gets only what came after.

import { $ } from "./dom";
import { S, knownNames, managerWorking } from "./state";
import { applyDeltas, applyResetKeepingPlace, captureThreadAnchor, compareThreadItem, finishInitialPin, flushAllMarkdown, reconcileThread, rerenderNamedItems, restoreThreadAnchor, syncNewPill, upsertItems } from "./thread";
import { renderSession } from "./header";
import { renderTeam } from "./team";
import { renderDirectives, renderQuota } from "./panels";
import { addBus, rerenderBus } from "./bus";
import { fleetSetRuns, renderFleet } from "./fleetpanel";
import { isSending } from "./composer";
import { hostsUpdate } from "./hosts";
import type { GrimmBusMessage, GrimmDirective, GrimmHostsPayload, GrimmQuotaCandidate, GrimmSession, GrimmThreadDelta, GrimmThreadItem, GrimmWorker, GrimmWorkflowItem } from "./types";

// ---------- the stream ----------
export function scheduleReconnect(): void {
  if (S.reconnectTimer) return;
  const delay = S.reconnectDelay;
  S.reconnectDelay = Math.min(S.reconnectDelay * 2, 15000);
  S.reconnectTimer = setTimeout(() => {
    S.reconnectTimer = null;
    connect(S.lastEventId);
  }, delay);
}

export function connect(resumeId?: string): void {
  if (S.reconnectTimer) { clearTimeout(S.reconnectTimer); S.reconnectTimer = null; }
  if (S.es) { S.es.close(); S.es = null; }
  const qs = resumeId ? `?lastEventId=${encodeURIComponent(resumeId)}` : "";
  const es = new EventSource(`/api/grimm/sessions/${S.id}/stream${qs}`);
  S.es = es;
  const hdrBar = $(".g-bar");
  const track = (e: Event): void => {
    const me = e as MessageEvent<string>;
    if (me && me.lastEventId) S.lastEventId = me.lastEventId;
  };
  let openedOnce = false;
  es.onopen = () => {
    S.reconnectDelay = 1000;
    if (hdrBar) hdrBar.classList.remove("is-disconnected");
    if (openedOnce || (resumeId && S.items.size > 0)) {
      void reconcileThread();
    }
    openedOnce = true;
  };
  es.onerror = () => {
    if (S.es !== es) return;
    if (hdrBar) hdrBar.classList.add("is-disconnected");
    // EventSource permanently closes (readyState === 2) on 502/503/504 during a deploy;
    // reconnect automatically with backoff, preserving S.lastEventId so nothing is duplicated or lost.
    if (es.readyState === 2) {
      scheduleReconnect();
    }
  };
  es.addEventListener("state", (e) => {
    track(e);
    const d = JSON.parse((e as MessageEvent<string>).data) as {
      session: GrimmSession;
      workers: GrimmWorker[];
      directives: GrimmDirective[];
      quota: GrimmQuotaCandidate[];
    };
    const was = S.session.manager_state;
    const wasWorking = was === "working" || was === "starting" || S.optimisticWorking;
    const before = knownNames().join(",");
    const beforeBase = S.session.worktree || S.session.repo || "";
    S.session = d.session; S.workers = d.workers; S.directives = d.directives; S.quota = d.quota;
    const afterBase = S.session.worktree || S.session.repo || "";
    if (S.optimisticWorking) {
      if (S.session.manager_state === "working" || S.session.manager_state === "starting" || (!isSending() && S.optimistic.size === 0)) {
        S.optimisticWorking = false;
      }
    }
    if (knownNames().join(",") !== before || afterBase !== beforeBase) {
      rerenderNamedItems();
      if (afterBase !== beforeBase && S.bus.length) rerenderBus();
    }
    renderSession(); renderTeam(); renderQuota(); renderDirectives(); renderFleet();
    if (was !== S.session.manager_state) upsertItems([], false);
    if (wasWorking && !managerWorking()) {
      flushAllMarkdown();
      void reconcileThread();
    }
    S.gotState = true;
    finishInitialPin();
  });
  es.addEventListener("thread", (e) => {
    track(e);
    const d = JSON.parse((e as MessageEvent<string>).data) as {
      items?: GrimmThreadItem[];
      deltas?: GrimmThreadDelta[];
      reset?: boolean;
      more?: boolean;
      before?: string;
    };
    if (S.detached) {
      if (!d.reset && d.items && d.items.length) {
        S.unseen += d.items.length;
        syncNewPill();
      }
      S.gotThread = true;
      finishInitialPin();
      return;
    }
    if ((d.items && d.items.length) || d.reset) {
      if (d.reset && S.ready && !S.pinned && S.items.size > 0) {
        const incoming = d.items || [];
        const snap = captureThreadAnchor();
        const prevIds = new Set(S.items.keys());
        const earliest = incoming.length
          ? incoming.reduce((min, cur) => (compareThreadItem(cur, min) < 0 ? cur : min), incoming[0]!)
          : null;
        const kept: GrimmThreadItem[] = [];
        if (earliest) {
          for (const id of S.order) {
            if (S.optimistic.has(id)) continue;
            const it = S.items.get(id);
            if (it && compareThreadItem(it, earliest) < 0) kept.push(it);
          }
        }
        if (kept.length === 0) {
          S.older = !!d.more;
          S.beforeCursor = d.before || "";
          const olderBtn = $("#g-older");
          if (olderBtn) olderBtn.hidden = !S.older;
        }
        applyResetKeepingPlace(kept, incoming, prevIds);
        restoreThreadAnchor(snap, true);
      } else {
        upsertItems(d.items || [], d.reset);
        if (d.reset) {
          S.older = !!d.more;
          S.beforeCursor = d.before || "";
          const olderBtn = $("#g-older");
          if (olderBtn) olderBtn.hidden = !S.older;
        }
      }
    }
    if (d.deltas && d.deltas.length) {
      applyDeltas(d.deltas);
    }
    S.gotThread = true;
    finishInitialPin();
  });
  es.addEventListener("bus", (e) => {
    track(e);
    const d = JSON.parse((e as MessageEvent<string>).data) as { items?: GrimmBusMessage[] };
    addBus(d.items || []);
  });
  // The page no longer shows the activity feed; still track its ids so a reconnect resumes cleanly.
  es.addEventListener("activity", track);
  es.addEventListener("workflow_runs", (e) => {
    track(e);
    const runs = (JSON.parse((e as MessageEvent<string>).data) as { items?: GrimmWorkflowItem[] }).items || [];
    if (window.grimmRuns) window.grimmRuns.update(runs);
    fleetSetRuns(runs);
  });
  // The session's hosts (manager, workers, linked runs): the header badge, host chips and sheet.
  es.addEventListener("hosts", (e) => {
    track(e);
    hostsUpdate(JSON.parse((e as MessageEvent<string>).data) as GrimmHostsPayload);
  });
  // The legacy single-host event still arrives; its ids only need tracking.
  es.addEventListener("host_resources", track);
}
