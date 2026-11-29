// Page switcher menu and ⌘1–8 (Ctrl+1–8 on non-Mac) page navigation shortcuts.
(() => {
  const isMac = /Mac|iPhone|iPad|iPod/i.test(navigator.platform || navigator.userAgent || "");

  /** @param {Element | null} el */
  function isTypingTarget(el) {
    if (!el) return false;
    const tag = (el.tagName || "").toUpperCase();
    if (tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT") return true;
    if (/** @type {HTMLElement} */ (el).isContentEditable) return true;
    if (typeof el.closest === "function" && el.closest('[contenteditable="true"], [contenteditable=""]')) return true;
    return false;
  }

  function init() {
    // the check below returns without them; the handlers that close over them run only after it
    const btn = /** @type {HTMLElement} */ (document.getElementById("nav-sw-btn"));
    const menu = /** @type {HTMLElement} */ (document.getElementById("nav-menu"));
    const wrap = document.getElementById("nav-sw");
    if (!btn || !menu) return;

    if (!isMac && typeof menu.querySelectorAll === "function") {
      for (const a of /** @type {NodeListOf<HTMLElement>} */ (menu.querySelectorAll("a[data-shortcut]"))) {
        a.dataset.kbd = "Ctrl+" + a.dataset.shortcut;
      }
    }

    /** @param {boolean | string} open truthy opens (menu.hidden may be "until-found") @param {boolean} refocus */
    function setOpen(open, refocus) {
      menu.hidden = !open;
      btn.setAttribute("aria-expanded", open ? "true" : "false");
      if (!open && refocus && typeof btn.focus === "function") btn.focus();
    }

    btn.addEventListener("click", (e) => {
      e.stopPropagation();
      setOpen(menu.hidden, false);
    });

    document.addEventListener("click", (e) => {
      if (menu.hidden) return;
      if (wrap && wrap.contains(/** @type {Node | null} */ (e.target))) return;
      setOpen(false, false);
    });

    document.addEventListener("keydown", (e) => {
      if (e.key === "Escape" && !menu.hidden) {
        e.preventDefault();
        setOpen(false, true);
        return;
      }
      if (e.defaultPrevented || e.altKey || e.shiftKey) return;
      const mod = isMac ? (e.metaKey && !e.ctrlKey) : (e.ctrlKey && !e.metaKey);
      if (!mod) return;
      if (e.key < "1" || e.key > "8") return;
      if (isTypingTarget(/** @type {Element | null} */ (e.target)) || isTypingTarget(document.activeElement)) return;
      const link = menu.querySelector('a[data-shortcut="' + e.key + '"]');
      if (!link) return;
      const href = link.getAttribute("href");
      if (!href) return;
      e.preventDefault();
      location.href = href;
    });
  }

  if (document.readyState === "loading") document.addEventListener("DOMContentLoaded", init);
  else init();
})();
