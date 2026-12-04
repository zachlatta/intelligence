// The session's stream (/api/grimm/sessions/{id}/stream): server-sent events woken by the server's
// change hub. A reconnect sends the last event id back and gets only what came after.

import { $ } from "./dom";
import { S, knownNames, managerWorking } from "./state";
import { applyDeltas, applyResetKeepingPlace, captureThreadAnchor, compareThreadItem, finishInitialPin, flushAllMarkdown, reconcileThread, refreshWorkflowCards, rerenderNamedItems, restoreThreadAnchor, syncNewPill, upsertItems } from "./thread";
import { renderSession } from "./header";
import { renderTeam } from "./team";
import { renderDirectives, renderQuota } from "./panels";
import { addBus, rerenderBus } from "./bus";
import { fleetSetRuns, renderFleet } from "./fleetpanel";
import { isSending } from "./composer";
import { openGrimmSessionStream } from "../api/grimm";
import { hostsUpdate } from "./hosts";
import { nowSetStreamDown, nowUpdate } from "./nowbar";
import type { GrimmThreadItem } from "./types";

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
  const hdrBar = $(".g-bar");
  const track = (lastEventId: string): void => {
    if (lastEventId) S.lastEventId = lastEventId;
  };
  let openedOnce = false;
  const es = openGrimmSessionStream(S.id, {
    lastEventId: resumeId,
    onOpen: () => {
      S.reconnectDelay = 1000;
      if (hdrBar) hdrBar.classList.remove("is-disconnected");
      nowSetStreamDown(false);
      if (openedOnce || (resumeId && S.items.size > 0)) {
        void reconcileThread();
      }
      openedOnce = true;
    },
    onError: () => {
      if (S.es !== es) return;
      if (hdrBar) hdrBar.classList.add("is-disconnected");
      nowSetStreamDown(true);
      // EventSource permanently closes (readyState === 2) on 502/503/504 during a deploy;
      // reconnect automatically with backoff, preserving S.lastEventId so nothing is duplicated or lost.
      if (es.readyState === 2) {
        scheduleReconnect();
      }
    },
    on: {
      state: (d, lastEventId) => {
        track(lastEventId);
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
      },
      thread: (d, lastEventId) => {
        track(lastEventId);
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
      },
      bus: (d, lastEventId) => {
        track(lastEventId);
        addBus(d.items || []);
      },
      // The page no longer shows the activity feed; still track its ids so a reconnect resumes cleanly.
      activity: (_d, lastEventId) => {
        track(lastEventId);
      },
      workflow_runs: (d, lastEventId) => {
        track(lastEventId);
        const runs = d.items || [];
        if (window.grimmRuns) window.grimmRuns.update(runs);
        refreshWorkflowCards();
        fleetSetRuns(runs);
      },
      devbox_proposals: (d, lastEventId) => {
        track(lastEventId);
        if (window.grimmRuns && typeof window.grimmRuns.updateDevboxProposals === "function") {
          window.grimmRuns.updateDevboxProposals(d.items || []);
        }
      },
      // The session's hosts (manager, workers, linked runs): the header badge, host chips and sheet.
      hosts: (d, lastEventId) => {
        track(lastEventId);
        hostsUpdate(d);
      },
      // The chat header's Now running bar and reconnect banner.
      now: (d, lastEventId) => {
        track(lastEventId);
        nowUpdate(d);
      },
      // The legacy single-host event still arrives; its ids only need tracking.
      host_resources: (_d, lastEventId) => {
        track(lastEventId);
      },
    },
  });
  S.es = es;
}
