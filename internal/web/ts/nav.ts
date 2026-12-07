// Page switcher menu and ⌘1–7 (Ctrl+1–7 on non-Mac) page navigation shortcuts.
const isMac = /Mac|iPhone|iPad|iPod/i.test(navigator.platform || navigator.userAgent || "");

function isTypingTarget(el: Element | null): boolean {
  if (!el) return false;
  const tag = (el.tagName || "").toUpperCase();
  if (tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT") return true;
  if ((el as HTMLElement).isContentEditable) return true;
  if (typeof el.closest === "function" && el.closest('[contenteditable="true"], [contenteditable=""]')) return true;
  return false;
}

function init(): void {
  // the check below returns without them; the handlers that close over them run only after it
  const btn = document.getElementById("nav-sw-btn");
  const menu = document.getElementById("nav-menu");
  const wrap = document.getElementById("nav-sw");
  if (!btn || !menu) return;

  if (!isMac && typeof menu.querySelectorAll === "function") {
    for (const a of menu.querySelectorAll<HTMLElement>("a[data-shortcut]")) {
      a.dataset.kbd = "Ctrl+" + a.dataset.shortcut;
    }
  }

  function setOpen(open: boolean | string, refocus: boolean): void {
    menu!.hidden = !open;
    btn!.setAttribute("aria-expanded", open ? "true" : "false");
    if (!open && refocus && typeof btn!.focus === "function") btn!.focus();
  }

  btn.addEventListener("click", (e: MouseEvent) => {
    e.stopPropagation();
    setOpen(menu.hidden, false);
  });

  document.addEventListener("click", (e: MouseEvent) => {
    if (menu.hidden) return;
    if (wrap && wrap.contains(e.target as Node | null)) return;
    setOpen(false, false);
  });

  document.addEventListener("keydown", (e: KeyboardEvent) => {
    if (e.key === "Escape" && !menu.hidden) {
      e.preventDefault();
      setOpen(false, true);
      return;
    }
    if (e.defaultPrevented || e.altKey || e.shiftKey) return;
    const mod = isMac ? (e.metaKey && !e.ctrlKey) : (e.ctrlKey && !e.metaKey);
    if (!mod) return;
    if (e.key < "1" || e.key > "8") return;
    if (isTypingTarget(e.target as Element | null) || isTypingTarget(document.activeElement)) return;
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
