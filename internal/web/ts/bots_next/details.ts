// The details of a bot's reply: what it wrote under a line "Details" (internal/bot/details.go). The server
// sends them as one block at the end of the reply's HTML, that line first (botReplyHTML); the app shows the
// line alone, and it opens the rest in place (ReplyText in message.tsx). HTML without the block, as an older
// server sent it or a browser saved it, is shown whole.

import { searchTerms } from "./search";

const START = "<div data-details><p>Details</p>";
const END = "</div>";

/** splitDetails is a reply's HTML in its two parts; details is "" when it has none. */
export function splitDetails(html: string): { view: string; details: string } {
  const at = html.indexOf(START);
  if (at < 0 || !html.endsWith(END)) return { view: html, details: "" };
  return { view: html.slice(0, at), details: html.slice(at + START.length, -END.length) };
}

/** hitInDetails reports whether a search for query that found a reply found some of it past the view. */
export function hitInDetails(view: string, query: string): boolean {
  const terms = searchTerms(query);
  if (!terms.length) return false;
  const tpl = document.createElement("template");
  tpl.innerHTML = view;
  const text = (tpl.content.textContent ?? "").toLowerCase();
  return terms.some((t) => !text.includes(t.toLowerCase()));
}

/** covers reports whether range holds all of text node words. */
function covers(range: Range, words: Node): boolean {
  const all = document.createRange();
  all.selectNodeContents(words);
  return range.compareBoundaryPoints(Range.START_TO_START, all) <= 0 && range.compareBoundaryPoints(Range.END_TO_END, all) >= 0;
}

/** copyWithDetails puts closed details whose line was selected on the clipboard with the rest: a browser leaves out what is closed. */
export function copyWithDetails(e: ClipboardEvent): void {
  const sel = getSelection();
  if (!sel?.rangeCount || sel.isCollapsed || !e.clipboardData || !(e.currentTarget instanceof HTMLElement)) return;
  const range = sel.getRangeAt(0);
  const closed = [...e.currentTarget.querySelectorAll<HTMLDetailsElement>("details[data-reply-details]:not([open])")]
    .filter((d) => {
      const label = d.querySelector("[data-details-label]")?.firstChild;
      return label && covers(range, label);
    });
  if (!closed.length) return;
  for (const d of closed) d.open = true;
  const text = sel.toString();
  const html = document.createElement("div");
  html.append(range.cloneContents());
  for (const d of closed) d.open = false; // in the same task, so nothing is drawn
  for (const d of html.querySelectorAll("details")) d.open = true; // pasted, they show
  e.clipboardData.setData("text/plain", text);
  e.clipboardData.setData("text/html", html.innerHTML);
  e.preventDefault();
}
