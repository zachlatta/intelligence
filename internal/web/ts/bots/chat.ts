// The bot page's live chat: it follows GET /api/bots/{id}/stream (bots_stream.go) and shows each
// new message, the bot's turn state, and the running turn's agent's activity; its composer, New
// thread, thread switcher and Cancel turn write through /api/bots.

import { fetchJSON } from "../api/client";
import { openSSEStream, type SSEStream } from "../api/sse";
import type {
  BotMessage,
  BotMessageRequest,
  BotSSEEventMap,
  BotStreamMessage,
  BotStreamState,
  BotStreamTurn,
  BotThread,
  BotThreadRequest,
  RunStreamBlocks,
} from "../api/types.gen";
import { cancelTarget, MessageLog, stateText, streamURL } from "./logic";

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
}

function author(m: BotStreamMessage): string {
  if (m.role === "user") return m.originClass === "external_untrusted" ? "agent" : "You";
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

  const follow = (): void => {
    if (log) log.scrollTop = log.scrollHeight;
  };
  follow();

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
  };

  const addMessage = (m: BotStreamMessage): void => {
    if (m.threadId !== opts.threadId || !seen.add(m.id)) return;
    log?.querySelector("[data-empty-chat]")?.remove();
    log?.append(messageElement(m));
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
    events: ["bot", "turns", "message", "blocks", "ready"],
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
      blocks: showBlocks,
    },
  });

  const composer = root.querySelector<HTMLFormElement>("#bot-composer");
  composer?.addEventListener("submit", async (e) => {
    e.preventDefault();
    const box = composer.querySelector<HTMLTextAreaElement>("textarea[name=text]");
    const send = composer.querySelector<HTMLButtonElement>("button[type=submit]");
    const text = box?.value.trim() ?? "";
    if (!text || !box) return;
    if (send) send.disabled = true;
    try {
      await fetchJSON<BotMessage, BotMessageRequest>("POST", `/api/bots/${encodeURIComponent(opts.botId)}/messages`,
        { text, threadId: opts.threadId }, { redirectOnUnauthorized: true });
      box.value = "";
      say(""); // the stream brings the message, rendered, a moment later
    } catch (err) {
      say(err instanceof Error ? err.message : String(err), true);
    } finally {
      if (send) send.disabled = false;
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
    close: () => stream.close(),
    get state() {
      return state;
    },
  };
}
