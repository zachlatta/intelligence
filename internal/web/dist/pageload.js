(() => {
  // internal/web/ts/pageload.ts
  if (document.querySelector("nav.topnav")) {
    let report2 = function() {
      const nav = performance.getEntriesByType && performance.getEntriesByType("navigation")[0];
      if (!nav || !nav.loadEventEnd)
        return;
      fetch("/api/page-loads", {
        method: "POST",
        keepalive: true,
        credentials: "same-origin",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          path: location.pathname,
          navigationType: nav.type || "navigate",
          ttfbMs: ms(nav.responseStart - nav.startTime),
          domContentLoadedMs: ms(nav.domContentLoadedEventEnd - nav.startTime),
          loadMs: ms(nav.loadEventEnd - nav.startTime),
          durationMs: ms(nav.duration)
        })
      }).catch(() => {});
    };
    report = report2;
    const ms = (v) => Math.max(0, Math.round((v || 0) * 100) / 100);
    const later = () => setTimeout(report2, 0);
    if (document.readyState === "complete")
      later();
    else
      addEventListener("load", later, { once: true });
  }
  var report;
})();
