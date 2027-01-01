// What's New: every page loads this with its stylesheet. It reads the entries the account has not
// seen through the read-only SQL API (notices of kind release_note). When there are any, the top bar's What's
// New tab shows their count (and says it in its accessible name) and, on other pages, a note under
// the top bar names the newest. Seeing them is a write: POST /api/whats-new/seen with their ids,
// sent when the What's New page shows them (it marks each with data-unseen) or when the note is
// dismissed. A page whose body has data-quiet-whatsnew (the Bots chat app) shows no note.

import { markWhatsNewSeen, querySQLRowsOrNull } from "./api/client";

interface Entry {
  id: string;
  title: string;
}

const seen = (ids: string[]): Promise<void> => markWhatsNewSeen(ids);

async function unseen(): Promise<Entry[]> {
  const rows = await querySQLRowsOrNull("SELECT data->>'note', title FROM notices WHERE kind = 'release_note' AND read_at IS NULL ORDER BY created_at DESC, (data->>'position')::int, data->>'note'").catch(() => null);
  if (!rows) return []; // signed out (the sign-in page), no connection or the database is away: show nothing
  return rows.map((row) => ({ id: String(row[0] ?? ""), title: String(row[1] ?? "") }));
}

// the tab shows the count, and says it in its accessible name: "What's New, 3 unseen"
function setCount(n: number): void {
  const dot = document.getElementById("nav-sw-whatsnew");
  if (dot) {
    dot.hidden = n === 0;
    if (n > 0) dot.title = n + " unseen What's New";
    else dot.removeAttribute("title");
  }
  const link = document.getElementById("nav-whats-new");
  const count = link?.querySelector(".unseen-count") as HTMLElement | null | undefined;
  if (!count) return;
  count.hidden = n === 0;
  count.textContent = n === 0 ? "" : String(n);
  // count is inside link, so link is there
  if (n === 0) link!.removeAttribute("aria-label");
  else link!.setAttribute("aria-label", "What's New, " + n + " unseen");
}

function note(entries: Entry[]): void {
  const top = document.querySelector("header.topbar");
  if (!top || document.querySelector(".whatsnew-note")) return;
  const wrap = document.createElement("div");
  wrap.className = "container";
  const box = document.createElement("div");
  box.className = "whatsnew-note";
  box.setAttribute("role", "status");
  const what = document.createElement("span");
  what.className = "what";
  const b = document.createElement("b");
  b.textContent = "New: " + entries[0]!.title;
  what.append(b);
  if (entries.length > 1) what.append(" and " + (entries.length - 1) + " more");
  const open = document.createElement("a");
  open.className = "btn sm";
  open.href = "/whats-new";
  open.textContent = "See what's new";
  const dismiss = document.createElement("button");
  dismiss.type = "button";
  dismiss.className = "btn sm ghost";
  dismiss.textContent = "Dismiss";
  dismiss.addEventListener("click", async () => {
    dismiss.disabled = true;
    try {
      await seen(entries.map((e) => e.id));
      wrap.remove();
      setCount(0);
    } catch {
      dismiss.disabled = false;
      dismiss.textContent = "Dismiss (failed, try again)";
    }
  });
  box.append(what, open, dismiss);
  wrap.append(box);
  top.after(wrap);
}

async function run(): Promise<void> {
  // the What's New page: what it shows unseen is seen now; its "New" marks stay until the next load
  const shown = [...document.querySelectorAll<HTMLElement>("[data-unseen]")].map((el) => el.dataset.unseen as string);
  if (shown.length) {
    try { await seen(shown); } catch (err) { console.warn(err); }
  }
  const left = (await unseen()).filter((e) => !shown.includes(e.id));
  setCount(left.length);
  // a quiet page (the Bots chat app, data-quiet-whatsnew) keeps only the switcher's dot
  if (left.length && location.pathname !== "/whats-new" && !document.body?.hasAttribute("data-quiet-whatsnew")) note(left);
}

if (document.readyState === "loading") document.addEventListener("DOMContentLoaded", run);
else run();
