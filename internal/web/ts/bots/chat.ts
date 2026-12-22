// The bot page's live chat: it follows GET /api/bots/{id}/stream (bots_stream.go) and shows each
// new message (with the images and files it attaches), the bot's turn state, the running turn's
// reply as its agent writes it (with its tool steps folded into one line) and its agent's
// transcript; its pill composer (with the shared file and image picker), New chat and Stop write
// through /api/bots; the header's thread menu links each thread. Opening it, and each reply that arrives
// while it is in view, marks the bot read (POST /api/bots/{id}/read), clearing its unread badges.
// It follows what is new only while the reader is at the bottom (or inactive).

import { fetchJSON, querySQLRows } from "../api/client";
import { openSSEStream, type SSEStream } from "../api/sse";
import type {
  BotMessage,
  BotMessageRequest,
  BotReadResponse,
  BotSSEEventMap,
  BotStreamActivity,
  BotStreamCard,
  BotStreamMessage,
  BotStreamMessageCards,
  BotStreamStart,
  BotStreamState,
  BotStreamTurn,
  BotThread,
  BotThreadRequest,
  RunStreamBlocks,
} from "../api/types.gen";
import { attachmentDataQuery, cancelTarget, fileQuery, headerStatus, MessageLog, streamURL, toolSummary } from "./logic";
import { renderGoalStrip } from "./goals";
import { showStarts } from "./starts";
import { mountMCPAppCard, type MountedMCPApp } from "./mcp_host";

/** A reader who has not scrolled, touched, typed or moved the pointer for this long is inactive. */
export const INACTIVE_MS = 2 * 60_000;
// How close to the end (px) scrolling down counts as at the bottom.
const NEAR_END = 96;
const ACTIVITY = ["wheel", "touchstart", "touchmove", "pointerdown", "pointermove", "keydown", "input"];

export interface BotChat {
  close(): void;
  readonly state: BotStreamState | null;
}

export interface BotChatOptions {
  botId: string;
  slug: string;
  threadId: string;
  after: number;
  /** say shows progress (or, with warn, a problem). */
  say?: (text: string, warn?: boolean) => void;
  /** go navigates (tests replace it). */
  go?: (url: string) => void;
  /** isActive: the page is in view and focused, so what arrives is read (tests replace it). */
  isActive?: () => boolean;
}

/** author names who wrote a message when it is not plainly you or the bot ("" then). */
function author(m: BotStreamMessage): string {
  if (m.role === "user") {
    if (m.originClass === "external_untrusted") return "agent";
    if (m.originClass === "bot") return "Chief of Staff";
    return "";
  }
  if (m.role === "bot") return m.originClass === "routine" ? "Routine" : "";
  return "";
}

/**
 * messageElement renders one streamed message as the server renders it (bots.html "botmessage"):
 * the prose straight on the canvas (a bubble for yours), then a quiet meta line (who, when, and a
 * Transcript link once its turn's agent is known).
 */
export function messageElement(m: BotStreamMessage): HTMLElement {
  const el = document.createElement("article");
  el.className = `msg ${m.role}${m.originClass === "routine" ? " routine" : ""}`;
  el.dataset.messageId = String(m.id);
  if (m.turnId) el.dataset.turnId = m.turnId;
  const body = document.createElement("div");
  body.className = "md";
  body.innerHTML = m.html; // rendered by the server: raw HTML escaped, unsafe links dropped
  const meta = document.createElement("div");
  meta.className = "msg-meta";
  const who = author(m);
  if (who) {
    const w = document.createElement("span");
    w.className = "msg-who";
    w.textContent = who;
    meta.append(w);
  }
  const time = document.createElement("time");
  time.dateTime = m.createdAt;
  time.dataset.format = "short";
  time.title = m.createdAt;
  time.textContent = m.createdAt;
  meta.append(time);
  el.append(body, meta);
  globalThis.localTime?.scan(el);
  return el;
}

const TOOL_ICON = '<svg class="tool-icon" viewBox="0 0 24 24" width="14" height="14" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M14.7 6.3a4 4 0 0 0-5.4 5.4L3 18l3 3 6.3-6.3a4 4 0 0 0 5.4-5.4l-2.6 2.6-2.4-.6-.6-2.4z"/></svg>';
const CHEVRON = '<svg class="chev" viewBox="0 0 24 24" width="14" height="14" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="m6 9 6 6 6-6"/></svg>';

