// The tree of the Hosts page. It comes without what is folded: a closed workspace's agents, a host's
// older closed workspaces, and its workspaces without agents. <details data-lazy> says which list to
// fetch when it is opened. refreshTree brings the tree up to date in place. A refresh and a reload both
// keep what the reader opened or closed, and the place they had scrolled to.

const PAGE = 100; // how many older workspaces the server sends when it is not told (olderPage)
const KEY = "hosts-tree";

// What the reader had open or closed that is not on the page, or not yet: before a reload, or in a list
// that is not loaded. shown is how many older workspaces each row had.
interface Kept {
  open: Set<string>;
  closed: Set<string>;
  shown: Map<string, number>;
}
let kept: Kept = { open: new Set(), closed: new Set(), shown: new Map() };

// A place on the page: the row at the top of the screen and where it is, or how far down the page is.
interface Place {
  id: string;
  top: number;
  y: number;
}
// Where a reload was, until all that was open then is there again or the reader scrolls.
let wanted: Place | null = null;
let following = false; // a link to an older workspace is being opened

// The list in d, its "Loading…" or its error. The server puts an open workspace's list straight in d.
const bodyOf = (d: HTMLDetailsElement) => d.querySelector<HTMLElement>(":scope > .lazy-body");
const isListed = (body: HTMLElement) => body.dataset.listed === "1";
const foldsIn = (root: ParentNode) => root.querySelectorAll<HTMLDetailsElement>("details[id]");
const rowsOf = (d: HTMLDetailsElement) => d.querySelectorAll(":scope > .lazy-body > details.ws").length;

function newBody(): HTMLElement {
  const body = document.createElement("div");
  body.className = "lazy-body";
  return body;
}

function listURL(d: HTMLDetailsElement): string {
  const host = "/hosts/" + encodeURIComponent(d.dataset.host ?? "");
  if (d.dataset.lazy === "idle") return host + "/idle-workspaces";
  if (d.dataset.lazy === "older") return host + "/older-workspaces";
  return host + "/workspaces/" + encodeURIComponent(d.dataset.workspace ?? "") + "/agents";
}

function note(role: "status" | "alert", text: string): HTMLElement {
  const p = document.createElement("p");
  p.className = role === "alert" ? "lazy-note err" : "lazy-note";
  p.setAttribute("role", role);
  p.textContent = text;
  return p;
}

const inHand = (root: ParentNode) =>
  root.querySelector("button[data-archive][data-armed], button[data-archive]:disabled") !== null;

function placeNow(): Place | null {
  if (window.scrollY <= 0) return null;
  let place: Place = { id: "", top: 0, y: window.scrollY };
  for (const d of document.querySelectorAll<HTMLElement>("#tree details[id]")) {
    if (d.getClientRects().length === 0) continue; // in a folded row
    const top = d.getBoundingClientRect().top;
    if (top > 60) break;
    place = { id: d.id, top, y: window.scrollY };
  }
  return place;
}

function goTo(place: Place | null): void {
  if (!place) return;
  const at = place.id ? document.getElementById(place.id) : null;
  if (at) window.scrollBy(0, at.getBoundingClientRect().top - place.top);
  else window.scrollTo(0, place.y);
}

// changing makes a change to the tree without moving what is on the screen.
function changing(change: () => void): void {
  const place = wanted ?? placeNow();
  change();
  goTo(place);
}

// settle gives the folds in root, which are not on the page yet, the state that the reader left them in,
// and what was loaded in them, to be shown until their new lists are there. It returns those to load.
function settle(root: ParentNode): HTMLDetailsElement[] {
  const stale: HTMLDetailsElement[] = [];
  for (const d of foldsIn(root)) {
    const cur = document.getElementById(d.id);
    if (cur instanceof HTMLDetailsElement) {
      d.open = cur.open;
      if (d.open && d.dataset.lazy) {
        if (d.dataset.lazy === "older") kept.shown.set(d.id, rowsOf(cur));
        let body = bodyOf(cur);
        const list = cur.querySelector(":scope > ul");
        if (!body && list) {
          body = newBody();
          body.dataset.listed = "1";
          body.append(list);
        }
        if (body) {
          for (const row of foldsIn(body)) if (root.querySelector("#" + CSS.escape(row.id))) row.remove(); // it is no longer an older one
          d.append(body);
        }
      }
    } else if (kept.open.has(d.id)) d.open = true;
    else if (kept.closed.has(d.id)) d.open = false;
    kept.open.delete(d.id);
    kept.closed.delete(d.id);
    if (d.open && d.dataset.lazy) stale.push(d);
  }
  return stale;
}

