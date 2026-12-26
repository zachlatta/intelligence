// Small shared pieces: the engine's context, icons, avatars, times, links and dialogs.

import { createContext, useContext, useEffect, useRef, useState, type MouseEvent, type ReactNode } from "react";
import type { BotRosterRow } from "../api/types.gen";
import { flushSync } from "react-dom";
import { inboxTime } from "../bots/logic";
import { Engine, type AppState, type GoalRef } from "./engine";
import { routeURL, type Route } from "./router";
import { BotMascot, type Mood } from "./mascot";
import { lookOf } from "./mascot_shapes";
import { useStore } from "./store";
import { touchOnly } from "./viewport";

export const EngineContext = createContext<Engine | null>(null);

export function useEngine(): Engine {
  const e = useContext(EngineContext);
  if (!e) throw new Error("no engine");
  return e;
}

export function useApp<R>(pick: (s: AppState) => R): R {
  return useStore(useEngine().store, pick);
}

export const cx = (...names: (string | false | undefined)[]): string => names.filter(Boolean).join(" ");

const PATHS = {
  check: "m5 12.5 4.5 4.5L19 7.5",
  back: "M19 12H5M11 18l-6-6 6-6",
  chevron: "m6 9 6 6 6-6",
  close: "M18 6 6 18M6 6l12 12",
  compose: "M12 20h9M16.5 3.5a2.12 2.12 0 0 1 3 3L7 19l-4 1 1-4Z",
  copy: "M10 8h9a2 2 0 0 1 2 2v9a2 2 0 0 1-2 2h-9a2 2 0 0 1-2-2v-9a2 2 0 0 1 2-2M4.5 16A2 2 0 0 1 3 14V5a2 2 0 0 1 2-2h9a2 2 0 0 1 2 1.5",
  down: "M12 5v14M5 12l7 7 7-7",
  gear: "M12 9a3 3 0 1 0 0 6 3 3 0 0 0 0-6M19.4 15a1.65 1.65 0 0 0 .33 1.82l.06.06a2 2 0 1 1-2.83 2.83l-.06-.06a1.65 1.65 0 0 0-2.82 1.18V21a2 2 0 1 1-4 0v-.09A1.65 1.65 0 0 0 7.18 19.73l-.06.06a2 2 0 1 1-2.83-2.83l.06-.06A1.65 1.65 0 0 0 3.17 14H3a2 2 0 1 1 0-4h.09A1.65 1.65 0 0 0 4.27 7.18l-.06-.06a2 2 0 1 1 2.83-2.83l.06.06A1.65 1.65 0 0 0 10 3.17V3a2 2 0 1 1 4 0v.09a1.65 1.65 0 0 0 2.82 1.18l.06-.06a2 2 0 1 1 2.83 2.83l-.06.06A1.65 1.65 0 0 0 20.91 10H21a2 2 0 1 1 0 4h-.09a1.65 1.65 0 0 0-1.51 1Z",
  mic: "M12 3a3 3 0 0 0-3 3v5a3 3 0 0 0 6 0V6a3 3 0 0 0-3-3M5 11a7 7 0 0 0 14 0M12 18v3",
  page: "M14 3H7a2 2 0 0 0-2 2v14a2 2 0 0 0 2 2h10a2 2 0 0 0 2-2V8ZM14 3v5h5M9 13h6M9 17h4",
  panel: "M6 4h12a3 3 0 0 1 3 3v10a3 3 0 0 1-3 3H6a3 3 0 0 1-3-3V7a3 3 0 0 1 3-3M15 4v16",
  person: "M12 4a4 4 0 1 0 0 8 4 4 0 0 0 0-8M4.5 20.5a7.5 7.5 0 0 1 15 0",
  plus: "M12 5v14M5 12h14",
  search: "M11 4a7 7 0 1 0 0 14 7 7 0 0 0 0-14m9 16-3.5-3.5",
  send: "M12 19V5M5 12l7-7 7 7",
  thread: "M21 12a8 8 0 0 1-11.6 7.1L4 20l1-4.6A8 8 0 1 1 21 12Z",
  tool: "M14.7 6.3a4 4 0 0 0-5.4 5.4L3 18l3 3 6.3-6.3a4 4 0 0 0 5.4-5.4l-2.6 2.6-2.4-.6-.6-2.4z",
};

