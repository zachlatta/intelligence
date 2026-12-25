// The answers a bot's question offers, above the box: one tap, or a number key, sends one as the reader's own
// ordinary message. They never decide a request: what a bot wrote is only words here (engine.choose).

import { useEffect, useRef, type ReactNode, type RefObject } from "react";
import type { BotRosterRow } from "../api/types.gen";
import { answerTo, openReplies } from "./engine";
import { cx, useApp, useEngine } from "./ui";
import { touchOnly } from "./viewport";

/** A number key counts once the answers have been there this long: what was typed as they came was meant for the box. */
const ARMED_MS = 600;

/** keyFor is the answer that a key press picks, from 0; -1 for a press that is not meant for them. */
export function keyFor(e: KeyboardEvent, count: number, box: HTMLTextAreaElement | null): number {
  if (e.defaultPrevented || e.repeat || e.isComposing || e.keyCode === 229 || e.metaKey || e.ctrlKey || e.altKey || e.shiftKey || !/^[1-9]$/.test(e.key)) return -1;
  if (box?.readOnly) return -1; // dictation writes in it
  if (document.querySelector("dialog[open], [aria-modal=true]")) return -1;
  const at = document.activeElement;
  // in the empty box, in the chat, on one of the answers, or nowhere: anywhere else a number means something else
  const here = at === null || at === document.body || at === box || at.matches("[data-chat], [data-quick-reply]");
  const n = Number(e.key) - 1;
  return here && !box?.value && n < count ? n : -1;
}

/** QuickReplies shows the open question's answers. plain: nothing is written or attached in the box, so the number keys pick. */
export function QuickReplies({ bot, threadId, shown, plain, box, onSend }: { bot: BotRosterRow; threadId: string; shown: boolean; plain: boolean; box: RefObject<HTMLTextAreaElement | null>; onSend: () => void }): ReactNode {
  const engine = useEngine();
  const covered = useApp((s) => s.route.page !== "");
  // drawn again when any of what openReplies looks at changes
  useApp((s) => s.threads[threadId]);
  useApp((s) => s.outbox);
  useApp((s) => answerTo(s, threadId));
  const saved = useApp((s) => s.offlineUpdated !== "");
  const open = bot.archived || saved ? null : openReplies(engine.store.get(), threadId);
  const id = open?.message.id ?? 0;
  const pick = (text: string): void => {
    if (engine.choose(bot.id, threadId, id, text)) onSend();
  };
  const latest = useRef({ pick, choices: open?.choices ?? [] });
  latest.current = { pick, choices: open?.choices ?? [] };
  const came = useRef({ id: 0, at: 0 });
  if (came.current.id !== id) came.current = { id, at: performance.now() };
  const keys = id > 0 && shown && plain && !covered;
  useEffect(() => {
    if (!keys) return;
    const press = (e: KeyboardEvent): void => {
      const { choices, pick: send } = latest.current;
      const text = choices[keyFor(e, choices.length, box.current)];
      if (text === undefined || performance.now() - came.current.at < ARMED_MS || touchOnly()) return;
      e.preventDefault();
      send(text);
    };
    document.addEventListener("keydown", press);
    return () => document.removeEventListener("keydown", press);
  }, [keys, id, box]);
  if (!open) return null;
  return (
    <div role="group" aria-label="Quick replies" data-quick-replies={id} className="quick-replies mb-2 overflow-y-auto overscroll-contain rounded-[20px] border border-solid border-line-strong bg-panel p-1.5 shadow-md">
      <p className="px-2.5 pb-1 pt-0.5 text-[12.5px] text-muted">{touchOnly() ? "Tap an answer" : "Pick an answer or press its number"}, or write your own below</p>
      <ul className="flex flex-col gap-0.5">
        {open.choices.map((text, i) => (
          <li key={text}>
            {/* pressing it leaves focus where it is, so a phone's keyboard stays as it was */}
            <button type="button" data-quick-reply onPointerDown={(e) => e.preventDefault()} onClick={() => pick(text)}
              className="tap flex w-full items-center gap-2.5 rounded-[14px] px-2.5 py-1.5 text-left text-[15px] leading-snug text-fg hover:bg-raised active:bg-raised">
              <span aria-hidden="true" className={cx("inline-flex size-6 shrink-0 items-center justify-center rounded-md border border-solid border-line-strong text-[12.5px] font-semibold tabular-nums text-fg-2 transition-opacity", !plain && "pointer-fine:opacity-40")} data-key-hint>{i + 1}</span>
              <span className="min-w-0 wrap-anywhere">{text}</span>
            </button>
          </li>
        ))}
      </ul>
    </div>
  );
}