/**
 * activityElement fills (or makes) the live reply of a running turn: one quiet, folded line for its
 * tool steps (T3 Code's "Ran 2 commands ⌄"), then the reply its agent is writing, as the server
 * rendered it. A line the reader opened stays open as the steps change.
 */
export function activityElement(a: BotStreamActivity, el?: HTMLElement): HTMLElement {
  if (!el) {
    el = document.createElement("article");
    el.className = "msg bot streaming";
    const body = document.createElement("div");
    body.className = "md";
    el.append(body);
  }
  el.dataset.liveTurn = a.turnId;
  const body = el.querySelector<HTMLElement>(".md");
  if (body) {
    body.classList.toggle("thinking", !a.html);
    if (a.html) body.innerHTML = a.html; // rendered by the server: raw HTML escaped, unsafe links dropped
    else body.textContent = "Thinking…";
  }
  const old = el.querySelector<HTMLDetailsElement>(".bot-tools");
  const wasOpen = old?.open ?? false;
  old?.remove();
  const summaryText = toolSummary(a.tools);
  if (summaryText) {
    const box = document.createElement("details");
    box.className = "bot-tools";
    box.open = wasOpen;
    const last = a.tools[a.tools.length - 1];
    if (last?.status === "running" || last?.status === "") box.classList.add("running");
    const summary = document.createElement("summary");
    summary.innerHTML = TOOL_ICON;
    const text = document.createElement("span");
    text.className = "tool-sum";
    text.textContent = summaryText;
    summary.append(text);
    summary.insertAdjacentHTML("beforeend", CHEVRON);
    const list = document.createElement("ul");
    for (const t of a.tools) {
      const li = document.createElement("li");
      li.className = `tool-step ${t.status || "running"}`;
      li.title = t.tool;
      li.textContent = t.label;
      list.append(li);
    }
    box.append(summary, list);
    el.prepend(box);
  }
  return el;
}

/** addCopyButtons gives each code block in root a quiet Copy button (once). */
export function addCopyButtons(root: ParentNode): void {
  for (const pre of root.querySelectorAll<HTMLElement>(".md pre")) {
    if (pre.querySelector(".code-copy")) continue;
    const btn = document.createElement("button");
    btn.type = "button";
    btn.className = "code-copy";
    btn.textContent = "Copy";
    btn.setAttribute("aria-label", "Copy code");
    btn.addEventListener("click", async () => {
      const code = pre.querySelector("code")?.textContent ?? [...pre.childNodes].filter((n) => n !== btn).map((n) => n.textContent).join("");
      try {
        await navigator.clipboard.writeText(code);
        btn.textContent = "Copied";
        btn.classList.add("done");
      } catch {
        btn.textContent = "Copy failed";
      }
      setTimeout(() => {
        btn.textContent = "Copy";
        btn.classList.remove("done");
      }, 1500);
    });
    pre.append(btn);
  }
}

/** readAttachments is the bytes of the attachments ids, by id, as Blobs (read through /api/sql). */
async function readAttachments(ids: string[]): Promise<Map<string, Blob>> {
  const out = new Map<string, Blob>();
  const q = attachmentDataQuery(ids);
  if (!q) return out;
  for (const row of await querySQLRows(q, { redirectOnUnauthorized: true })) {
    const [id, media, b64] = row as [string, string, string];
    const bin = atob(String(b64).replace(/\s/g, ""));
    const bytes = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i);
    out.set(id, new Blob([bytes], { type: media }));
  }
  return out;
}

const PREVIEW_TYPES = ["image/png", "image/jpeg", "image/gif", "image/webp"];

/**
 * showAttachments makes each attachment in root (a .bot-attachment the server rendered from an
 * [attachment:<id>] reference) usable: an image gets its preview, linking to the full image; any
 * other file a button that downloads it. A file's bytes are read only when it is downloaded.
 */
