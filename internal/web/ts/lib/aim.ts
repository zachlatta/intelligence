// A question's answers are buttons that each decide something else, and they move: a message, a picture, the
// phone's keyboard or another row comes above them. A press must give the answer it was aimed at or none, so
// one that began too soon after a move, or was held during one, is not taken. What moved them does not
// matter: their place is read before each frame is drawn.

/** How often a hidden box is looked at, to see that it is shown again. */
const HIDDEN_MS = 250;
/** How long after a pointer was let go its click may still come. */
const ENDED_MS = 1000;

export interface Place {
  look: () => void; // reads it at once
  watch: (on: boolean) => void;
  stop: () => void; // for good
}

/** watchPlace calls moved when parts (box itself, unless told) are elsewhere on the screen than before, while box
 *  is in view. A page or box that is hidden is not read, and hiding or showing it is a move. */
export function watchPlace(box: Element, moved: (hidden: boolean) => void, parts: () => Iterable<Element> = () => [box]): Place {
  const win = box.ownerDocument.defaultView ?? window;
  const place = (): string => {
    if (box.ownerDocument.hidden || win.getComputedStyle(box).visibility === "hidden") return "";
    const eye = win.visualViewport; // a phone's zoom and keyboard move the page under it
    const at = [eye?.offsetLeft ?? 0, eye?.offsetTop ?? 0, (eye?.scale ?? 1) * 100];
    for (const part of parts()) {
      const r = part.getBoundingClientRect();
      at.push(r.left, r.top, r.width, r.height);
    }
    return at.map(Math.round).join();
  };
  let was = place();
  let frame = 0;
  let timer = 0;
  let near = true;
  let wanted = true;
  const look = (): void => {
    const now = place();
    if (now === was) return;
    was = now;
    moved(now === "");
  };
  const next = (): void => {
    win.cancelAnimationFrame(frame);
    win.clearTimeout(timer);
    if (!near || !wanted) return;
    const step = (): void => { look(); next(); };
    if (was) frame = win.requestAnimationFrame(step);
    else timer = win.setTimeout(step, HIDDEN_MS);
  };
  next();
  const view = typeof IntersectionObserver === "function"
    ? new IntersectionObserver((seen) => { near = seen[seen.length - 1]?.isIntersecting ?? true; next(); }) : null;
  view?.observe(box);
  const watch = (on: boolean): void => { wanted = on; next(); };
  return { look, watch, stop: () => { watch(false); view?.disconnect(); } };
}

export interface Aim {
  /** hold refuses presses that have begun, and those that begin within ms. */
  hold: (ms?: number) => void;
  /** press is when the press of this click began. A key's is never early: it is on the button it names. */
  press: (click: { detail: number; pointerId?: number }) => number;
  /** early says whether a press that began then is refused, after a look at where the buttons are now. */
  early: (began: number) => boolean;
  watch: (on: boolean) => void;
  stop: () => void;
}

/** watchAim guards the buttons of box: they have just come, and rest for pause ms after that and after each move. */
export function watchAim(box: Element, buttons: () => Iterable<Element>, pause: number): Aim {
  let until = 0;
  const presses = new Map<number, number>(); // when each pointer's began
  let last: number; // the pointer let go last, for a browser whose click does not name its own
  const hold = (ms = pause): void => { until = Math.max(until, performance.now() + ms); };
  hold();
  const place = watchPlace(box, () => hold(), buttons);
  const down = (ev: PointerEvent): void => {
    place.look();
    presses.set(ev.pointerId, performance.now());
  };
  const up = (ev: PointerEvent): void => {
    const id = last = ev.pointerId;
    const began = presses.get(id);
    setTimeout(() => { if (presses.get(id) === began) presses.delete(id); }, ENDED_MS);
  };
  const cancel = (ev: PointerEvent): void => { presses.delete(ev.pointerId); };
  const doc = box.ownerDocument;
  doc.addEventListener("pointerdown", down, true);
  doc.addEventListener("pointerup", up, true);
  doc.addEventListener("pointercancel", cancel, true);
  return {
    hold,
    press: (click) => {
      if (click.detail === 0) return Infinity;
      const id = click.pointerId ?? last;
      const began = presses.get(id) ?? performance.now();
      presses.delete(id);
      return began;
    },
    early: (began) => {
      place.look();
      return began < until;
    },
    watch: place.watch,
    stop: () => {
      place.stop();
      doc.removeEventListener("pointerdown", down, true);
      doc.removeEventListener("pointerup", up, true);
      doc.removeEventListener("pointercancel", cancel, true);
    },
  };
}
