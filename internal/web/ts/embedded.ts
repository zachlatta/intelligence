// A page framed by the workflow map's side panel (?embed=1: a run's or a proposal's own live page,
// without the top bar). Its links open in the window around it (<base target="_top">), except:
// a link within the page scrolls the frame, and a link to another run or proposal asks the map
// to open that one in the panel. Escape, outside a text box, asks the map to close the panel.
// Opened on its own (not framed), the page goes to its full version.

const framed = window.parent !== window;

if (!framed) {
  const u = new URL(location.href);
  u.searchParams.delete("embed");
  location.replace(u.href);
}

const post = (msg: { type: string; href?: string }): void => {
  window.parent.postMessage(msg, location.origin);
};

const ITEM_PAGE = /^\/workflow-(runs|proposals)\/[^/]+\/?$/;

document.addEventListener("click", (e) => {
  if (!framed || e.defaultPrevented || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
  const a = (e.target as Element | null)?.closest?.("a[href]") as HTMLAnchorElement | null;
  if (!a) return;
  const raw = a.getAttribute("href") || "";
  if (a.target && a.target !== "_top") return;
  if (raw.startsWith("#")) {
    // within the page: scroll the frame, not the window around it
    e.preventDefault();
    const id = decodeURIComponent(raw.slice(1));
    const el = id ? document.getElementById(id) : null;
    if (el instanceof HTMLDetailsElement) el.open = true;
    el?.scrollIntoView({ behavior: "smooth", block: "start" });
    return;
  }
  let u: URL;
  try { u = new URL(a.href, location.href); } catch { return; }
  if (u.origin !== location.origin || !ITEM_PAGE.test(u.pathname) || a.dataset.dagLpFull !== undefined) return;
  e.preventDefault();
  post({ type: "intelligence:open", href: u.pathname + u.hash });
});

document.addEventListener("keydown", (e) => {
  if (!framed || e.key !== "Escape" || e.defaultPrevented) return;
  const t = e.target as Element | null;
  if (t && t.closest("textarea, input, select, [contenteditable], dialog")) return;
  post({ type: "intelligence:close" });
});