export async function showAttachments(root: ParentNode, say: (text: string, warn?: boolean) => void = () => {}): Promise<void> {
  const chips = [...root.querySelectorAll<HTMLElement>(".bot-attachment[data-attachment-id]:not([data-shown])")];
  const images: HTMLElement[] = [];
  for (const chip of chips) {
    chip.dataset.shown = "1";
    const id = chip.dataset.attachmentId ?? "";
    const name = chip.dataset.name || chip.textContent || "file";
    if (PREVIEW_TYPES.includes(chip.dataset.mediaType ?? "")) {
      images.push(chip);
      continue;
    }
    const btn = document.createElement("button");
    btn.type = "button";
    btn.className = "link";
    btn.textContent = name;
    btn.title = `Download ${name}`;
    btn.addEventListener("click", async () => {
      try {
        const blob = (await readAttachments([id])).get(id);
        if (!blob) throw new Error(`${name} is not available.`);
        const a = document.createElement("a");
        a.href = URL.createObjectURL(blob);
        a.download = name;
        document.body.append(a);
        a.click();
        a.remove();
        setTimeout(() => URL.revokeObjectURL(a.href), 60_000);
      } catch (err) {
        say(err instanceof Error ? err.message : String(err), true);
      }
    });
    chip.replaceChildren(btn);
  }
  if (!images.length) return;
  let blobs: Map<string, Blob>;
  try {
    blobs = await readAttachments(images.map((c) => c.dataset.attachmentId ?? ""));
  } catch {
    return; // the chips keep their names
  }
  for (const chip of images) {
    const blob = blobs.get(chip.dataset.attachmentId ?? "");
    if (!blob) continue;
    const name = chip.dataset.name || chip.textContent || "image";
    const url = URL.createObjectURL(blob);
    const a = document.createElement("a");
    a.href = url;
    a.target = "_blank";
    a.rel = "noopener";
    a.title = `Open ${name}`;
    const img = document.createElement("img");
    img.src = url;
    img.alt = name;
    img.loading = "lazy";
    a.append(img);
    const caption = document.createElement("span");
    caption.textContent = name;
    chip.classList.add("image");
    chip.replaceChildren(a, caption);
  }
}

