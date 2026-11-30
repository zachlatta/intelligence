(() => {
  // internal/web/ts/localtime.ts
  var clock = { hour: "numeric", minute: "2-digit" };
  var FORMATS = {
    time: clock,
    clock: { hour: "2-digit", minute: "2-digit", hourCycle: "h23" },
    day: { month: "short", day: "numeric" },
    short: { month: "short", day: "numeric", ...clock },
    seconds: { month: "short", day: "numeric", ...clock, second: "2-digit", timeZoneName: "short" },
    weekday: { weekday: "short", month: "short", day: "numeric", ...clock, timeZoneName: "short" },
    minute: { year: "numeric", month: "short", day: "numeric", ...clock, timeZoneName: "short" },
    full: { year: "numeric", month: "short", day: "numeric", ...clock, second: "2-digit", timeZoneName: "short" }
  };
  var made = {};
  var format = (name, d) => (made[name] ||= new Intl.DateTimeFormat(undefined, FORMATS[name] || FORMATS.full)).format(d);
  var SELECTOR = "time[datetime], [data-datetime][data-format]";
  function localize(el) {
    const iso = el.getAttribute("datetime") || el.getAttribute("data-datetime");
    if (!iso || !iso.includes("T") || el.getAttribute("data-localized") === iso)
      return;
    const d = new Date(iso);
    if (isNaN(d))
      return;
    const name = el.getAttribute("data-format");
    if (name)
      el.textContent = format(name, d);
    if (el.tagName === "TIME")
      el.title = format("full", d);
    el.setAttribute("data-localized", iso);
  }
  function scan(root) {
    if (!root)
      return;
    if (root.matches && root.matches(SELECTOR))
      localize(root);
    if (root.querySelectorAll)
      root.querySelectorAll(SELECTOR).forEach(localize);
  }
  globalThis.localTime = { format, scan };
  scan(document);
  if (typeof MutationObserver === "function") {
    new MutationObserver((records) => {
      for (const r of records)
        for (const n of r.addedNodes || [])
          if (n.nodeType === 1)
            scan(n);
    }).observe(document.documentElement, { childList: true, subtree: true });
  }
  if (document.readyState === "loading")
    document.addEventListener("DOMContentLoaded", () => scan(document));
})();
