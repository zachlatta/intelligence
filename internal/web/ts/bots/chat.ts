// The bot page's live chat: it follows GET /api/bots/{id}/stream (bots_stream.go) and shows each
// new message (with the images and files it attaches), the bot's turn state, the running turn's
// reply as its agent writes it (a live bubble with its tool steps) and its agent's transcript; its composer (with the shared file and image picker), New thread,
// thread switcher and Cancel turn write through /api/bots. Opening it, and each reply that arrives
// while it is in view, marks the bot read (POST /api/bots/{id}/read), clearing its unread badges.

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
  BotStreamState,
  BotStreamTurn,
  BotThread,
  BotThreadRequest,
  RunStreamBlocks,
} from "../api/types.gen";
import { attachmentDataQuery, cancelTarget, fileQuery, MessageLog, stateText, streamURL } from "./logic";
import { mountMCPAppCard, renderPageCard, type MountedMCPApp } from "./mcp_host";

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

function author(m: BotStreamMessage): string {
  if (m.role === "user") {
    if (m.originClass === "external_untrusted") return "agent";
    if (m.originClass === "bot") return "Chief of Staff";
    return "You";
  }
  if (m.role === "bot") return m.originClass === "routine" ? "Bot · routine" : "Bot";
  return "System";
}

/** messageElement renders one streamed message as the server renders it (bots.html "botmessage"). */
export function messageElement(m: BotStreamMessage): HTMLElement {
  const el = document.createElement("article");
  el.className = `msg ${m.role}${m.originClass === "routine" ? " routine" : ""}`;
  el.dataset.messageId = String(m.id);
  const head = document.createElement("header");
  const who = document.createElement("span");
  who.textContent = author(m);
  const time = document.createElement("time");
  time.dateTime = m.createdAt;
  time.dataset.format = "short";
  time.title = m.createdAt;
  time.textContent = m.createdAt;
  head.append(who, time);
  const body = document.createElement("div");
  body.className = "md";
  body.innerHTML = m.html; // rendered by the server: raw HTML escaped, unsafe links dropped
  el.append(head, body);
  return el;
}

/**
 * activityElement fills (or makes) the live bubble of a running turn: the reply its agent is
 * writing, as the server rendered it, and its latest tool steps as pills, behind a summary of the
 * newest one.
 */