export function Icon({ name, size = 19 }: { name: keyof typeof PATHS; size?: number }): ReactNode {
  return (
    <svg viewBox="0 0 24 24" width={size} height={size} fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
      <path d={PATHS[name]} />
    </svg>
  );
}

export function IconButton(props: { icon: keyof typeof PATHS; label: string; onClick: () => void; className?: string; title?: string; disabled?: boolean }): ReactNode {
  return (
    <button type="button" aria-label={props.label} title={props.title ?? props.label} onClick={props.onClick} disabled={props.disabled}
      className={cx("inline-flex size-9 shrink-0 items-center justify-center rounded-full text-fg-2 hover:bg-raised hover:text-fg disabled:pointer-events-none disabled:opacity-40 pointer-coarse:size-11", props.className)}>
      <Icon name={props.icon} />
    </button>
  );
}

const CHEER_MS = 1200;

/** useCheer is true for a moment after said changes: the bot wrote something. */
function useCheer(said: string): boolean {
  const [cheer, setCheer] = useState(false);
  const was = useRef(said);
  useEffect(() => {
    if (said === was.current) return;
    was.current = said;
    setCheer(said !== ""); // and no longer once the newest message is not the bot's
    if (!said) return;
    const timer = setTimeout(() => setCheer(false), CHEER_MS);
    return () => clearTimeout(timer);
  }, [said]);
  return cheer;
}

/** Avatar is a bot's character and, but for the smallest, what it is and does: the primary's star, working, queued. */
export function Avatar({ bot, size = "md", offline = false }: { bot: BotRosterRow; size?: "sm" | "md" | "lg"; offline?: boolean }): ReactNode {
  const small = size === "sm";
  const working = !offline && bot.label === "Running";
  const cheer = useCheer(bot.lastMessageRole === "bot" ? (bot.lastMessageAt ?? "") : "");
  const asleep = bot.archived || bot.status === "paused" || (offline && !small);
  const mood: Mood = asleep ? "paused" : working ? "thinking" : cheer && !small ? "happy" : "idle";
  return (
    <span className="avatar relative inline-flex shrink-0" aria-hidden="true">
      <BotMascot look={lookOf(bot)} seed={bot.slug} mood={mood} size={{ sm: 24, md: 42, lg: 72 }[size]} />
      {bot.primary && !small && (
        <span title="Primary bot" className="mascot-star absolute -bottom-0.5 -right-0.5 inline-flex size-[17px] items-center justify-center rounded-full text-[10px] leading-none ring-2 ring-subtle">★</span>
      )}
      {!small && working && <span title="Working" className="breathe absolute right-0 top-0 size-2.5 rounded-full bg-green ring-2 ring-subtle" />}
      {!small && !offline && bot.label === "Queued" && <span title="Queued" className="absolute right-0 top-0 size-2.5 rounded-full bg-faint ring-2 ring-subtle" />}
    </span>
  );
}

const formats = {
  short: new Intl.DateTimeFormat(undefined, { month: "short", day: "numeric", hour: "numeric", minute: "2-digit" }),
  full: new Intl.DateTimeFormat(undefined, { year: "numeric", month: "short", day: "numeric", hour: "numeric", minute: "2-digit", second: "2-digit", timeZoneName: "short" }),
};

/** Time is an instant in the reader's zone. data-localized tells the page's localtime.js it is done. */
export function Time({ at, inbox = false, className }: { at: string; inbox?: boolean; className?: string }): ReactNode {
  const d = new Date(at);
  if (Number.isNaN(d.getTime())) return null;
  return (
    <time dateTime={at} data-localized={at} title={formats.full.format(d)} className={className}>
      {inbox ? inboxTime(d) : formats.short.format(d)}
    </time>
  );
}

