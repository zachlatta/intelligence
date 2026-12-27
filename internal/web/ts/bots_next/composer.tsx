// The box a message is written in: one per thread, so its words and files wait there while another
// is shown. The browser owns the text (the box is not controlled by React), which keeps typing
// instant, and lets dictation.js write into it.

import { useEffect, useLayoutEffect, useRef, useState, type ReactNode } from "react";
import type { BotRosterRow } from "../api/types.gen";
import { addFiles, clipboardFiles, dropPick, LIMITS, type Picked } from "./attachments";
import { threadCancelTarget } from "./chatstate";
import { answerTo } from "./engine";
import { openLightbox } from "./lightbox";
import { QuickReplies } from "./quick_replies";
import { cx, Icon, IconButton, useApp, useEngine } from "./ui";
import { touchOnly } from "./viewport";

const MAX_HEIGHT = 176;

export function Composer(props: { bot: BotRosterRow; threadId: string; shown: boolean; onSend: () => void; resizing: (fn: () => void) => void }): ReactNode {
  const { bot, threadId, shown } = props;
  const engine = useEngine();
  const box = useRef<HTMLTextAreaElement>(null);
  const row = useRef<HTMLDivElement>(null);
  const mic = useRef<HTMLButtonElement>(null);
  const picker = useRef<HTMLInputElement>(null);
  const [empty, setEmpty] = useState(engine.drafts.get(threadId).trim() === "");
  const [loading, setLoading] = useState(engine.drafts.loading(threadId));
  const [omitted, setOmitted] = useState(() => engine.drafts.omitted(threadId));
  const unavailable = loading ? [] : engine.drafts.unavailable(threadId);
  const blocked = loading || unavailable.length > 0;
  const waitingFiles = engine.drafts.waitingFiles;
  const [files, setFiles] = useState<Picked[]>(() => waitingFiles.get(threadId) ?? []);
  const [refused, setRefused] = useState<string[]>([]);
  const [dropping, setDropping] = useState(false);
  const canStop = useApp((s) => {
    if (s.offlineUpdated) return false;
    const t = s.threads[threadId];
    return t !== undefined && threadCancelTarget(t) !== "";
  });
  const nothing = empty && !files.length && !blocked;
  const answering = useApp((s) => answerTo(s, threadId));

  const fit = (): void => {
    const el = box.current;
    if (!el) return;
    // measuring it makes it one line for a moment, which moves the chat above
    props.resizing(() => {
      el.style.height = "auto";
      el.style.height = el.value ? `${Math.min(el.scrollHeight, MAX_HEIGHT)}px` : "";
    });
  };

  const dismissOmitted = (): void => {
    engine.drafts.dismissOmitted(threadId);
    setOmitted([]);
  };
  const restore = (): void => {
    setLoading(true);
    void engine.drafts.restore(threadId).then(() => {
      setFiles(engine.drafts.files(threadId));
      setLoading(false);
    });
  };

  const submit = (fromDictation = false): void => {
    const el = box.current;
    const text = el?.value.trim() ?? "";
    if (!el || blocked || (!text && !files.length)) return;
    engine.send(bot.id, threadId, text, files, fromDictation ? { silent: true } : undefined).catch(() => {}); // the message itself says so
    el.value = "";
    el.dispatchEvent(new Event("input"));
    dismissOmitted();
    files.forEach(dropPick);
    engine.drafts.setFiles(bot.id, threadId, []);
    setFiles([]);
    setRefused([]);
    props.onSend();
  };
  // what long-lived listeners call: always the latest
  const latest = useRef({ submit, shown });
  latest.current = { submit, shown };

  const add = (incoming: Iterable<File>): void => {
    if (blocked) return engine.say("Finish restoring the draft files, then attach the files again.", true);
    const next = addFiles(files, incoming);
    engine.drafts.setFiles(bot.id, threadId, next.files);
    setFiles(next.files);
    setRefused(next.refused);
  };

  useLayoutEffect(() => {
    const el = box.current;
    if (!el) return;
    el.value = engine.drafts.get(threadId);
    fit();
    const onInput = (): void => {
      fit();
      setEmpty(el.value.trim() === "");
      engine.drafts.set(bot.id, threadId, el.value);
    };
    const onEdit = (e: Event): void => {
      const d = (e as CustomEvent<{ threadId: string; text: string }>).detail;
      if (d.threadId !== threadId) return;
      el.value = [el.value, d.text].filter((x) => x.trim()).join("\n\n");
      onInput();
      el.focus();
    };
    const showDraft = (): void => {
      setOmitted(engine.drafts.omitted(threadId));
      setFiles(engine.drafts.files(threadId));
      if (engine.drafts.loading(threadId)) restore();
    };
    showDraft();
    // An edit, or a closed tab's draft taken over since this box was made.
    const onDraft = (e: Event): void => {
      const detail = (e as CustomEvent<{ threadId: string; edit?: boolean }>).detail;
      if (detail.threadId !== threadId) return;
      el.value = engine.drafts.get(threadId);
      onInput();
      showDraft();
      if (detail.edit && latest.current.shown) el.focus();
    };
    const onAnswer = (e: Event): void => {
      if ((e as CustomEvent<{ threadId: string }>).detail.threadId === threadId) el.focus({ preventScroll: true });
    };
    window.addEventListener("bots-next:answer", onAnswer);
    window.addEventListener("bots-next:draft", onDraft);
    el.addEventListener("input", onInput); // dictation.js's input events do not bubble to React's
    window.addEventListener("bots-next:edit", onEdit);
    return () => {
      el.removeEventListener("input", onInput);
      window.removeEventListener("bots-next:edit", onEdit);
      window.removeEventListener("bots-next:draft", onDraft);
      window.removeEventListener("bots-next:answer", onAnswer);
    };
  }, [engine, bot.id, threadId]);

  // a chat opened with a keyboard at hand is ready to type in; on a phone it leaves the keyboard closed
  useEffect(() => {
    if (shown && !touchOnly()) box.current?.focus({ preventScroll: true });
  }, [shown]);

  const dictation = useRef<{ stop(): void; destroy(): void } | null>(null);
  const bootRev = useApp((s) => s.bootRev);
  const tokenPath = engine.boot.dictation;
  useEffect(() => {
    if (!tokenPath || !window.dictation || !box.current || !mic.current || !row.current) return;
    dictation.current = window.dictation({
      text: box.current,
      tokenPath,
      mic: mic.current,
      row: row.current,
      large: true,
      label: () => "Send",
      active: () => latest.current.shown && !document.querySelector("#bots-next dialog[open]"),
      send: () => latest.current.submit(true),
      onstart: () => engine.haptics.play("tick"),
      onstop: () => engine.haptics.play("tick"),
      warn: (m: string) => engine.say(m, true),
    });
    return () => {
      dictation.current?.destroy();
      dictation.current = null;
    };
  }, [engine, tokenPath, bootRev]);
  useEffect(() => {
    if (!shown) dictation.current?.stop(); // the words stay in this thread's box
  }, [shown]);

  const round = "inline-flex size-[38px] shrink-0 items-center justify-center rounded-full pointer-coarse:size-11";
  return (
    <form data-composer className="mx-auto max-w-[46rem]"
      onSubmit={(e) => {
        e.preventDefault();
        submit();
      }}
      onDragOver={(e) => {
        if (!e.dataTransfer.types.includes("Files")) return;
        e.preventDefault();
        setDropping(true);
      }}
      onDragLeave={(e) => {
        if (!e.currentTarget.contains(e.relatedTarget as Node | null)) setDropping(false);
      }}
      onDrop={(e) => {
        setDropping(false);
        if (!e.dataTransfer.files.length) return;
        e.preventDefault();
        add(e.dataTransfer.files);
      }}>
      <QuickReplies bot={bot} threadId={threadId} shown={shown} plain={nothing} box={box} onSend={props.onSend} />
      <div className={cx("flex flex-col rounded-[26px] border border-solid bg-panel p-1 shadow-md focus-within:border-muted", dropping ? "border-dashed border-muted" : "border-line-strong")}>
        {answering && (
          <div data-answering={answering.id} className="flex items-center gap-1 pl-3.5 text-[12.5px] text-muted">
            <span className="min-w-0 flex-1 truncate"><span className="font-semibold text-orange">Answering:</span> {answering.title}</span>
            <button type="button" aria-label={answering.post ? "Do not answer this post" : "Do not answer this goal"} title={`Send an ordinary message: the ${answering.post ? "question" : "goal"} goes on waiting`} className="tap size-7 shrink-0 text-center text-base hover:text-fg pointer-coarse:size-11"
              onClick={() => engine.decline(threadId)}>×</button>
          </div>
        )}
        {loading && <p role="status" className="px-3 py-1 text-xs text-muted">Loading attached files…</p>}
        {unavailable.length > 0 && (
          <div role="alert" className="px-3 py-1 text-[12.5px] wrap-anywhere text-red">
            Could not load {unavailable.join(", ")} from this draft.
            <button type="button" className="tap px-2 underline pointer-coarse:min-h-11" onClick={restore}>Retry</button>
            <button type="button" className="tap px-2 underline pointer-coarse:min-h-11" onClick={() => {
              engine.drafts.removeUnavailable(threadId);
              setFiles([...engine.drafts.files(threadId)]);
            }}>Remove unavailable files</button>
          </div>
        )}
        {omitted.length > 0 && (
          <div role="alert" className="px-3 py-1 text-[12.5px] wrap-anywhere text-red">
            Could not read {omitted.join(", ")}. Attach the missing files again if needed.
            <button type="button" className="tap px-2 underline pointer-coarse:min-h-11" onClick={dismissOmitted}>Dismiss</button>
          </div>
        )}
        {files.length > 0 && (
          <ul className="flex flex-wrap gap-1.5 p-1" aria-label="Attached files">
            {files.map((f) => (
              <li key={f.key} className="flex max-w-56 items-center gap-2 rounded-2xl border border-solid border-line bg-subtle p-1 text-[12.5px]">
                {f.preview ? (
                  <button type="button" aria-label={`Open ${f.name}`} className="tap size-9 shrink-0 cursor-zoom-in rounded-xl pointer-coarse:size-11"
                    onClick={(e) => {
                      const img = e.currentTarget.querySelector("img");
                      if (img) openLightbox(e.currentTarget, img, f.preview);
                    }}>
                    <img src={f.preview} alt={f.name} className="size-full rounded-xl object-cover" />
                  </button>
                ) : <span className="inline-flex size-9 items-center justify-center rounded-xl bg-raised"><Icon name="page" size={16} /></span>}
                <span className="truncate" title={f.name}>{f.name}</span>
                <button type="button" aria-label={`Remove ${f.name}`} className="tap size-7 shrink-0 text-center text-muted hover:text-fg pointer-coarse:size-11"
                  disabled={blocked} onClick={() => {
                    const next = files.filter((x) => x !== f);
                    engine.drafts.setFiles(bot.id, threadId, next);
                    dropPick(f);
                    setFiles(next);
                  }}>×</button>
              </li>
            ))}
          </ul>
        )}
        {refused.length > 0 && (
          <p role="alert" className="max-h-24 overflow-y-auto px-3 py-1 text-[12.5px] wrap-anywhere text-red">
            Could not attach {refused.join(", ")}. Attach {LIMITS}.
          </p>
        )}
        <div className="flex flex-wrap items-end gap-0.5">
          <IconButton icon="plus" label="Attach images or files" title={`Attach images or files: ${LIMITS}. Or drop or paste them.`} className="size-[38px]" onClick={() => picker.current?.click()} />
          <input ref={picker} type="file" multiple hidden aria-hidden="true"
            onChange={(e) => {
              add([...(e.target.files ?? [])]);
              e.target.value = "";
            }} />
          <div className="min-w-0 flex-1">
            <textarea ref={box} rows={1} name="text" className="composer-text" aria-label={`Message ${bot.name}`} placeholder={answering ? "Your answer…" : `Message ${bot.name}…`}
              title="Enter sends · Shift+Enter adds a line · drop or paste files"
              onPaste={(e) => {
                const pasted = clipboardFiles(e.clipboardData);
                if (!pasted.length) return;
                e.preventDefault();
                add(pasted);
              }}
              onKeyDown={(e) => {
                const n = e.nativeEvent;
                if (e.key !== "Enter" || e.shiftKey || e.altKey || n.isComposing || n.keyCode === 229 || n.repeat || e.defaultPrevented) return;
                if (!e.metaKey && !e.ctrlKey && touchOnly()) return;
                e.preventDefault(); // also keeps submitkeys.js from sending it again
                submit();
              }} />
          </div>
          <div ref={row} className="flex shrink-0 items-center gap-0.5">
            {tokenPath && (
              <button ref={mic} type="button" aria-label="Dictate" title="Dictate (⌘D)" className={cx(round, "text-fg-2 hover:bg-raised")}><Icon name="mic" size={20} /></button>
            )}
            {canStop && nothing ? (
              <button type="button" aria-label="Stop" title="Stop this turn" className={cx(round, "bg-accent text-on-accent")} onClick={() => void engine.stopTurn(bot.id, threadId)}>
                <span className="size-3 rounded-[3px] bg-on-accent" />
              </button>
            ) : (
              // pressing it must not take focus from the box, which would close a phone's keyboard mid-chat
              <button type="submit" aria-label="Send" title="Send (Enter)" disabled={nothing || blocked} onPointerDown={(e) => e.preventDefault()}
                className={cx(round, "bg-accent text-on-accent transition-opacity disabled:opacity-30")}><Icon name="send" /></button>
            )}
          </div>
        </div>
      </div>
    </form>
  );
}