const loads = new WeakMap<HTMLDetailsElement, number>(); // each fold's newest load

// load fetches d's list, and those of the folds that are open in it. While it is under way, or when it
// fails, a list that is there already stays. through is a workspace that the older ones are to reach.
async function load(d: HTMLDetailsElement, through = ""): Promise<void> {
  const turn = (loads.get(d) ?? 0) + 1;
  loads.set(d, turn);
  const over = () => !d.isConnected || loads.get(d) !== turn; // a refresh replaced d, or a newer load
  const body = bodyOf(d) ?? newBody();
  if (!body.parentElement) d.append(body);
  const listed = isListed(body);
  if (!listed) body.replaceChildren(note("status", "Loading…"));
  body.setAttribute("aria-busy", "true");
  let url = listURL(d);
  if (d.dataset.lazy === "older") {
    const q = new URLSearchParams();
    const shown = Math.max(rowsOf(d), kept.shown.get(d.id) ?? 0);
    if (shown > PAGE) q.set("limit", String(shown));
    if (through) q.set("through", through);
    if (q.toString()) url += "?" + q;
  }
  let inside: HTMLDetailsElement[] = [];
  try {
    const res = await fetch(url, { cache: "no-store" });
    if (res.status === 401 && !listed) {
      location.href = "/login?next=" + encodeURIComponent(location.pathname);
      return;
    }
    if (!res.ok) throw new Error("status " + res.status);
    const html = await res.text();
    if (over()) return;
    if (!inHand(body)) {
      const next = document.createElement("template");
      next.innerHTML = html;
      changing(() => {
        inside = settle(next.content);
        body.replaceChildren(next.content);
        body.dataset.listed = "1";
      });
      kept.shown.delete(d.id);
    }
  } catch {
    if (over() || listed) return;
    if (!d.open) {
      body.remove(); // opening it again tries again
      return;
    }
    const again = document.createElement("button");
    again.type = "button";
    again.className = "btn ghost sm";
    again.textContent = "Try again";
    again.addEventListener("click", () => {
      d.querySelector("summary")?.focus(); // the button goes
      void load(d, through);
    });
    const failed = note("alert", "Could not load this list. ");
    failed.append(again);
    body.replaceChildren(failed);
  } finally {
    if (!over()) body.removeAttribute("aria-busy");
  }
  await Promise.all(inside.map((f) => load(f)));
}

// showMore adds the next page of older workspaces in place of its button.
async function showMore(button: HTMLButtonElement): Promise<void> {
  const d = button.closest<HTMLDetailsElement>("details[data-lazy=older]");
  const line = button.parentElement;
  if (!d || !line || button.disabled) return;
  button.disabled = true;
  line.querySelector("[role]")?.remove();
  try {
    const res = await fetch(listURL(d) + "?offset=" + rowsOf(d), { cache: "no-store" });
    if (!res.ok) throw new Error("status " + res.status);
    const next = document.createElement("template");
    next.innerHTML = await res.text();
    if (!button.isConnected) return; // a refresh replaced it
    for (const row of foldsIn(next.content)) if (document.getElementById(row.id)) row.remove();
    const first = next.content.querySelector("summary");
    const inside = settle(next.content);
    line.replaceWith(next.content);
    first?.focus({ preventScroll: true });
    for (const f of inside) void load(f);
  } catch {
    button.disabled = false;
    const failed = document.createElement("span");
    failed.setAttribute("role", "alert");
    failed.textContent = " Could not load more.";
    line.append(failed);
  }
}

// follow goes to the workspace that the address names when it is among a host's older ones, which are
// not on the page: it opens their row, as far as that workspace. The browser goes to all others itself.
async function follow(): Promise<void> {
  let id = location.hash.slice(1);
  try {
    id = decodeURIComponent(id);
  } catch {
    // not encoded: as it is
  }
  if (!id.startsWith("ws-") || document.getElementById(id)) return;
  for (const row of document.querySelectorAll<HTMLDetailsElement>("details[data-lazy=older]")) {
    const before = "ws-" + (row.dataset.host ?? "") + "-";
    if (!id.startsWith(before)) continue; // one host's name can begin with another's
    const host = row.parentElement?.closest("details");
    if (host) host.open = true;
    following = true;
    try {
      const loaded = load(row, id.slice(before.length)); // before its toggle asks for the first page
      row.open = true;
      await loaded;
    } finally {
      following = false;
    }
    const at = document.getElementById(id);
    if (!at) continue;
    wanted = null;
    at.scrollIntoView();
    return;
  }
}

