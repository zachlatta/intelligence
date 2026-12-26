// While a page loads, only the page before it can still measure the way to the server. So a page whose
// link to another page here is opened asks for a tiny reply every 200 ms until it is unloaded, at the new
// page's first byte, and leaves its notes for the new page to report (POST /api/page-loads).
import type { PageProbe } from "../api/types.gen";

const NOTES = "intelligence.pageProbes"; // in sessionStorage, which stays with the tab
const EVERY_MS = 200;
const FOR_MS = 10_000;
/** How long after the click the new page may start: a slow page takes a moment to let go. */
const START_WITHIN_MS = 2000;

/** Times are Unix ms: on the server's clock for server, else on the browser's. Those that never came are missing. */
interface Note {
  sent: number;
  server?: number;
  back?: number;
}

interface Notes {
  at: number;
  probes: Note[];
}

function save(notes: Notes): void {
  try {
    sessionStorage.setItem(NOTES, JSON.stringify(notes));
  } catch {
    // storage is full or off: this load goes without probes
  }
}

/** opensPage says whether a click opens another page of this site in this tab. */
function opensPage(e: MouseEvent): boolean {
  if (e.defaultPrevented || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return false;
  const link = e.target instanceof Element ? e.target.closest("a[href]") : null;
  if (!(link instanceof HTMLAnchorElement) || link.hasAttribute("download") || (link.target && link.target !== "_self")) return false;
  const to = new URL(link.href, location.href);
  return to.origin === location.origin && to.pathname + to.search !== location.pathname + location.search;
}

/** probeOnLeaving starts the probes when a click opens another page here. */
export function probeOnLeaving(): void {
  let timer: ReturnType<typeof setInterval> | undefined;
  const stop = (): void => clearInterval(timer);
  // on the window, so that a page's own handler, which may open the link itself, has been first
  addEventListener("click", (e) => {
    if (!opensPage(e)) return;
    stop();
    // Date.now, not the page's performance clock, which can stand still while a computer sleeps
    const notes: Notes = { at: Date.now(), probes: [] };
    const probe = async (): Promise<void> => {
      if (Date.now() - notes.at >= FOR_MS) return stop();
      const note: Note = { sent: Date.now() };
      notes.probes.push(note);
      save(notes);
      try {
        const res = await fetch("/api/page-probe", { cache: "no-store" });
        const server = Number(await res.text());
        note.back = Date.now();
        if (res.ok && server > 0) note.server = server;
        save(notes);
      } catch {
        // it never came back, which the note says
      }
    };
    timer = setInterval(() => void probe(), EVERY_MS);
    void probe();
  });
  addEventListener("pagehide", stop);
}

/** takeProbes is what the page before noted while this one loaded, from this page's start, and forgets it. */
export function takeProbes(): PageProbe[] | undefined {
  try {
    const raw = sessionStorage.getItem(NOTES);
    if (!raw) return undefined;
    sessionStorage.removeItem(NOTES);
    const notes = JSON.parse(raw) as Notes;
    const start = performance.timeOrigin;
    const waited = start - notes.at;
    if (!(waited > -100 && waited < START_WITHIN_MS)) return undefined; // of a load that never came to be
    const since = (at: number | undefined): number | null => (at === undefined ? null : Math.round((at - start) * 100) / 100);
    return notes.probes.map((n) => ({ sentMs: since(n.sent) ?? 0, serverAtMs: n.server ?? null, backMs: since(n.back) }));
  } catch {
    return undefined;
  }
}
