// A picture over the whole chat: to look at closely (a click, the wheel, two taps, two fingers, or the
// buttons) and to close (Escape, Back, a tap beside it, or the button). The chat under it stays as it was.

/** The closest look, as times the whole picture. */
const CLOSEST = 8;
/** What a click or two taps zoom to. */
const CLOSER = 2.5;
const STEP = 1.5;
/** Two taps within this long, and this near each other, are one gesture. */
const TWICE_MS = 320;
const TWICE_PX = 30;
/** A press that moves farther than this is a drag. */
const DRAG_PX = 6;

const ICONS = { "Zoom out": "M5 12h14", "Zoom in": "M12 5v14M5 12h14", Close: "M18 6 6 18M6 6l12 12" };

type Point = { x: number; y: number };
const apart = (a: Point, b: Point): number => Math.hypot(a.x - b.x, a.y - b.y);

function control(label: string, run: () => void): HTMLButtonElement {
  const b = document.createElement("button");
  b.type = "button";
  b.setAttribute("aria-label", label);
  b.title = label;
  const path = ICONS[label as keyof typeof ICONS];
  if (path) b.innerHTML = `<svg viewBox="0 0 24 24" width="20" height="20" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="${path}"/></svg>`;
  b.addEventListener("click", run);
  return b;
}

let leave: (() => void) | null = null;

/** leaveLightbox takes an open picture away at once, as the app goes elsewhere: its step in the history stays, at the address it was opened on. */
export function leaveLightbox(): void {
  leave?.();
}

