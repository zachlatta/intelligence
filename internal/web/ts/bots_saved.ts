// The static page can paint the end of a saved chat before the deferred scripts
// start React. React replaces these inert rows on its first commit. Use the same
// cache validation and server-rendered message HTML as the chat itself.
import { splitDetails } from "./bots_next/details";
import { patchHTML } from "./bots_next/html";
import { browserStore, ScrollPlaces } from "./bots_next/memory";
import { OfflineCache } from "./bots_next/offline_cache";
import { parseRoute } from "./bots_next/router";

function showSaved(root: HTMLElement): HTMLElement | undefined {
  const route = parseRoute(location);
  if (!route.bot || route.tab || route.page || !navigator.onLine) return;
  const snap = new OfflineCache(browserStore(() => localStorage)).load(route, 10);
  if (!snap) return;
  const bot = snap.roster.find((b) => b.id === route.bot || (!b.archived && b.slug === route.bot));
  if (!bot) return;
  const id = route.thread || bot.defaultThreadId;
  if (!new ScrollPlaces(browserStore(() => sessionStorage)).get(id).end) return;
  const messages = snap.threads[id]?.messages;
  if (!messages?.length) return;
  // The app opens the copy at a message that is in it, or before it. One newer than all of it comes later: until then its end shows.
  if (route.message && messages.some((m) => m.id >= route.message)) return;

  const pane = document.createElement("section");
  pane.className = "saved-chat";
  pane.inert = true;
  pane.dataset.shown = "true";
  pane.dataset.pane = id;
  const header = document.createElement("header");
  header.textContent = bot.name;
  const status = document.createElement("span");
  status.dataset.updating = "";
  status.textContent = "Updating…";
  header.append(status);
  const log = document.createElement("div");
  let size = 0;
  for (const m of messages.reverse()) {
    // Leave cards, posts and folded conversations to the full chat.
    if (m.threadId !== id || m.betweenBots || m.cards?.length || m.post || (m.role !== "bot" && !m.fromOwner)) break;
    const html = splitDetails(m.html).view;
    if (!html) break;
    const row = document.createElement("article");
    row.dataset.messageId = String(m.id);
    row.className = m.role === "bot" ? "prose" : "prose on-raised";
    patchHTML(row, html);
    log.prepend(row);
    size += html.length;
    if (size >= 3000) break;
  }
  if (!size) return;
  pane.append(header, log);
  document.body.dataset.view = "chat";
  root.append(pane);
  return pane;
}

const root = document.getElementById("bots-next");
if (root?.dataset.offlineShell === "saved") {
  const start = (): void => navigator.serviceWorker?.controller?.postMessage({ type: "start-app" });
  const pane = showSaved(root);
  if (!pane || document.visibilityState !== "visible") start();
  else requestAnimationFrame(() => setTimeout(() => {
    if (pane.isConnected) performance.mark("bots-saved-painted");
    start();
  }));
}
