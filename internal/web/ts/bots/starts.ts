// Turns that could not start, in the bot's chat (the stream's "starts", bots_starts.go): under the
// message each had, or as a notice of its own for a routine's run, it says in plain words why and
// whether it is being tried again, with a Retry button once it is not.

import type { BotStreamStart } from "../api/types.gen";

/** startLine is the line that says what became of s; retry is called by its Retry button. */
function startLine(s: BotStreamStart, retry: (turnId: string) => void): HTMLElement {
  const el = document.createElement("div");
  el.className = `msg-start ${s.retrying ? "retrying" : "failed"}`;
  el.setAttribute("role", "status");
  el.title = s.detail;
  const who = s.kind === "message" ? "" : s.kind === "goal" ? "This goal's next round" : s.routineName || "A scheduled run";
  const text = document.createElement("span");
  el.append(text);
  if (s.retrying) {
    text.textContent = `${who ? `${who} has not run yet` : "Not answered yet"}: ${s.reason}. Trying again `;
    if (s.retryAt) {
      const time = document.createElement("time");
      time.dateTime = s.retryAt;
      time.dataset.format = "short";
      time.textContent = s.retryAt;
      text.append("at ", time, ".");
    } else {
      text.append("now.");
    }
    return el;
  }
  text.textContent = `${who ? `${who} did not run` : "Not answered"}: ${s.reason}.`;
  if (s.uncertain) text.append(" It may have started, so it was not tried again by itself: check before you retry.");
  if (s.kind === "goal") text.append(" Resume the goal to go on.");
  if (s.canRetry) {
    const btn = document.createElement("button");
    btn.type = "button";
    btn.className = "start-retry";
    btn.textContent = "Retry";
    btn.addEventListener("click", () => {
      btn.disabled = true;
      retry(s.turnId);
    });
    el.append(" ", btn);
  }
  return el;
}

/** showStarts draws starts into the thread log, in place of what it drew before. */
export function showStarts(log: HTMLElement, starts: BotStreamStart[], retry: (turnId: string) => void): void {
  for (const el of log.querySelectorAll(".msg-start, .start-notice")) el.remove();
  for (const s of starts) {
    const line = startLine(s, retry);
    const asked = [...log.querySelectorAll<HTMLElement>(`.msg.user[data-turn-id="${CSS.escape(s.turnId)}"]`)].pop();
    if (asked) {
      asked.querySelector(".msg-meta")?.before(line);
    } else if (s.kind !== "message") {
      const notice = document.createElement("article");
      notice.className = "msg system start-notice";
      notice.append(line);
      const at = Date.parse(s.createdAt);
      const later = [...log.querySelectorAll<HTMLElement>("[data-message-id]")].find((m) => {
        const t = m.querySelector<HTMLTimeElement>(".msg-meta time")?.dateTime ?? "";
        return Date.parse(t) > at;
      });
      if (later) later.before(notice);
      else log.append(notice);
    }
  }
  globalThis.localTime?.scan(log);
}
