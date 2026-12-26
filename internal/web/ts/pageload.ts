// Every page reports how long it took to load (its navigation timing) to POST /api/page-loads,
// once, after its load event. It sends the page's path, never its query; the server stores the
// route pattern that serves it (page_loads). It adds what tells where a slow load waited: its response's id,
// and what the page before noted meanwhile (lib/pageprobes.ts). A style sheet that the page lost is asked for again.
import { reportPageLoad } from "./api/client";
import { probeOnLeaving, takeProbes } from "./lib/pageprobes";
import { restoreStyles } from "./lib/pagestyles";

if (document.readyState === "complete") restoreStyles();
else addEventListener("load", () => restoreStyles(), { once: true });

if (document.querySelector("nav.topnav")) {
  const ms = (v: number | undefined): number => Math.max(0, Math.round((v || 0) * 100) / 100);
  // before a click on this page can leave notes of its own
  const probes = takeProbes();
  probeOnLeaving();
  function report(): void {
    const nav = performance.getEntriesByType && (performance.getEntriesByType("navigation")[0] as PerformanceNavigationTiming | undefined);
    if (!nav || !nav.loadEventEnd) return;
    const fetchStart = nav.fetchStart || 0;
    const requestStart = nav.requestStart || 0;
    const workerStartMs = nav.workerStart > 0 ? ms(fetchStart - nav.workerStart) : 0;
    const connectMs = requestStart > 0 ? ms(requestStart - fetchStart) : null;
    const serverWaitMs = requestStart > 0 ? ms(nav.responseStart - requestStart) : null;
    reportPageLoad({
      path: location.pathname,
      navigationType: nav.type || "navigate",
      ttfbMs: ms(nav.responseStart - nav.startTime),
      domContentLoadedMs: ms(nav.domContentLoadedEventEnd - nav.startTime),
      loadMs: ms(nav.loadEventEnd - nav.startTime),
      durationMs: ms(nav.duration),
      workerStartMs,
      connectMs,
      serverWaitMs,
      responseId: nav.serverTiming?.find((t) => t.name === "response")?.description || undefined,
      protocol: nav.nextHopProtocol || undefined,
      firstByteAgoMs: ms(performance.now() - nav.responseStart),
      probes,
    }).catch(() => {});
  }
  // loadEventEnd is set once the load handlers have run, so report on the next turn
  const later = (): ReturnType<typeof setTimeout> => setTimeout(report, 0);
  if (document.readyState === "complete") later();
  else addEventListener("load", later, { once: true });
}
