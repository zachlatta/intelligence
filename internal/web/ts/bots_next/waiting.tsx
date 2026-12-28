// The reader's message that waits for its turn, "Next, after this reply": Send now, Edit and Remove under
// it, and the box it is changed in. The server has the last word on whether it still waits (engine.ts).

import { useLayoutEffect, useRef, useState, type ReactNode } from "react";
import { flushSync } from "react-dom";
import type { BotStreamMessage } from "../api/types.gen";
import { splitFiles } from "./outbox";
import { cx, useApp, useEngine, type Chat } from "./ui";
import { touchOnly } from "./viewport";

const PILL = "tap inline-flex items-center justify-center rounded-full border border-solid border-line-strong px-3 py-0.5 text-[13px] font-medium text-fg hover:bg-raised disabled:opacity-60 pointer-coarse:min-w-11 pointer-coarse:px-3.5";

const FAINT = "!border-dashed !text-muted";
const HEARD = "The bot's other work has heard this message already, so it stays as it was. A new message can correct it.";

/**
 * useBusy is whether the server is being asked, and what asks it. Its answer is drawn at once, so the buttons
 * must work again at once too: left to React, that comes in a later task, and a press before it does nothing.
 */
function useBusy(): [boolean, (fn: () => Promise<void>) => void] {
  const [busy, setBusy] = useState(false);
  return [busy, (fn) => {
    setBusy(true);
    void fn().finally(() => flushSync(() => setBusy(false)));
  }];
}

/** WaitingControls change a message that waits. A button that cannot do it now is faint, and says why. */
export function WaitingControls({ chat, message }: { chat: Chat; message: BotStreamMessage }): ReactNode {
  const engine = useEngine();
  const [busy, run] = useBusy();
  const files = splitFiles(message.body).files !== "";
  const notNow = useApp((s) => s.threads[chat.threadId]?.bot?.notNow ?? "");
  const why = files ? "A message with files cannot join a reply under way. It goes next." : notNow;
  const heard = useApp((s) => (s.threads[chat.threadId]?.bot?.heardTo ?? 0) >= message.id);
  const edit = (): void => {
    engine.haptics.play("tick");
    // within the tap itself: a phone opens its keyboard only for a box focused there
    flushSync(() => engine.edit(message.id, { text: splitFiles(message.body).words, was: message.body }));
    const box = document.querySelector<HTMLTextAreaElement>(`section[data-shown] [data-edit="${message.id}"] textarea`);
    box?.focus({ preventScroll: true });
    box?.setSelectionRange(box.value.length, box.value.length);
  };
  return (
    <div className="mt-1 flex flex-wrap justify-end gap-1.5" role="group" aria-label="This message waits" data-waiting>
      <button type="button" disabled={busy} aria-disabled={why !== "" || undefined} title={why || "Put it into the reply the bot is working on now"}
        className={cx(PILL, why && FAINT)} onClick={() => (why ? engine.say(why) : run(() => engine.sendNow(chat.bot.id, message)))}>Send now</button>
      <button type="button" disabled={busy} aria-disabled={heard || undefined} title={heard ? HEARD : undefined}
        className={cx(PILL, heard && FAINT)} onClick={() => (heard ? engine.say(HEARD) : edit())}>Edit</button>
      <button type="button" disabled={busy} aria-disabled={heard || undefined} title={heard ? HEARD : undefined}
        className={cx(PILL, heard && FAINT)} onClick={() => (heard ? engine.say(HEARD) : run(() => engine.removeWaiting(chat.bot.id, message)))}>Remove</button>
    </div>
  );
}

/** EditWaiting is the box a message that waits is changed in. waits: it still does; once it does not, what was typed can go as a new message. */
export function EditWaiting({ chat, message, waits: queued }: { chat: Chat; message: BotStreamMessage; waits: boolean }): ReactNode {
  const engine = useEngine();
  const e = useApp((s) => s.editing[message.id]);
  const box = useRef<HTMLTextAreaElement>(null);
  const [busy, run] = useBusy();
  const heard = useApp((s) => (s.threads[chat.threadId]?.bot?.heardTo ?? 0) >= message.id) || e?.heard === true;
  const waits = queued && !heard;
  const text = e?.text ?? "";
  useLayoutEffect(() => {
    const el = box.current;
    if (!el) return;
    el.style.height = "auto";
    el.style.height = `${Math.min(el.scrollHeight, 220)}px`;
  }, [text]);
  if (!e) return null;
  const { files } = splitFiles(e.was);
  const nothing = !text.trim() && (!files || !waits);
  const save = (): void => {
    if (nothing || busy) return;
    if (!waits) {
      engine.sendEdit(chat.bot.id, message);
      return;
    }
    run(() => engine.saveEdit(chat.bot.id, message));
  };
  const note = queued && heard ? "The bot's other work has heard this message already, so it stays as it was. You can send your words as a new one."
    : !waits ? "The bot already has this message, so it stays as it was. You can send your words as a new one."
    : e.changed ? `This message was changed somewhere else. It now says: “${splitFiles(e.was).words}”`
      : files ? "Its files stay with it." : "";
  return (
    <div className="w-[32rem] max-w-full" data-edit={message.id}>
      <textarea ref={box} rows={1} value={text} aria-label="Edit your message" aria-describedby={note ? `edit-note-${message.id}` : undefined}
        className="block !min-h-11 w-full resize-none rounded-[20px] border border-solid border-line-strong bg-panel px-4 py-2.5 text-[15px] leading-normal text-fg focus:border-fg focus:!shadow-none pointer-coarse:text-base"
        onChange={(ev) => engine.edit(message.id, { ...e, text: ev.target.value })}
        onKeyDown={(ev) => {
          const n = ev.nativeEvent;
          if (n.isComposing || n.keyCode === 229) return;
          if (ev.key === "Escape") {
            ev.stopPropagation();
            engine.edit(message.id, null);
          } else if (ev.key === "Enter" && !ev.shiftKey && !ev.altKey && !n.repeat && (ev.metaKey || ev.ctrlKey || !touchOnly())) {
            ev.preventDefault(); // also keeps submitkeys.js from sending it
            save();
          }
        }} />
      {note && <p id={`edit-note-${message.id}`} role="status" className="mt-1.5 text-right text-[13px] text-fg-2 wrap-anywhere" data-edit-note>{note}</p>}
      <div className="mt-1.5 flex flex-wrap justify-end gap-1.5">
        <button type="button" className={PILL} onClick={() => engine.edit(message.id, null)}>Cancel</button>
        <button type="button" disabled={nothing || busy} className={cx(PILL, "border-accent bg-accent !text-on-accent hover:bg-accent")} onClick={save}>
          {waits ? (e.changed ? "Save mine instead" : "Save") : "Send as a new message"}
        </button>
      </div>
    </div>
  );
}