/** mountBotChat follows the bot's stream into root (the page's main element). */
export function mountBotChat(root: HTMLElement, opts: BotChatOptions): BotChat {
  const say = opts.say ?? (() => {});
  const go = opts.go ?? ((url: string) => (location.href = url));
  const log = root.querySelector<HTMLElement>("#bot-chat");
  const stateEl = root.querySelector<HTMLElement>("#bot-state");
  const cancel = root.querySelector<HTMLButtonElement>("[data-cancel-turn]");
  const live = root.querySelector<HTMLElement>("#bot-live");
  const liveBlocks = live?.querySelector<HTMLElement>("[data-live-blocks]") ?? null;
  const liveLink = live?.querySelector<HTMLAnchorElement>("[data-live-link]") ?? null;
  const liveLabel = live?.querySelector<HTMLElement>("[data-live-label]") ?? null;
  const seen = new MessageLog(
    [...root.querySelectorAll<HTMLElement>("#bot-chat [data-message-id]")].map((el) => Number(el.dataset.messageId)),
  );
  let state: BotStreamState | null = null;
  let turns: BotStreamTurn[] = [];
  let starts: BotStreamStart[] = [];
  let liveAgent = "";
  let bubble: HTMLElement | null = null; // the running turn's live reply (activityElement)
  let bubbleText = ""; // the reply text it shows
  // a turn whose reply was posted, and the text it was writing then: that text is not shown again
  let posted = { turn: "", text: "" };
  const mountedApps = new Map<HTMLElement, MountedMCPApp[]>();

  // While the reader is at the bottom (pinned), the thread stays there as it grows. Scrolled up to
  // read, what they read stays where it is, and the button says when something new came.
  const jump = root.querySelector<HTMLButtonElement>("[data-jump-new]");
  let pinned = true;
  let lastActive = Date.now();
  let seenTop = 0; // the log's scrollTop and scrollHeight when last looked at
  let seenHeight = 0;
  // What a scrolled-up reader has at the top of the view, outermost first, and where in the log it
  // was: the page keeps it there itself, as Safari has no scroll anchoring.
  let anchors: { el: Element; at: number }[] = [];

  const active = (): void => void (lastActive = Date.now());
  for (const type of ACTIVITY) document.addEventListener(type, active, { capture: true, passive: true });

  const follow = (): void => {
    if (!log) return;
    pinned = true;
    anchors = [];
    log.scrollTop = log.scrollHeight;
    seenTop = log.scrollTop;
    seenHeight = log.scrollHeight;
    if (jump) jump.hidden = true;
  };
  const findAnchors = (box: HTMLElement): void => {
    anchors = [];
    const view = box.getBoundingClientRect().top;
    const at = (el: Element): number => el.getBoundingClientRect().top - view + box.scrollTop;
    let after: Element | undefined;
    for (let parent: Element | undefined = box; parent; ) {
      const kids: Element[] = [...parent.children];
      const i = kids.findIndex((k) => k.getBoundingClientRect().bottom > view);
      const el: Element | undefined = kids[i];
      if (!el) break;
      after = kids[i + 1] ?? after;
      anchors.push({ el, at: at(el) });
      parent = el.getBoundingClientRect().top < view ? el : undefined; // cut by the edge: look inside
    }
    // an image or app frame cut by the edge grows downward: hold what follows it
    if (after && anchors.at(-1)?.el.matches("img, iframe")) anchors.push({ el: after, at: at(after) });
  };
  // look notes what the reader did since the last look. Call it before changing the page: scroll
  // events come late, and once the page has grown, its bottom is somewhere else.
  const look = (): void => {
    if (!log) return;
    const top = log.scrollTop;
    const gap = log.scrollHeight - top - log.clientHeight;
    if (top !== seenTop && log.scrollHeight === seenHeight) active(); // moved, and not by a change of the page
    if (gap < 2) pinned = true;
    else if (top < seenTop) pinned = false;
    else if (top > seenTop && gap < NEAR_END) pinned = true;
    if (pinned) {
      if (jump) jump.hidden = true;
    } else {
      const held = anchors.findLast((a) => a.el.isConnected);
      const moved = held ? held.el.getBoundingClientRect().top - log.getBoundingClientRect().top + top - held.at : 0;
      if (Math.abs(moved) >= 1) log.scrollTop = top + moved;
      findAnchors(log);
    }
    seenTop = log.scrollTop;
    seenHeight = log.scrollHeight;
  };
  // changed goes where the reader should be after a change; isNew: it brought something to read.
  const changed = (isNew = false): void => {
    if (pinned) follow();
    else if (isNew && jump) jump.hidden = false;
    if (log) seenHeight = log.scrollHeight;
  };
  log?.addEventListener("scroll", look);
  jump?.addEventListener("click", follow);
  // The log and its messages: images and app frames load and resize, and the composer grows.
  const grew = typeof ResizeObserver === "function" ? new ResizeObserver(() => {
    look();
    changed();
  }) : null;
  if (log) for (const el of [log, ...log.children]) grew?.observe(el);

  const drawer = document.getElementById("bot-page-drawer");
  const drawerTitle = drawer?.querySelector<HTMLElement>("[data-drawer-title]") ?? null;
  const drawerPath = drawer?.querySelector<HTMLElement>("[data-drawer-path]") ?? null;
  const drawerLink = drawer?.querySelector<HTMLAnchorElement>("[data-drawer-link]") ?? null;
  const drawerBody = drawer?.querySelector<HTMLElement>("[data-drawer-body]") ?? null;
  const drawerEdit = drawer?.querySelector<HTMLButtonElement>("[data-drawer-edit]") ?? null;
  // Edit: the workspace's editor opens the page (inspector.ts follows [data-file-path] clicks)
  drawerEdit?.addEventListener("click", () => {
    if (drawer) drawer.hidden = true;
    const workspace = document.getElementById("bot-workspace-drawer");
    if (workspace?.hidden) root.querySelector<HTMLButtonElement>("[data-workspace-toggle]")?.click();
  });
  const closeDrawer = (): void => {
    if (drawer) drawer.hidden = true;
  };
  drawer?.querySelector("[data-drawer-close]")?.addEventListener("click", closeDrawer);
  drawer?.addEventListener("click", (e) => {
    if (e.target === drawer) closeDrawer();
  });
  const onKeyDown = (e: KeyboardEvent): void => {
    if (e.key === "Escape" && drawer && !drawer.hidden) closeDrawer();
  };
  document.addEventListener("keydown", onKeyDown);

  const openPageDrawer = (page: { title?: string; pageName?: string; pagePath?: string; url?: string }): void => {
    if (!drawer || !drawerBody) {
      if (page.url) go(page.url);
      return;
    }
    if (drawerTitle) drawerTitle.textContent = page.title || page.pageName || "Living Page";
    if (drawerPath) drawerPath.textContent = page.pagePath || "";
    if (drawerLink) {
      drawerLink.href = page.url || "#";
      drawerLink.hidden = !page.url;
    }
    if (drawerEdit) {
      drawerEdit.hidden = !page.pagePath;
      if (page.pagePath) drawerEdit.dataset.filePath = page.pagePath;
    }
    drawer.hidden = false;
    const existing = page.pageName
      ? root.querySelector<HTMLElement>(`.living-page[data-page-name="${CSS.escape(page.pageName)}"]`)
      : null;
    if (existing) {
      const clone = existing.cloneNode(true) as HTMLElement;
      clone.querySelector(".page-acts")?.remove();
      drawerBody.innerHTML = clone.innerHTML;
      return;
    }
    drawerBody.textContent = "Loading…";
    if (page.url) {
      void fetch(page.url, { credentials: "same-origin" })
        .then((r) => (r.ok ? r.text() : Promise.reject(new Error(`HTTP ${r.status}`))))
        .then((html) => {
          const parsed = new DOMParser().parseFromString(html, "text/html");
          const md = parsed.querySelector(".perm .md, main .md");
          if (md) {
            drawerBody.innerHTML = md.innerHTML;
            return;
          }
          throw new Error("missing page content");
        })
        .catch(async () => {
          if (!page.pagePath) {
            drawerBody.textContent = "Could not load page.";
            return;
          }
          try {
            const rows = await querySQLRows(fileQuery(opts.botId, page.pagePath), { redirectOnUnauthorized: true });
            const pre = document.createElement("pre");
            pre.textContent = String(rows[0]?.[1] ?? "");
            drawerBody.replaceChildren(pre);
          } catch {
            drawerBody.textContent = "Could not load page.";
          }
        });
    }
  };

  const unmountCards = (msgEl: HTMLElement): void => {
    const prev = mountedApps.get(msgEl);
    if (prev) {
      for (const app of prev) app.destroy();
      mountedApps.delete(msgEl);
    }
  };

  const mountCards = (msgEl: HTMLElement, cards: BotStreamCard[]): void => {
    unmountCards(msgEl);
    let container = msgEl.querySelector<HTMLElement>(".bot-cards");
    if (!cards.length) {
      container?.remove();
      return;
    }
    if (!container) {
      container = document.createElement("div");
      container.className = "bot-cards";
      msgEl.append(container);
    }
    container.replaceChildren();
    const sendCardMessage = async (text: string): Promise<void> => {
      await fetchJSON<BotMessage, BotMessageRequest>(
        "POST",
        `/api/bots/${encodeURIComponent(opts.botId)}/messages`,
        { text, threadId: opts.threadId },
        { redirectOnUnauthorized: true },
      );
    };
    const apps: MountedMCPApp[] = [];
    for (const card of cards) {
      if (card.appUrl) {
        const app = mountMCPAppCard(card, { sendMessage: sendCardMessage });
        apps.push(app);
        container.append(app.element);
      }
    }
    if (apps.length) mountedApps.set(msgEl, apps);
  };

  // The thread menu's living pages open in the slide-over page drawer.
  root.querySelectorAll<HTMLButtonElement>("[data-open-page]").forEach((btn) =>
    btn.addEventListener("click", () => {
      const pageName = btn.dataset.openPage ?? "";
      openPageDrawer({
        title: pageName,
        pageName,
        pagePath: btn.dataset.pagePath ?? `pages/${pageName}.md`,
        url: btn.dataset.pageUrl ?? "",
      });
    }),
  );

  // Hydrate server-rendered message cards on initial page load.
  if (log) {
    for (const msgEl of log.querySelectorAll<HTMLElement>("[data-message-id]")) {
      const slot = msgEl.querySelector<HTMLElement>(".bot-cards[data-cards]");
      if (!slot?.dataset.cards) continue;
      try {
        const parsed = JSON.parse(slot.dataset.cards) as BotStreamCard[];
        if (Array.isArray(parsed)) mountCards(msgEl, parsed);
      } catch {
        // ignore malformed server data
      }
    }
  }

  const dropBubble = (): void => {
    bubble?.remove();
    bubble = null;
  };

  // Reading: the bot is read once the page is in view; a reply that arrives while it is not waits
  // until it is (focus, or the tab shown again).
  const isActive = opts.isActive ?? (() => document.visibilityState === "visible" && document.hasFocus());
  let unread = true;
  const markRead = (): void => {
    if (!unread || !isActive()) return;
    unread = false;
    fetchJSON<BotReadResponse>("POST", `/api/bots/${encodeURIComponent(opts.botId)}/read`, {}).catch(() => {
      unread = true; // try again when next seen
    });
  };
  const seenAgain = (): void => markRead();
  document.addEventListener("visibilitychange", seenAgain);
  window.addEventListener("focus", seenAgain);
  markRead();

  follow();
  if (log) {
    void showAttachments(log, say);
    addCopyButtons(log);
  }

  const composer = root.querySelector<HTMLFormElement>("#bot-composer");
  const showState = (): void => {
    if (!state) return;
    for (const a of root.querySelectorAll<HTMLAnchorElement>("[data-thread-link]")) {
      a.toggleAttribute("data-working", state.workingThreads.includes(new URL(a.href, location.href).searchParams.get("thread") ?? ""));
    }
    if (stateEl) stateEl.textContent = headerStatus(state);
    root.dataset.turn = state.label === "Running" ? "running" : state.label === "Queued" ? "queued" : "";
    const cancellable = cancelTarget(state, turns) !== "";
    if (cancel) cancel.hidden = !cancellable;
    composer?.toggleAttribute("data-busy", cancellable);
    const running = state.label === "Running" && state.agentId !== "";
    if (live) live.hidden = !running;
    if (liveLink && state.agentUrl) liveLink.href = state.agentUrl;
    if (liveLabel) liveLabel.textContent = state.agentStatus === "running" ? "Thinking" : "Working";
    if (!running && liveBlocks) {
      liveBlocks.replaceChildren();
      liveAgent = "";
    }
  };

  const showActivity = (a: BotStreamActivity): void => {
    if (!a.turnId) {
      dropBubble();
      return;
    }
    if (a.turnId === posted.turn && a.text === posted.text) return;
    look();
    if (bubble && bubble.dataset.liveTurn !== a.turnId) dropBubble();
    bubbleText = a.text;
    log?.querySelector("[data-empty-chat]")?.remove();
    const begins = !bubble;
    bubble = activityElement(a, bubble ?? undefined);
    if (begins) grew?.observe(bubble);
    if (bubble.parentElement !== log || log?.lastElementChild !== bubble) log?.append(bubble);
    changed(begins);
  };

  // Turns that could not start: said under their messages, with Retry once given up on (starts.ts).
  const drawStarts = (): void => {
    if (!log) return;
    look();
    showStarts(log, starts, async (turnId) => {
      try {
        await fetchJSON("POST", `/api/bots/${encodeURIComponent(opts.botId)}/turns/${encodeURIComponent(turnId)}/retry`, {},
          { redirectOnUnauthorized: true });
        say(""); // the stream says how it goes
      } catch (err) {
        say(err instanceof Error ? err.message : String(err), true);
        drawStarts(); // its button works again
      }
    });
    look(); // scrolled up, keeps in place what is below a line that came or went
    changed();
  };

  const addMessage = (m: BotStreamMessage): void => {
    if (m.threadId !== opts.threadId || !seen.add(m.id)) return;
    look();
    if (Date.now() - lastActive >= INACTIVE_MS) pinned = true;
    log?.querySelector("[data-empty-chat]")?.remove();
    const el = messageElement(m);
    if (bubble && m.role === "bot" && m.turnId === bubble.dataset.liveTurn) {
      posted = { turn: m.turnId, text: bubbleText };
      const prose = bubble.querySelector(".md");
      for (const a of anchors) if (a.el === prose) a.el = el.querySelector(".md") ?? el; // read on in the posted reply
      dropBubble(); // the posted reply takes its place
    }
    if (bubble && bubble.parentElement === log) log?.insertBefore(el, bubble);
    else log?.append(el);
    if (m.cards?.length) mountCards(el, m.cards);
    linkTranscripts();
    if (starts.length) drawStarts();
    addCopyButtons(el);
    grew?.observe(el);
    changed(true);
    void showAttachments(el, say);
    if (m.role === "bot") {
      unread = true;
      markRead();
    }
  };

  // Each reply whose turn's agent is known gets a quiet Transcript link in its meta line.
  const linkTranscripts = (): void => {
    for (const t of turns) {
      if (!t.agentUrl) continue;
      for (const meta of log?.querySelectorAll<HTMLElement>(`[data-turn-id="${CSS.escape(t.id)}"] .msg-meta`) ?? []) {
        if (meta.querySelector("a[data-transcript]")) continue;
        const a = document.createElement("a");
        a.href = t.agentUrl;
        a.dataset.transcript = "";
        a.target = "_blank";
        a.rel = "noopener";
        a.textContent = "Transcript";
        meta.append(a);
      }
    }
  };

  const updateCards = (ev: BotStreamMessageCards): void => {
    const msgEl = log?.querySelector<HTMLElement>(`[data-message-id="${ev.messageId}"]`);
    if (!msgEl) return;
    look();
    mountCards(msgEl, ev.cards ?? []);
    changed();
  };

  const showBlocks = (b: RunStreamBlocks): void => {
    if (!liveBlocks) return;
    if (b.reset || b.agentId !== liveAgent) {
      liveBlocks.replaceChildren();
      liveAgent = b.agentId;
    }
    for (const el of [...liveBlocks.querySelectorAll<HTMLElement>("[data-seq]")]) {
      if (Number(el.dataset.seq) >= b.from) el.remove();
    }
    for (const blk of b.blocks) {
      const div = document.createElement("div");
      div.dataset.seq = String(blk.seq);
      div.innerHTML = blk.html; // rendered by the server's transcript templates
      liveBlocks.append(div);
    }
    liveBlocks.scrollIntoView?.({ block: "nearest" });
  };

  const stream: SSEStream<BotSSEEventMap> = openSSEStream<BotSSEEventMap>(streamURL(opts.botId, opts.threadId, opts.after), {
    events: ["bot", "turns", "starts", "message", "cards", "blocks", "activity", "ready"],
    on: {
      bot: (s) => {
        state = s;
        showState();
        renderGoalStrip(root, s);
        root.dispatchEvent(new CustomEvent("bot:state", { detail: s }));
      },
      ready: (s) => {
        state = s;
        showState();
        // A turn that ends while the page follows it has its reply posted, then its activity
        // cleared; dropping it sooner would move the reader. This is one that ended unseen.
        if (s.label !== "Running") dropBubble();
        renderGoalStrip(root, s);
      },
      turns: (t) => {
        turns = t.turns;
        showState();
        linkTranscripts();
      },
      starts: (s) => {
        starts = s.starts;
        drawStarts();
      },
      message: addMessage,
      cards: updateCards,
      blocks: showBlocks,
      activity: showActivity,
    },
  });

  const composerBox = composer?.querySelector<HTMLTextAreaElement>("textarea[name=text]") ?? null;
  const isTouchOnly = (): boolean => {
    if (typeof window === "undefined" || typeof window.matchMedia !== "function") return false;
    return window.matchMedia("(pointer: coarse)").matches
      && !window.matchMedia("(pointer: fine)").matches
      && !window.matchMedia("(any-pointer: fine)").matches;
  };
  // the box grows with what is written; the round Send button dims while it is empty
  let hasFiles = (): boolean => false;
  const markEmpty = (): void => {
    composer?.toggleAttribute("data-empty", (composerBox?.value.trim() ?? "") === "" && !hasFiles());
  };
  const autoGrow = (): void => {
    if (!composerBox) return;
    markEmpty();
    look();
    composerBox.style.height = composerBox.value === "" ? "" : "auto";
    if (composerBox.value !== "") composerBox.style.height = Math.min(composerBox.scrollHeight, 176) + "px";
    // measured at its smallest, the box makes the log taller, which can lower its scrollTop: put it back
    if (log && !pinned) log.scrollTop = seenTop;
    changed();
  };
  composerBox?.addEventListener("input", autoGrow);
  // a short placeholder that never clips: "Message Chief…", or "Ask anything" on a phone
  const longPlaceholder = composerBox?.placeholder ?? "";
  const shortPlaceholder = composerBox?.dataset.shortPlaceholder ?? "";
  const narrow = typeof window.matchMedia === "function" ? window.matchMedia("(max-width: 520px)") : null;
  const fitPlaceholder = (): void => {
    if (composerBox && shortPlaceholder) composerBox.placeholder = narrow?.matches ? shortPlaceholder : longPlaceholder;
  };
  fitPlaceholder();
  narrow?.addEventListener?.("change", fitPlaceholder);
  const panel = composer?.querySelector<HTMLElement>("#bot-attachments") ?? null;
  const attachSlot = composer?.querySelector<HTMLElement>("#bot-attach-slot") ?? null;
  // the shared file and image picker (attachments.ts) as the pill's round + button: pick, drop or
  // paste; its chips sit inside the pill; uploads on send
  const files = composer && composerBox && panel && globalThis.imageAttachments
    ? globalThis.imageAttachments(composerBox, composer, { panel, action: attachSlot, compact: true })
    : null;
  if (files) {
    hasFiles = () => files.hasFiles();
    // a picked or removed file changes whether there is anything to send
    if (panel && typeof MutationObserver === "function") new MutationObserver(markEmpty).observe(panel, { childList: true, subtree: true });
  }
  markEmpty();
  composerBox?.addEventListener("keydown", (e) => {
    if (e.key !== "Enter" || e.shiftKey || e.altKey || e.isComposing || e.keyCode === 229 || e.repeat || e.defaultPrevented) return;
    const mod = e.metaKey || e.ctrlKey;
    if (!mod && isTouchOnly()) return;
    e.preventDefault();
    const send = composer?.querySelector<HTMLButtonElement>("button[type=submit]");
    if (send?.disabled) return;
    const words = composerBox.value.trim();
    if (!words && !files?.hasFiles()) return;
    composer?.requestSubmit();
  });
  composer?.addEventListener("submit", async (e) => {
    e.preventDefault();
    const box = composerBox;
    const send = composer.querySelector<HTMLButtonElement>("button[type=submit]");
    if (send?.disabled) return;
    const words = box?.value.trim() ?? "";
    if (!box || (!words && !files?.hasFiles())) return;
    if (send) send.disabled = true;
    files?.setDisabled(true);
    follow();
    try {
      // uploads each file (POST /api/attachments) and adds its [attachment:<id>] reference
      const text = files?.hasFiles() ? await files.prompt(words) : words;
      await fetchJSON<BotMessage, BotMessageRequest>("POST", `/api/bots/${encodeURIComponent(opts.botId)}/messages`,
        { text, threadId: opts.threadId }, { redirectOnUnauthorized: true });
      box.value = "";
      autoGrow();
      files?.clear();
      say(""); // the stream brings the message, rendered, a moment later
    } catch (err) {
      say(err instanceof Error ? err.message : String(err), true); // the files stay picked, to send again
    } finally {
      if (send) send.disabled = false;
      files?.setDisabled(false);
    }
  });

  // New chat: the header's compose icon and the thread menu's item
  root.querySelectorAll<HTMLButtonElement>("[data-new-thread]").forEach((btn) => btn.addEventListener("click", async () => {
    try {
      const th = await fetchJSON<BotThread, BotThreadRequest>("POST", `/api/bots/${encodeURIComponent(opts.botId)}/threads`, { title: "" },
        { redirectOnUnauthorized: true });
      go(`/bots/${encodeURIComponent(opts.slug)}?thread=${encodeURIComponent(th.id)}`);
    } catch (err) {
      say(err instanceof Error ? err.message : String(err), true);
    }
  }));

  // the header's thread menu (a <details> under the bot's name) closes on Escape or a click outside
  const threadMenu = root.querySelector<HTMLDetailsElement>("[data-thread-menu]");
  const closeMenuOutside = (e: MouseEvent): void => {
    if (threadMenu?.open && !threadMenu.contains(e.target as Node | null)) threadMenu.open = false;
  };
  const closeMenuOnEscape = (e: KeyboardEvent): void => {
    if (e.key === "Escape" && threadMenu?.open) {
      threadMenu.open = false;
      threadMenu.querySelector("summary")?.focus();
    }
  };
  document.addEventListener("click", closeMenuOutside);
  document.addEventListener("keydown", closeMenuOnEscape);
  threadMenu?.querySelectorAll("[data-open-page]").forEach((b) => b.addEventListener("click", () => (threadMenu.open = false)));

  cancel?.addEventListener("click", async () => {
    const id = state ? cancelTarget(state, turns) : "";
    if (!id) return;
    cancel.disabled = true;
    try {
      await fetchJSON("POST", `/api/bots/${encodeURIComponent(opts.botId)}/turns/${encodeURIComponent(id)}/cancel`, {},
        { redirectOnUnauthorized: true });
      say("Turn canceled.");
    } catch (err) {
      say(err instanceof Error ? err.message : String(err), true);
    } finally {
      cancel.disabled = false;
    }
  });

  return {
    close: () => {
      for (const type of ACTIVITY) document.removeEventListener(type, active, { capture: true });
      document.removeEventListener("keydown", onKeyDown);
      document.removeEventListener("click", closeMenuOutside);
      document.removeEventListener("keydown", closeMenuOnEscape);
      document.removeEventListener("visibilitychange", seenAgain);
      window.removeEventListener("focus", seenAgain);
      for (const apps of mountedApps.values()) {
        for (const app of apps) app.destroy();
      }
      mountedApps.clear();
      grew?.disconnect();
      stream.close();
    },
    get state() {
      return state;
    },
  };
}
