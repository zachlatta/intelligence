// The bot pages: the roster (/bots) and a bot's chat and inspector (/bots/{slug}). Reads are the
// server-rendered page, its live stream (GET /api/bots/{id}/stream) and read-only SQL; every change
// goes through /api/bots. See bots/chat.ts, bots/inspector.ts and bots/roster.ts.

import { mountBotChat } from "./bots/chat";
import { mountGoals } from "./bots/goals";
import { mountInspector } from "./bots/inspector";
import { mountRoster, mountRosterSearch } from "./bots/roster";

function say(text: string, warn?: boolean): void {
  const progress = document.getElementById("progress");
  if (!progress) {
    if (warn) alert(text);
    return;
  }
  progress.textContent = text;
  progress.className = warn ? "progress warn" : "progress meta";
}

function start(): void {
  const main = document.querySelector<HTMLElement>("main[data-page]");
  if (!main) return;
  if (main.dataset.page === "bots") {
    mountRoster(main, say);
    return;
  }
  if (main.dataset.page !== "bot") return;
  mountRosterSearch(main);
  const botId = main.dataset.botId ?? "";
  mountInspector(main, botId, say);
  const goals = mountGoals(main, botId, say);
  main.addEventListener("bot:state", () => {
    const drawer = main.querySelector<HTMLElement>("#bot-workspace-drawer");
    const tab = main.querySelector<HTMLButtonElement>('[data-tab="goals"]');
    if (drawer && !drawer.hidden && tab?.getAttribute("aria-selected") === "true") {
      void goals.refresh();
    }
  });
  if (main.hasAttribute("data-archived")) return;
  mountBotChat(main, {
    botId,
    slug: main.dataset.botSlug ?? "",
    threadId: main.dataset.threadId ?? "",
    after: Number(main.dataset.after ?? "0"),
    say,
  });
  const composer = document.getElementById("bot-composer");
  const actionsRow = document.getElementById("bot-composer-actions") ?? composer;
  const text = document.getElementById("bot-text");
  const mic = document.getElementById("dictate");
  const tokenPath = composer?.dataset.dictation;
  const dictation = (window as unknown as { dictation?: (o: Record<string, unknown>) => void }).dictation;
  if (tokenPath && text && mic && actionsRow && composer instanceof HTMLFormElement && dictation) {
    dictation({
      text,
      tokenPath,
      mic,
      row: actionsRow,
      large: true,
      label: () => "Send",
      send: () => composer.requestSubmit(),
      warn: (m: string) => say(m, true),
    });
  }
}

// After every deferred script (dictation.js comes after this one) has run.
if (document.readyState === "complete") start();
else document.addEventListener("DOMContentLoaded", start);