const INSTANT = /(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d+)?(?:Z|[+-]\d\d:\d\d))/;

/** LocalText is the server's words, with each RFC 3339 instant in them as a Time (localText in localtime.go). */
export function LocalText({ text }: { text: string }): ReactNode {
  return text.split(INSTANT).map((part, i) => (i % 2 ? <Time key={i} at={part} /> : part));
}

/** Link goes to a route without loading a page; a click meant for a new tab still opens one. */
export function Link(props: { to: Partial<Route>; children: ReactNode; className?: string; current?: boolean; label?: string; onGo?: () => void }): ReactNode {
  const engine = useEngine();
  const go = (e: MouseEvent): void => {
    if (e.defaultPrevented || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
    e.preventDefault();
    engine.router.go(props.to);
    props.onGo?.();
  };
  return (
    <a href={routeURL(props.to)} onClick={go} className={props.className} aria-current={props.current ? "page" : undefined} aria-label={props.label}>
      {props.children}
    </a>
  );
}

/** Chat is the chat a row of it is in. */
export interface Chat {
  bot: BotRosterRow;
  threadId: string;
}

/** MessageLink goes to one of the bot's messages, in its thread, also when it is on the page already. */
export function MessageLink({ chat, to, children, className }: { chat: Chat; to: { id: number; threadId: string }; children: ReactNode; className?: string }): ReactNode {
  const engine = useEngine();
  const { bot } = chat;
  const at = useApp((s) => s.route);
  const route = { bot: Engine.refOf(bot), thread: to.threadId === bot.defaultThreadId ? "" : to.threadId, message: to.id };
  return (
    <Link to={route} onGo={() => {
      if (at.bot === route.bot && at.thread === route.thread && at.message === to.id) engine.jumpToMessage(bot.id, to.threadId, to.id);
    }} className={className}>{children}</Link>
  );
}

/** AnswerButton opens the thread of a goal that waits, its box ready to answer. */
export function AnswerButton({ bot, goal, className, label = "Answer", quiet = false, disabled = false }: { bot: BotRosterRow; goal: GoalRef; className?: string; label?: string; quiet?: boolean; disabled?: boolean }): ReactNode {
  const engine = useEngine();
  const answer = (): void => {
    // within the tap itself: a phone opens its keyboard only for a box focused there
    flushSync(() => engine.answer(bot, goal));
    window.dispatchEvent(new CustomEvent("bots-next:answer", { detail: { threadId: goal.threadId } }));
  };
  return (
    <button type="button" data-answer={goal.id} aria-label={`${label}: ${goal.title}`} disabled={disabled} onClick={answer}
      className={cx("tap shrink-0 rounded-full border border-solid px-3.5 py-1 text-[13px] font-semibold disabled:pointer-events-none disabled:opacity-60", quiet ? "border-line-strong text-fg hover:bg-raised" : "border-accent bg-accent text-on-accent", className)}>{label}</button>
  );
}

/** Dialog is a modal over the app: the browser keeps focus in it, and Escape or a click beside it closes it. */
export function Dialog(props: { label: string; onClose: () => void; className: string; children: ReactNode }): ReactNode {
  const ref = useRef<HTMLDialogElement>(null);
  useEffect(() => {
    const el = ref.current;
    el?.showModal();
    // not the first button, which showModal picks; and a phone's keyboard stays closed
    ((touchOnly() ? null : el?.querySelector<HTMLElement>("[data-autofocus]")) ?? el)?.focus();
    return () => el?.close();
  }, []);
  return (
    <dialog ref={ref} tabIndex={-1} aria-label={props.label} className={props.className}
      onCancel={(e) => {
        if (e.target !== ref.current) return; // a file picker's cancel bubbles too
        e.preventDefault();
        props.onClose();
      }}
      onMouseDown={(e) => {
        if (e.target === ref.current) props.onClose();
      }}>
      {props.children}
    </dialog>
  );
}
