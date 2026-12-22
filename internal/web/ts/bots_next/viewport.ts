// The part of the screen a phone's keyboard leaves. iOS does not resize the page for it, only the
// visual viewport, so the app is sized from that; zoomed in with two fingers, it stays as it was.

export function followViewport(root: HTMLElement = document.documentElement, win: Window = window): () => void {
  const vv = win.visualViewport;
  if (!vv) return () => {};
  const fit = (): void => {
    if (Math.abs(vv.scale - 1) > 0.01) return;
    root.style.setProperty("--app-top", `${Math.max(0, vv.offsetTop)}px`);
    root.style.setProperty("--app-height", `${vv.height}px`);
    root.toggleAttribute("data-keyboard", win.innerHeight - vv.height > 120);
  };
  fit();
  vv.addEventListener("resize", fit);
  vv.addEventListener("scroll", fit);
  return () => {
    vv.removeEventListener("resize", fit);
    vv.removeEventListener("scroll", fit);
  };
}

/**
 * followTop keeps --app-root-top at where the app begins: under the notices that logins.js and
 * hostalerts.js put above it. The page switcher, which is drawn over the app's corner, goes there.
 */
export function followTop(app: HTMLElement, root: HTMLElement = document.documentElement): () => void {
  if (typeof ResizeObserver !== "function") return () => {};
  const watch = new ResizeObserver(() => root.style.setProperty("--app-root-top", `${app.offsetTop}px`));
  watch.observe(app);
  return () => watch.disconnect();
}

/** touchOnly: a finger is the only pointer, so the keyboard is on the screen: Enter adds a line. */
export function touchOnly(win: Window = window): boolean {
  if (typeof win.matchMedia !== "function") return false;
  return win.matchMedia("(pointer: coarse)").matches && !win.matchMedia("(any-pointer: fine)").matches;
}