/** openLightbox shows the picture of from over the page. from, the button that opened it, has the focus again after. */
export function openLightbox(from: HTMLElement, of: HTMLImageElement, raw: string | (() => void)): void {
  if (document.querySelector("dialog[data-lightbox]")) return;
  const view = document.createElement("dialog");
  view.className = "lightbox";
  view.dataset.lightbox = "";
  view.setAttribute("aria-label", of.alt);
  const stage = document.createElement("div");
  stage.className = "lightbox-stage";
  const img = document.createElement("img");
  img.alt = of.alt;
  img.draggable = false;
  img.referrerPolicy = of.referrerPolicy;
  img.src = of.currentSrc || of.src;
  stage.append(img);

  // the zoom, and how far the picture's middle is from the stage's
  let zoom = 1;
  let x = 0;
  let y = 0;
  const level = control("Whole picture", () => reset());
  const out = control("Zoom out", () => glide(zoom / STEP));
  const into = control("Zoom in", () => glide(zoom * STEP));
  const draw = (): void => {
    const most = { x: Math.max(0, (img.offsetWidth * zoom - stage.clientWidth) / 2), y: Math.max(0, (img.offsetHeight * zoom - stage.clientHeight) / 2) };
    x = Math.min(most.x, Math.max(-most.x, x));
    y = Math.min(most.y, Math.max(-most.y, y));
    img.style.transform = zoom === 1 ? "" : `translate(${x}px, ${y}px) scale(${zoom})`;
    view.dataset.zoom = String(+zoom.toFixed(2));
    level.textContent = `${Math.round(zoom * 100)}%`;
    // not disabled, which would drop the focus of who presses it
    out.setAttribute("aria-disabled", String(zoom <= 1));
    into.setAttribute("aria-disabled", String(zoom >= CLOSEST));
  };
  /** zoomTo zooms with what is at p, from the stage's middle, staying there. */
  const zoomTo = (to: number, p: Point = { x: 0, y: 0 }): void => {
    const next = Math.min(CLOSEST, Math.max(1, to));
    x = p.x - ((p.x - x) * next) / zoom;
    y = p.y - ((p.y - y) * next) / zoom;
    zoom = next;
    draw();
  };
  /** glide is a zoom in one step, which is drawn as a move; fingers and the wheel are followed as they are. */
  const glide = (to: number, p?: Point): void => {
    img.classList.add("gliding");
    zoomTo(to, p);
  };
  const reset = (): void => glide(1);
  const fromMiddle = (e: { clientX: number; clientY: number }): Point => {
    const r = stage.getBoundingClientRect();
    return { x: e.clientX - r.left - r.width / 2, y: e.clientY - r.top - r.height / 2 };
  };
  const toggle = (p: Point): void => (zoom > 1 ? reset() : glide(CLOSER, p));

  const bar = document.createElement("div");
  bar.className = "lightbox-bar";
  const name = document.createElement("span");
  name.textContent = of.alt;
  const close = control("Close", () => shut());
  bar.append(name, out, level, into, close);
  view.append(stage, bar);

  // fingers, or the mouse
  const down = new Map<number, Point>();
  let moved = false;
  let pinched = false;
  let onPicture = false;
  let tapped: (Point & { at: number }) | null = null;
  stage.addEventListener("pointerdown", (e) => {
    if (e.button) return;
    e.preventDefault(); // the focus stays, and nothing is selected
    if (!down.size) {
      moved = pinched = false;
      onPicture = e.target === img;
    }
    down.set(e.pointerId, fromMiddle(e));
    if (down.size > 1) pinched = true;
    stage.setPointerCapture(e.pointerId);
    img.classList.remove("gliding");
  });
  stage.addEventListener("pointermove", (e) => {
    const was = down.get(e.pointerId);
    if (!was) return;
    const now = fromMiddle(e);
    const other = [...down].find(([id]) => id !== e.pointerId)?.[1];
    if (other) {
      const middle = { x: (now.x + other.x) / 2, y: (now.y + other.y) / 2 };
      x += (now.x - was.x) / 2;
      y += (now.y - was.y) / 2;
      zoomTo((zoom * apart(now, other)) / Math.max(1, apart(was, other)), middle);
    } else {
      if (!moved && apart(now, was) < DRAG_PX) return; // from where it was pressed
      moved = true;
      x += now.x - was.x;
      y += now.y - was.y;
      draw();
    }
    down.set(e.pointerId, now);
  });
  const up = (e: PointerEvent): void => {
    if (!down.delete(e.pointerId) || down.size || moved || pinched || e.type === "pointercancel") return;
    const p = fromMiddle(e);
    if (!onPicture) shut();
    else if (e.pointerType === "mouse") toggle(p);
    else if (tapped && e.timeStamp - tapped.at < TWICE_MS && apart(p, tapped) < TWICE_PX) {
      tapped = null;
      toggle(p);
    } else tapped = { ...p, at: e.timeStamp };
  };
  stage.addEventListener("pointerup", up);
  stage.addEventListener("pointercancel", up);
  view.addEventListener("wheel", (e) => {
    e.preventDefault(); // also of two fingers on a trackpad, which would zoom the page
    img.classList.remove("gliding");
    const lines = e.deltaMode === 1 ? 16 : 1;
    zoomTo(zoom * Math.exp(-e.deltaY * lines * (e.ctrlKey ? 0.01 : 0.002)), fromMiddle(e));
  }, { passive: false });
  view.addEventListener("keydown", (e) => {
    if (e.ctrlKey || e.metaKey || e.altKey) return;
    if (e.key === "+" || e.key === "=") glide(zoom * STEP);
    else if (e.key === "-") glide(zoom / STEP);
    else if (e.key === "0") reset();
  });

  // it is here already, as a rule; else its place says what is going on
  const state = (at: "loading" | "shown" | "failed"): void => {
    stage.dataset.picture = at;
    stage.querySelector("p")?.remove();
    if (at === "shown") return draw();
    const note = document.createElement("p");
    note.setAttribute("role", "status");
    note.textContent = at === "loading" ? `Loading ${of.alt}…` : `${of.alt} did not load. `;
    if (at === "failed" && typeof raw === "string") {
      const a = document.createElement("a");
      a.href = raw;
      a.target = "_blank";
      a.rel = "noreferrer noopener";
      a.textContent = "Open the file";
      a.addEventListener("pointerdown", (e) => e.stopPropagation());
      note.append(a);
    }
    stage.append(note);
  };
  img.addEventListener("load", () => state("shown"));
  img.addEventListener("error", () => state("failed"));
  state(img.complete && img.naturalWidth ? "shown" : "loading");

  // Back closes it: it has a step of its own in the history, at the same address, which the app's router never hears of
  let shutting = false;
  const gone = (): void => {
    leave = null;
    window.removeEventListener("popstate", popped, true);
    window.removeEventListener("resize", draw);
    view.close();
    view.remove();
    if (from.isConnected) from.focus({ preventScroll: true });
  };
  const popped = (e: PopStateEvent): void => {
    e.stopImmediatePropagation();
    gone();
  };
  const shut = (): void => {
    if (shutting) return;
    shutting = true;
    history.back();
  };
  leave = gone;
  window.addEventListener("popstate", popped, true);
  window.addEventListener("resize", draw);
  view.addEventListener("cancel", (e) => {
    e.preventDefault();
    shut();
  });
  history.pushState(history.state, "", location.href);
  (document.getElementById("bots-next") ?? document.body).append(view);
  view.showModal();
  close.focus({ preventScroll: true });
  draw();
}
