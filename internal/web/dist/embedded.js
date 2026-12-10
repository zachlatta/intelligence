(() => {
  // internal/web/ts/embedded.ts
  var framed = window.parent !== window;
  if (!framed) {
    const u = new URL(location.href);
    u.searchParams.delete("embed");
    location.replace(u.href);
  }
  var post = (msg) => {
    window.parent.postMessage(msg, location.origin);
  };
  var ITEM_PAGE = /^\/workflow-(runs|proposals)\/[^/]+\/?$/;
  document.addEventListener("click", (e) => {
    if (!framed || e.defaultPrevented || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey)
      return;
    const a = e.target?.closest?.("a[href]");
    if (!a)
      return;
    const raw = a.getAttribute("href") || "";
    if (a.target && a.target !== "_top")
      return;
    if (raw.startsWith("#")) {
      e.preventDefault();
      const id = decodeURIComponent(raw.slice(1));
      const el = id ? document.getElementById(id) : null;
      if (el instanceof HTMLDetailsElement)
        el.open = true;
      el?.scrollIntoView({ behavior: "smooth", block: "start" });
      return;
    }
    let u;
    try {
      u = new URL(a.href, location.href);
    } catch {
      return;
    }
    if (u.origin !== location.origin || !ITEM_PAGE.test(u.pathname) || a.dataset.dagLpFull !== undefined)
      return;
    e.preventDefault();
    post({ type: "intelligence:open", href: u.pathname + u.hash });
  });
  document.addEventListener("keydown", (e) => {
    if (!framed || e.key !== "Escape" || e.defaultPrevented)
      return;
    const t = e.target;
    if (t && t.closest("textarea, input, select, [contenteditable], dialog"))
      return;
    post({ type: "intelligence:close" });
  });
})();