export function activityElement(a: BotStreamActivity, el?: HTMLElement): HTMLElement {
  if (!el) {
    el = document.createElement("article");
    el.className = "msg bot streaming";
    const head = document.createElement("header");
    const who = document.createElement("span");
    who.textContent = "Bot · writing…";
    head.append(who);
    const body = document.createElement("div");
    body.className = "md";
    el.append(head, body);
  }
  el.dataset.liveTurn = a.turnId;
  const body = el.querySelector<HTMLElement>(".md");
  if (body) {
    if (a.html) body.innerHTML = a.html; // rendered by the server: raw HTML escaped, unsafe links dropped
    else body.textContent = "Thinking…";
  }
  el.querySelector(".bot-tools")?.remove();
  const last = a.tools[a.tools.length - 1];
  if (last) {
    const box = document.createElement("details");
    box.className = "bot-tools";
    const summary = document.createElement("summary");
    summary.textContent = a.tools.length > 1 ? `${last.label} · ${a.tools.length} steps` : last.label;
    const list = document.createElement("ul");
    for (const t of a.tools) {
      const li = document.createElement("li");
      li.className = `tool-pill ${t.status || "running"}`;
      li.title = t.tool;
      li.textContent = t.label;
      list.append(li);
    }
    box.append(summary, list);
    el.append(box);
  }
  return el;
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
  const labels = root.querySelectorAll<HTMLElement>("[data-bot-label]");
  const seen = new MessageLog(
    [...root.querySelectorAll<HTMLElement>("#bot-chat [data-message-id]")].map((el) => Number(el.dataset.messageId)),
  );
  let state: BotStreamState | null = null;
  let turns: BotStreamTurn[] = [];
  let liveAgent = "";
  let bubble: HTMLElement | null = null; // the running turn's live reply (activityElement)
  let bubbleText = ""; // the reply text it shows
  // a turn whose reply was posted, and the text it was writing then: that text is not shown again
  let posted = { turn: "", text: "" };
  const mountedApps = new Map<HTMLElement, MountedMCPApp[]>();

  const drawer = document.getElementById("bot-page-drawer");
  const drawerTitle = drawer?.querySelector<HTMLElement>("[data-drawer-title]") ?? null;
  const drawerPath = drawer?.querySelector<HTMLElement>("[data-drawer-path]") ?? null;
  const drawerLink = drawer?.querySelector<HTMLAnchorElement>("[data-drawer-link]") ?? null;
  const drawerBody = drawer?.querySelector<HTMLElement>("[data-drawer-body]") ?? null;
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

  const openPageDrawer = (card: BotStreamCard): void => {
    if (!drawer || !drawerBody) {
      if (card.url) go(card.url);
      return;
    }
    if (drawerTitle) drawerTitle.textContent = card.title || card.pageName || "Living Page";
    if (drawerPath) drawerPath.textContent = card.pagePath || "";
    if (drawerLink) {
      drawerLink.href = card.url || "#";
      drawerLink.hidden = !card.url;
    }
    drawer.hidden = false;
    const existing = card.pageName
      ? root.querySelector<HTMLElement>(`.living-page[data-page-name="${CSS.escape(card.pageName)}"]`)
      : null;
    if (existing) {
      const clone = existing.cloneNode(true) as HTMLElement;
      clone.querySelector("p.meta:last-child")?.remove();
      drawerBody.innerHTML = clone.innerHTML;
      return;
    }
    drawerBody.textContent = "Loading…";
    if (card.url) {
      void fetch(card.url, { credentials: "same-origin" })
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
          if (!card.pagePath) {
            drawerBody.textContent = card.excerpt || "Could not load page.";
            return;
          }
          try {
            const rows = await querySQLRows(fileQuery(opts.botId, card.pagePath), { redirectOnUnauthorized: true });
            const pre = document.createElement("pre");
            pre.textContent = String(rows[0]?.[1] ?? card.excerpt ?? "");
            drawerBody.replaceChildren(pre);
          } catch {
            drawerBody.textContent = card.excerpt || "Could not load page.";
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
      if (card.kind === "mcp_app" && card.appUrl) {
        const app = mountMCPAppCard(card, { sendMessage: sendCardMessage });
        apps.push(app);
        container.append(app.element);
      } else if (card.kind === "page") {
        container.append(renderPageCard(card, openPageDrawer));
      }
    }
    if (apps.length) mountedApps.set(msgEl, apps);
  };

  // Quick Living Page pills in the chat header open the slide-over page drawer smoothly.
  root.querySelectorAll<HTMLButtonElement>("[data-open-page]").forEach((btn) =>
    btn.addEventListener("click", () => {
      const pageName = btn.dataset.openPage ?? "";
      openPageDrawer({
        id: "",
        kind: "page",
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

  const follow = (): void => {
    if (log) log.scrollTop = log.scrollHeight;
  };
  follow();
  if (log) void showAttachments(log, say);

  const showState = (): void => {
    if (!state) return;
    if (stateEl) stateEl.textContent = stateText(state);
    labels.forEach((el) => {
      el.textContent = state?.label ?? "";
      el.className = "badge" + (state?.label === "Running" ? " green" : state?.label === "Queued" ? " orange" : "");
    });
    if (cancel) cancel.hidden = cancelTarget(state, turns) === "";
    const running = state.label === "Running" && state.agentId !== "";
    if (live) live.hidden = !running;
    if (liveLink && state.agentUrl) liveLink.href = state.agentUrl;
    if (liveLabel) liveLabel.textContent = state.agentStatus === "running" ? "Working · thinking…" : "Working";
    if (!running && liveBlocks) {
      liveBlocks.replaceChildren();
      liveAgent = "";
    }
    if (state.label !== "Running") dropBubble();
  };

  const showActivity = (a: BotStreamActivity): void => {
    if (!a.turnId) {
      dropBubble();
      return;
    }
    if (a.turnId === posted.turn && a.text === posted.text) return;
    if (bubble && bubble.dataset.liveTurn !== a.turnId) dropBubble();
    bubbleText = a.text;
    log?.querySelector("[data-empty-chat]")?.remove();
    bubble = activityElement(a, bubble ?? undefined);
    if (bubble.parentElement !== log || log?.lastElementChild !== bubble) log?.append(bubble);
    follow();
  };

  const addMessage = (m: BotStreamMessage): void => {
    if (m.threadId !== opts.threadId || !seen.add(m.id)) return;
    log?.querySelector("[data-empty-chat]")?.remove();
    const el = messageElement(m);
    if (bubble && m.role === "bot" && m.turnId === bubble.dataset.liveTurn) {
      posted = { turn: m.turnId, text: bubbleText };
      dropBubble(); // the posted reply takes its place
    }
    if (bubble && bubble.parentElement === log) log?.insertBefore(el, bubble);
    else log?.append(el);
    if (m.cards?.length) mountCards(el, m.cards);
    follow();
    void showAttachments(el, say);
    if (m.role === "bot") {
      unread = true;
      markRead();
    }
  };

  const updateCards = (ev: BotStreamMessageCards): void => {
    const msgEl = log?.querySelector<HTMLElement>(`[data-message-id="${ev.messageId}"]`);
    if (!msgEl) return;
    mountCards(msgEl, ev.cards ?? []);
    follow();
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
    events: ["bot", "turns", "message", "cards", "blocks", "activity", "ready"],
    on: {
      bot: (s) => {
        state = s;
        showState();
      },
      ready: (s) => {
        state = s;
        showState();
      },
      turns: (t) => {
        turns = t.turns;
        showState();
      },
      message: addMessage,
      cards: updateCards,
      blocks: showBlocks,
      activity: showActivity,
    },
  });

  const composer = root.querySelector<HTMLFormElement>("#bot-composer");
  const composerBox = composer?.querySelector<HTMLTextAreaElement>("textarea[name=text]") ?? null;
  const isTouchOnly = (): boolean => {
    if (typeof window === "undefined" || typeof window.matchMedia !== "function") return false;
    return window.matchMedia("(pointer: coarse)").matches
      && !window.matchMedia("(pointer: fine)").matches
      && !window.matchMedia("(any-pointer: fine)").matches;
  };
  const autoGrow = (): void => {
    if (!composerBox) return;
    composerBox.style.height = "auto";
    composerBox.style.height = Math.min(composerBox.scrollHeight, 176) + "px";
  };
  composerBox?.addEventListener("input", autoGrow);
  const panel = composer?.querySelector<HTMLElement>("#bot-attachments") ?? null;
  // the shared file and image picker (attachments.ts): pick, drop or paste; uploads on send
  const files = composer && composerBox && panel && globalThis.imageAttachments
    ? globalThis.imageAttachments(composerBox, composer, { panel })
    : null;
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

  root.querySelector<HTMLButtonElement>("[data-new-thread]")?.addEventListener("click", async () => {
    try {
      const th = await fetchJSON<BotThread, BotThreadRequest>("POST", `/api/bots/${encodeURIComponent(opts.botId)}/threads`, { title: "" },
        { redirectOnUnauthorized: true });
      go(`/bots/${encodeURIComponent(opts.slug)}?thread=${encodeURIComponent(th.id)}`);
    } catch (err) {
      say(err instanceof Error ? err.message : String(err), true);
    }
  });

  root.querySelector<HTMLSelectElement>("[data-thread-switch]")?.addEventListener("change", (e) => {
    const v = (e.target as HTMLSelectElement).value;
    go(`/bots/${encodeURIComponent(opts.slug)}?thread=${encodeURIComponent(v)}`);
  });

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
      document.removeEventListener("keydown", onKeyDown);
      document.removeEventListener("visibilitychange", seenAgain);
      window.removeEventListener("focus", seenAgain);
      for (const apps of mountedApps.values()) {
        for (const app of apps) app.destroy();
      }
      mountedApps.clear();
      stream.close();
    },
    get state() {
      return state;
    },
  };
}