function toggled(d: HTMLDetailsElement): void {
  const body = bodyOf(d);
  if (d.open && !body) void load(d);
  if (!d.open && body && !isListed(body) && body.querySelector("[role=alert]")) body.remove(); // opening it again tries again
}

function keep(): void {
  const open = new Set(kept.open);
  const closed = new Set(kept.closed);
  const shown = new Map(kept.shown);
  for (const d of document.querySelectorAll<HTMLDetailsElement>("#tree details[id]")) {
    if (d.open) open.add(d.id);
    else if (!d.dataset.lazy) closed.add(d.id);
    if (d.dataset.lazy === "older" && rowsOf(d)) shown.set(d.id, rowsOf(d));
  }
  try {
    sessionStorage.setItem(KEY, JSON.stringify({ open: [...open], closed: [...closed], shown: [...shown], place: wanted ?? placeNow() }));
  } catch {
    // no room or not allowed: a reload starts afresh
  }
}

// restore opens what was open before a reload, and goes to where the reader was once it is all there.
async function restore(): Promise<boolean> {
  try {
    const was = JSON.parse(sessionStorage.getItem(KEY) ?? "null") as { open: string[]; closed: string[]; shown: [string, number][]; place: Place | null } | null;
    if (!was) return false;
    kept = { open: new Set(was.open), closed: new Set(was.closed), shown: new Map(was.shown) };
    wanted = was.place;
  } catch {
    return false;
  }
  const stale: HTMLDetailsElement[] = [];
  for (const d of document.querySelectorAll<HTMLDetailsElement>("#tree details[id]")) {
    if (kept.open.delete(d.id)) d.open = true;
    if (kept.closed.delete(d.id)) d.open = false;
    if (d.open && d.dataset.lazy) stale.push(d);
  }
  goTo(wanted);
  await Promise.all(stale.map((d) => load(d)));
  // The browser goes to its own idea of the place as the page finishes loading.
  if (document.readyState !== "complete") await new Promise((ok) => addEventListener("load", ok, { once: true }));
  for (let i = 0; i < 2; i++) {
    goTo(wanted);
    await new Promise((ok) => requestAnimationFrame(ok));
  }
  goTo(wanted);
  wanted = null;
  return true;
}

const reloaded = (): boolean => {
  const nav = performance.getEntriesByType?.("navigation")[0] as PerformanceNavigationTiming | undefined;
  return nav?.type === "reload" || nav?.type === "back_forward";
};

export async function mountTree(again = reloaded()): Promise<void> {
  kept = { open: new Set(), closed: new Set(), shown: new Map() };
  wanted = null;
  // toggle does not bubble
  document.addEventListener(
    "toggle",
    (e) => {
      if (e.target instanceof HTMLDetailsElement && e.target.dataset.lazy) toggled(e.target);
    },
    true,
  );
  document.addEventListener("click", (e) => {
    const button = e.target instanceof Element ? e.target.closest<HTMLButtonElement>("button[data-more]") : null;
    if (button) void showMore(button);
  });
  for (const moves of ["wheel", "touchstart", "pointerdown", "keydown"]) {
    document.addEventListener(moves, () => (wanted = null), { passive: true });
  }
  addEventListener("pagehide", keep);
  addEventListener("hashchange", () => void follow());
  if (!again || !(await restore())) await follow();
  // opened before this script ran
  for (const d of document.querySelectorAll<HTMLDetailsElement>("details[data-lazy][open]")) toggled(d);
}

export async function refreshTree(): Promise<void> {
  // an archive or admission edit in hand, or a reload or a link not there yet
  const busy = () => wanted !== null || following || inHand(document) || document.querySelector("form.admission-form:not([hidden])") !== null;
  if (busy()) return;
  try {
    const res = await fetch(location.href, { cache: "no-store" });
    if (!res.ok) return;
    const next = new DOMParser().parseFromString(await res.text(), "text/html").getElementById("tree");
    const tree = document.getElementById("tree");
    if (!next || !tree || busy()) return;
    let stale: HTMLDetailsElement[] = [];
    changing(() => {
      // one that is not in the new tree may have become one of the older ones
      for (const d of tree.querySelectorAll<HTMLDetailsElement>("details.ws[open]")) {
        if (!next.querySelector("#" + CSS.escape(d.id))) kept.open.add(d.id);
      }
      stale = settle(next);
      tree.replaceWith(next);
    });
    for (const d of stale) void load(d);
  } catch {
    // ignore transient refresh failures
  }
}
