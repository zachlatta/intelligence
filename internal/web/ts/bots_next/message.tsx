// One row of a chat. A sent message and the same message back from the server are one component
// under one key, as are a live reply and the reply it becomes, so each changes in place.

import { memo, useEffect, useLayoutEffect, useRef, useState, type ReactNode } from "react";
import type { BotStreamCard, BotStreamMessage, BotStreamPost, BotStreamStart, BotStreamStep, BotStreamStop, BotStreamTurn } from "../api/types.gen";
import { elapsed } from "../bots/logic";
import { mountMCPAppCard, type MountedMCPApp } from "../bots/mcp_host";
import { showFiles } from "./attachments";
import { doingNow, startText, type ChatItem, type FoldItem, type OutMessage } from "./chatstate";
import { hitInDetails, splitDetails } from "./details";
import { patchHTML } from "./html";
import { cardURL, holdsRequest, needKey, requestAlone } from "./needs";
import { PostRequest } from "./needsyou";
import { isOutlinerCard, OutlinerCard } from "./outliner_card";
import { parseRoute } from "./router";
import { EditWaiting, WaitingControls } from "./waiting";
import { AnswerButton, cx, Icon, Link, MessageLink, Time, useApp, useEngine, type Chat } from "./ui";

/** Html shows HTML the server rendered, changing only the blocks that changed. */
export function Html({ html, className }: { html: string; className?: string }): ReactNode {
  const ref = useRef<HTMLDivElement>(null);
  const engine = useEngine();
  useLayoutEffect(() => {
    if (!ref.current) return;
    const added = patchHTML(ref.current, html);
    for (const n of added) if (n instanceof HTMLElement) addCopyButtons(n);
    void showFiles(added, (text, warn) => engine.say(text, warn));
  }, [html, engine]);
  return <div ref={ref} className={cx("prose", className)} />;
}

/** ReplyText is a bot's reply: what it says at once, then one quiet line that opens its details in place. */
function ReplyText({ html, find, foundAt }: { html: string; find: string; foundAt: number }): ReactNode {
  const { view, details } = splitDetails(html);
  return (
    <>
      <Html html={view} className="text-base" />
      {details && <ReplyDetails html={details} found={find !== "" && hitInDetails(view, find)} foundAt={foundAt} />}
    </>
  );
}

function ReplyDetails({ html, found, foundAt }: { html: string; found: boolean; foundAt: number }): ReactNode {
  const engine = useEngine();
  const [open, setOpen] = useState(false);
  useLayoutEffect(() => { if (found) setOpen(true); }, [found, foundAt]); // a search hit in it opens it, each time it is gone to
  return (
    <details className="group/more mt-1" open={open} onToggle={(e) => setOpen(e.currentTarget.open)} data-reply-details>
      <summary className="tap -ml-2 inline-flex items-center gap-1 rounded-lg px-2 py-1 text-[13.5px] text-muted hover:bg-raised"
        onClick={(e) => { engine.haptics.play("tick"); e.currentTarget.dispatchEvent(new CustomEvent("bots-next:hold", { bubbles: true })); }}>
        <span data-details-label>Details</span>
        <span className="inline-flex transition-transform group-open/more:rotate-180"><Icon name="chevron" size={14} /></span>
      </summary>
      <Html html={html} className="mt-1 text-base" />
    </details>
  );
}

function addCopyButtons(root: HTMLElement): void {
  const blocks = [...root.querySelectorAll<HTMLElement>("pre")];
  if (root.matches("pre")) blocks.push(root);
  for (const pre of blocks) {
    const code = pre.textContent ?? "";
    const b = document.createElement("button");
    b.type = "button";
    b.className = "code-copy";
    b.textContent = "Copy";
    b.setAttribute("aria-label", "Copy code");
    b.addEventListener("click", () => {
      navigator.clipboard.writeText(code).then(
        () => (b.textContent = "Copied"),
        () => (b.textContent = "Copy failed"),
      ).finally(() => {
        b.classList.add("done");
        setTimeout(() => {
          b.textContent = "Copy";
          b.classList.remove("done");
        }, 1500);
      });
    });
    pre.prepend(b); // on touch it is a row of its own, above the code
  }
}

/**
 * McpApp is one MCP App card: mounted once, so its frame is never loaded again while it shows; the card
 * sent again updates it in place. In a saved copy of the chat (saved) nothing in it can be used, as what
 * it asks may be answered already: the live chat's card then takes its place, in a frame of its own that
 * knows nothing of the copy's. A live card that a saved copy shows again for a while (Engine.jumpToLatest)
 * is only held meanwhile: its frame, and what was typed in it, stay.
 */
export const McpApp = memo(function McpApp({ card, saved, send }: { card: BotStreamCard; saved: boolean; send: (text: string) => Promise<void> }): ReactNode {
  const engine = useEngine();
  const ref = useRef<HTMLDivElement>(null);
  const sendRef = useRef(send);
  sendRef.current = send;
  const cardRef = useRef(card);
  cardRef.current = card;
  const appRef = useRef<MountedMCPApp | null>(null);
  const height = useRef(""); // the frame before's, so its place does not jump
  const copy = useRef(saved); // the frame is a saved copy's: it has not been live yet
  copy.current &&= saved;
  const fromCopy = copy.current;
  useLayoutEffect(() => {
    const app = mountMCPAppCard(cardRef.current, {
      sendMessage: (text) => sendRef.current(text),
      onDecision: (outcome, key) => { engine.haptics.once(key, outcome); },
    });
    app.iframe.style.height = height.current;
    appRef.current = app;
    ref.current?.append(app.element);
    return () => {
      height.current = app.iframe.style.height;
      appRef.current = null;
      app.destroy();
      app.element.remove();
    };
  }, [engine, fromCopy]);
  useLayoutEffect(() => {
    if (saved === fromCopy) appRef.current?.update(card); // a live frame hears nothing from a copy
  }, [card, saved, fromCopy]);
  return <div ref={ref} inert={saved} data-saved-card={saved || undefined} className={cx(saved && "opacity-60")} />;
}, (a, b) => a.card === b.card && a.saved === b.saved);

/** Elapsed is how long ago since was, as it goes on. */
export function Elapsed({ since }: { since: string }): ReactNode {
  const [now, setNow] = useState(Date.now);
  const ms = Math.max(0, now - Date.parse(since));
  const soon = ms < 60_000;
  useEffect(() => {
    const tick = setInterval(() => setNow(Date.now()), soon ? 1000 : 10_000);
    return () => clearInterval(tick);
  }, [soon]);
  return <span className="shrink-0 tabular-nums" aria-live="off" data-elapsed>· {elapsed(ms)}</span>;
}

/** Doing is one line: what the turn is doing now and for how long, or how long it worked. A tap shows the lines before it. */
function Doing({ text, steps, turn, open, onToggle }: { text: string; steps: BotStreamStep[]; turn: BotStreamTurn | null; open: boolean; onToggle: (open: boolean) => void }): ReactNode {
  const engine = useEngine();
  const line = (
    <>
      <span className={cx("inline-flex", turn !== null && "breathe")}><Icon name="tool" size={14} /></span>
      <span className="truncate" data-doing-now>{text}</span>
      {turn?.startedAt && <Elapsed since={turn.startedAt} />}
    </>
  );
  const row = "tap -ml-2 inline-flex max-w-full items-center gap-2 rounded-lg px-2 py-1";
  if (!steps.length) return <div className="mb-2 text-[13px] text-muted" data-doing><div className={row}>{line}</div></div>;
  return (
    <details className="group/steps mb-2 text-[13px] text-muted" open={open} onToggle={(e) => onToggle(e.currentTarget.open)} data-doing>
      <summary className={cx(row, "hover:bg-raised")} onClick={() => engine.haptics.play("tick")}>
        {line}
        <span className="inline-flex transition-transform group-open/steps:rotate-180"><Icon name="chevron" size={14} /></span>
      </summary>
      <ul className="ml-1 mt-1 grid gap-1 border-0 border-l border-solid border-line pl-3">
        {steps.map((s) => <li key={s.seq} className={cx("text-[12.5px] wrap-anywhere", s.said && "text-fg-2")}>{s.text}</li>)}
      </ul>
    </details>
  );
}

function Meta({ m, agentUrl, next }: { m: BotStreamMessage; agentUrl: string; next?: boolean }): ReactNode {
  const who = m.role === "bot" && m.originClass === "routine" ? "Routine" : "";
  return (
    <div className={cx("mt-1 flex min-h-[1.1rem] items-center gap-2 text-xs text-muted", !who && !next && "opacity-0 transition-opacity group-hover/msg:opacity-100 group-focus-within/msg:opacity-100 [@media(hover:none)]:opacity-100",
      m.fromOwner && "justify-end")}>
      {who && <span className="font-medium">{who}</span>}
      {next && <span className="font-medium text-fg-2" data-next>Next, after this reply</span>}
      <Time at={m.createdAt} />
      {agentUrl && <a data-transcript className="text-muted hover:text-fg hover:underline" href={agentUrl} target="_blank" rel="noopener">Transcript</a>}
    </div>
  );
}

const REASONS: Record<string, [string, string]> = {
  decision: ["Needs your decision", "bg-orange-bg text-orange"], asked: ["What you asked for", "bg-raised text-fg-2"], urgent: ["Urgent", "bg-red-bg text-red"],
};
const CLOSED: Record<string, string> = { answered: "Answered", dismissed: "Dismissed", withdrawn: "No longer needed" };
/** What became of the request a decision was about, when that closed it. */
const OUTCOMES: Record<string, string> = {
  approved: "Approved", not_now: "Not now", answered: "Answered", withdrawn: "Withdrawn", expired: "Expired", stale: "Out of date", canceled: "Canceled",
};

/** PostReason says why the bot's background work brought this message to the main chat. */
function PostReason({ post, chat }: { post: BotStreamPost; chat: Chat }): ReactNode {
  const [label, color] = REASONS[post.reason] ?? [post.reason, "bg-raised"];
  return (
    <div className="mb-1.5 flex min-w-0 items-center gap-2 text-[13px] text-muted">
      <span className={cx("shrink-0 rounded-full px-2.5 py-0.5 text-[12px] font-semibold", color)}>{label}</span>
      {post.asked && <MessageLink chat={chat} to={post.asked} className="tap flex min-w-0 items-center text-muted hover:text-fg"><span className="truncate">“{post.asked.text || "your message"}”</span></MessageLink>}
    </div>
  );
}

/** PostFoot links to the work a post is about, and takes the owner's answer, but not in a saved copy of the chat: it may
 *  have one already. A decision about a request has that one's buttons, which alone settle it, and a reply in words,
 *  which goes to the bot. */
function PostFoot({ post, chat, saved }: { post: BotStreamPost; chat: Chat; saved: boolean }): ReactNode {
  const engine = useEngine();
  const [busy, setBusy] = useState(false);
  const open = post.status === "posted" && !chat.bot.archived;
  const decision = post.reason === "decision";
  const dismiss = (): void => {
    setBusy(true);
    void engine.dismissPost(chat.bot.id, post.id).then((ok) => ok || setBusy(false));
  };
  const link = "tap inline-flex items-center text-[13px] text-muted hover:text-fg hover:underline";
  const request = post.request;
  const asked = open || (post.status === "answered" && !chat.bot.archived); // it may wait on after a reply in words
  const need = useApp((s) => (request && asked ? s.needs.items.find((n) => holdsRequest(n, request) && (open || n.postId === post.id || Boolean(n.postRequestId && n.postRequestId !== request.id))) : undefined));
  const key = need ? needKey(need) : "";
  const settled = useApp((s) => Boolean(s.settled[key]));
  const reply = (quiet: boolean, label: string): ReactNode => (
    <AnswerButton bot={chat.bot} goal={{ id: post.id, threadId: chat.threadId, title: post.title, post: true }} label={label} quiet={quiet} disabled={saved} className={request ? "pointer-coarse:min-h-11" : ""} />
  );
  const closed = (post.status === "withdrawn" && OUTCOMES[request?.outcome ?? ""]) || CLOSED[post.status];
  return (<>
    {need && request && !settled && <PostRequest key={key} need={{ ...requestAlone(need, request), key, lostFiles: false }} saved={saved}>{open && reply(true, "Reply")}</PostRequest>}
    <div className="mt-2 flex flex-wrap items-center gap-x-4 gap-y-1">
      {open && request && !need && <>
        <a data-review href={cardURL(request)} aria-label={`Open: ${post.title}`}
          className="tap inline-flex shrink-0 items-center rounded-full border border-solid border-line-strong px-3.5 py-1 text-[13px] font-semibold text-fg no-underline hover:bg-raised hover:text-fg pointer-coarse:min-h-11">Open</a>
        {reply(true, "Reply")}
      </>}
      {open && !request && reply(!decision, decision ? "Answer" : "Reply")}
      {open && decision && !request && <button type="button" disabled={busy || saved} onClick={dismiss} className={cx(link, "disabled:opacity-60")}>Dismiss</button>}
      {closed && <span data-closed className="text-[13px] font-medium text-fg-2">{post.answerId
        ? <MessageLink chat={chat} to={{ id: post.answerId, threadId: chat.threadId }} className="tap inline-flex items-center text-fg-2 hover:underline">{closed}</MessageLink> : closed}</span>}
      {post.about.map((m, i) => <MessageLink key={m.id} chat={chat} to={m} className={link}>{post.about.length > 1 ? `Background message ${i + 1}` : "See the background"}</MessageLink>)}
      {post.topic && <Link to={parseRoute(new URL(post.topic, location.origin))} className={link}>See the topic</Link>}
    </div>
  </>);
}

/** BotReply is a bot's reply, live (turn) or posted (message). One for another bot (to) shows only what is being done: it will be folded. */
function BotReply(props: { message: BotStreamMessage | null; turn: BotStreamTurn | null; html: string; doing: string; steps: BotStreamStep[]; startedAt?: string; to?: string; agentUrl: string; saved: boolean; send: (text: string) => Promise<void>; chat: Chat; post?: BotStreamPost; find?: string; foundAt?: number }): ReactNode {
  const [open, setOpen] = useState(false); // steps the reader opened stay open as they change
  const { message, turn, steps, startedAt, to, chat, post } = props;
  const html = to ? "" : props.html;
  const now = turn ? doingNow(turn, props.doing) : "";
  const worked = message && startedAt ? Date.parse(message.createdAt) - Date.parse(startedAt) : 0;
  const text = turn ? (to ? `Answering ${to}: ${now}` : now) : worked >= 1000 ? `Worked for ${elapsed(worked)}` : "What it did";
  return (
    <>
      {(turn || steps.length > 0) && <Doing text={text} steps={steps} turn={turn} open={open} onToggle={setOpen} />}
      {post && <PostReason post={post} chat={chat} />}
      {html && <ReplyText html={html} find={props.find ?? ""} foundAt={props.foundAt ?? 0} />}
      {post && <PostFoot post={post} chat={chat} saved={props.saved} />}
      {message?.cards?.map((c) => c.appUrl && (isOutlinerCard(c) ? <OutlinerCard key={c.id} card={c} /> : <McpApp key={c.id} card={c} saved={props.saved} send={props.send} />))}
      {message?.backupModel && (
        <p className="mt-1.5 text-xs text-muted wrap-anywhere" data-backup>Answered by the backup model {message.backupModel}: {message.backupFor} could not run.</p>
      )}
      {message ? <Meta m={message} agentUrl={props.agentUrl} /> : (
        <div className="mt-1 min-h-[1.1rem] text-xs">
          {turn?.agentUrl && <a data-live-transcript className="text-muted hover:text-fg hover:underline" href={turn.agentUrl} target="_blank" rel="noopener">Open the live transcript</a>}
        </div>
      )}
    </>
  );
}

function OutState({ out }: { out: OutMessage }): ReactNode {
  const engine = useEngine();
  const act = "tap rounded-md px-1.5 font-medium text-fg underline underline-offset-2";
  const edit = (): void => {
    const words = engine.outbox.discard(out.clientId);
    const goal = out.postId ? engine.post(out.threadId, out.postId) : out.goalId && engine.goal(out.botId, out.goalId);
    if (goal) engine.answering(out.threadId, goal);
    window.dispatchEvent(new CustomEvent("bots-next:edit", { detail: { threadId: out.threadId, text: words } }));
  };
  if (out.status === "waiting") {
    return (
      <div className="mt-1 flex flex-wrap items-center justify-end gap-x-1 text-xs text-muted" role="status" data-out="waiting">
        <span>Will send when you're back online{out.notSaved && " (not saved on this device)"}</span>
        <button type="button" className={act} onClick={edit}>Edit</button>
        <button type="button" className={act} onClick={() => engine.outbox.discard(out.clientId)}>Discard</button>
      </div>
    );
  }
  if (out.status !== "failed") {
    const text = { uploading: "Uploading…", sending: "Sending…", sent: "Sent" }[out.status];
    return <div className="mt-1 min-h-[1.1rem] text-right text-xs text-muted" data-out={out.status}>{text}{out.notSaved && " (not saved on this device)"}</div>;
  }
  return (
    <div className="mt-1 flex flex-wrap items-center justify-end gap-x-1 text-xs text-red" role="alert" data-out="failed">
      <span>Not sent. {out.error}{out.lostFiles && " Attach its files again."}{out.notSaved && " Not saved on this device."}</span>
      {!out.lostFiles && <button type="button" className={act} onClick={() => engine.outbox.retry(out.clientId)}>Retry</button>}
      <button type="button" className={act} onClick={edit}>Edit</button>
      <button type="button" className={act} onClick={() => engine.outbox.discard(out.clientId)}>Discard</button>
    </div>
  );
}

/** StartLine says why a turn could not start and whether it is being tried again, with a Retry once it is not. */
function StartLine({ start, retry, retryLabel = "Retry", className }: { start: BotStreamStart; retry: (turnId: string) => Promise<boolean>; retryLabel?: string; className?: string }): ReactNode {
  const { before, at, after } = startText(start);
  return (
    <div className={cx("text-[13px] leading-normal", start.retrying ? "text-muted" : "text-fg-2", className)} role="status" title={start.detail}
      data-start={start.turnId} data-retrying={start.retrying || undefined}>
      <span>{before}{at && <Time at={at} />}{after}</span>
      {start.canRetry && retryLabel && <StartRetry retry={() => retry(start.turnId)} label={retryLabel} className="ml-2" />}
    </div>
  );
}

function StartRetry({ retry, label = "Retry", className }: { retry: () => Promise<boolean>; label?: string; className?: string }): ReactNode {
  const [busy, setBusy] = useState(false); // until the stream says it is being tried again
  const click = (): void => {
    setBusy(true);
    void retry().then((ok) => ok || setBusy(false));
  };
  return (
    <button type="button" disabled={busy} onClick={click}
      className={cx("tap rounded-full border border-solid border-line-strong px-3.5 py-1 font-semibold text-fg hover:bg-raised disabled:opacity-60", className)}>{label}</button>
  );
}

/** OtherMessage is what another bot or an agent wrote to this one: on the other side from the owner's words, under its name. */
function OtherMessage({ message, start, next, retry, retryLabel }: { message: BotStreamMessage; start?: BotStreamStart; next?: boolean; retry: (turnId: string) => Promise<boolean>; retryLabel?: string }): ReactNode {
  return (
    <>
      <div className="mb-1 text-[13px] font-semibold text-fg-2 wrap-anywhere" data-sender>{message.sender}</div>
      <Html html={message.html} className="rounded-[20px] border border-solid border-line-strong px-4 py-2.5 text-[15px] leading-normal" />
      {start && <StartLine start={start} retry={retry} retryLabel={retryLabel} className="mt-1.5" />}
      <Meta m={message} agentUrl="" next={next} />
    </>
  );
}

/** UserMessage is the owner's own message, sent or being sent. */
function UserMessage({ chat, message, out, start, next, change, retry, retryLabel }: { chat: Chat; message: BotStreamMessage | null; out: OutMessage | null; start?: BotStreamStart; next?: boolean; change?: boolean; retry: (turnId: string) => Promise<boolean>; retryLabel?: string }): ReactNode {
  const editing = useApp((s) => message !== null && message.id in s.editing);
  const bubble = "on-raised ml-auto w-fit max-w-full rounded-[20px] bg-raised px-4 py-2.5 text-[15px] leading-normal";
  return (
    <>
      {message && editing ? <EditWaiting chat={chat} message={message} waits={change === true} /> : message ? <Html html={message.html} className={bubble} /> : (
        <div className={cx("prose whitespace-pre-wrap", bubble)}>
          {out?.text}
          {out?.files.map((f, i) => <div key={i} className="text-[12.5px] text-muted">{f}</div>)}
        </div>
      )}
      {message?.copyOf && <div className="mt-1 text-right text-xs text-muted"><MessageLink chat={chat} to={message.copyOf} className="tap inline-flex items-center text-muted hover:text-fg hover:underline">Your answer in the main chat</MessageLink></div>}
      {start && <StartLine start={start} retry={retry} retryLabel={retryLabel} className="mt-1.5 text-right" />}
      {message ? <Meta m={message} agentUrl="" next={next} /> : out && <OutState out={out} />}
      {message && next && change && !editing && <WaitingControls chat={chat} message={message} />}
    </>
  );
}

/** TurnFailed says why a turn that did start ended without a reply, with a Retry; what the machine said is behind Details. */
function TurnFailed({ turn, retry, retryLabel = "Retry" }: { turn: BotStreamTurn; retry: (turnId: string) => Promise<boolean>; retryLabel?: string }): ReactNode {
  const engine = useEngine();
  return (
    <div className="rounded-xl bg-red-bg px-4 py-2 text-[13.5px]" role="status" data-turn-failed={turn.id}>
      <div className="flex flex-wrap items-center gap-x-3 gap-y-1.5">
        <span className="min-w-0 text-red"><strong className="font-semibold">Not answered.</strong> {turn.failure}</span>
        {turn.canRetry && retryLabel && <StartRetry retry={() => retry(turn.id)} label={retryLabel} />}
      </div>
      <details className="group/why text-[12.5px] text-fg-2">
        <summary className="tap inline-flex items-center gap-1 py-1" onClick={() => engine.haptics.play("tick")}>Details<span className="inline-flex transition-transform group-open/why:rotate-180"><Icon name="chevron" size={13} /></span></summary>
        <p className="font-mono text-[12px] wrap-anywhere" data-raw-error>{turn.error}</p>
        {turn.agentUrl && <a className="tap inline-flex items-center py-1 text-fg underline" href={turn.agentUrl} target="_blank" rel="noopener">Transcript</a>}
      </details>
    </div>
  );
}

/** StopMark stays where a turn was that the reader stopped, so that no answer there is no riddle later. */
function StopMark({ stop }: { stop: BotStreamStop }): ReactNode {
  return (
    <div className="flex items-center gap-2 text-[13px] text-muted" data-stopped={stop.turnId}>
      <span aria-hidden="true" className="inline-flex size-4 shrink-0 items-center justify-center rounded-full border border-solid border-line-strong"><span className="size-1.5 rounded-[1px] bg-muted" /></span>
      <span>{stop.began ? "Stopped by you" : "Stopped by you before it began"} · <Time at={stop.at} /></span>
    </div>
  );
}

/** FoldRow is talk between bots as one line: who, about what, how many messages. A tap opens it in place, under itself. */
export const FoldRow = memo(function FoldRow({ item, open, toggle }: { item: FoldItem; open: boolean; toggle: (fold: FoldItem) => void }): ReactNode {
  const many = `${item.count} ${item.count === 1 ? "message" : "messages"}`;
  const failed = item.failed ? `${item.failed} not answered` : "";
  return (
    <article data-key={item.key} data-role="fold" data-kind="fold" data-fold={open ? "open" : "closed"} data-message-id={open ? undefined : item.to} data-from-id={open ? undefined : item.from} className="min-w-0 max-w-full">
      <button type="button" aria-expanded={open} aria-label={[item.who, item.about, many, failed].filter(Boolean).join(", ")} onClick={() => toggle(item)}
        className="tap flex w-full min-w-0 items-center gap-2 rounded-xl bg-subtle px-3 py-2 text-left text-[13px] text-muted hover:bg-raised">
        <span className="inline-flex shrink-0"><Icon name="thread" size={14} /></span>
        <span className="max-w-[42%] shrink-0 truncate font-semibold text-fg-2" data-fold-who>{item.who}</span>
        <span className="min-w-0 flex-1 truncate" data-fold-about>{item.about}</span>
        <span className="shrink-0" data-fold-count>{failed ? <span className="text-red">{failed}</span> : many}</span>
        <span className={cx("inline-flex shrink-0 transition-transform", open && "rotate-180")}><Icon name="chevron" size={14} /></span>
      </button>
    </article>
  );
}, (a, b) => a.open === b.open && a.toggle === b.toggle && (["key", "who", "about", "count", "failed", "from", "to"] as const).every((k) => a.item[k] === b.item[k]));

export const Row = memo(function Row({ chat, item, saved = false, highlighted = false, find = "", foundAt = 0, send, retry, retryLabel = "Retry" }: { chat: Chat; item: Exclude<ChatItem, FoldItem>; saved?: boolean; highlighted?: boolean; find?: string; foundAt?: number; send: (text: string) => Promise<void>; retry: (turnId: string) => Promise<boolean>; retryLabel?: string }): ReactNode {
  const role = item.kind === "message" ? item.message.role : item.kind === "out" ? "user" : item.kind === "start" || item.kind === "stop" ? "system" : "bot";
  const id = item.kind === "message" ? item.message.id : undefined;
  const turn = item.kind === "message" ? item.message.turnId : item.kind === "out" ? undefined : item.kind === "start" ? item.start.turnId : item.kind === "stop" ? item.stop.turnId : item.turn.id;
  const other = item.kind === "message" && role === "user" && !item.message.fromOwner;
  let body: ReactNode;
  if (item.kind === "failed") body = <TurnFailed turn={item.turn} retry={retry} retryLabel={retryLabel} />;
  else if (item.kind === "start") body = <StartLine start={item.start} retry={retry} retryLabel={retryLabel} className="text-center" />;
  else if (item.kind === "stop") body = <StopMark stop={item.stop} />;
  else if (other) body = <OtherMessage message={item.message} start={item.start} next={item.next} retry={retry} retryLabel={retryLabel} />;
  else if (role === "user") body = <UserMessage chat={chat} message={item.kind === "message" ? item.message : null} out={item.kind === "out" ? item.out : null}
    start={item.kind === "message" ? item.start : undefined} next={item.kind === "message" && item.next} change={item.kind === "message" && item.change} retry={retry} retryLabel={retryLabel} />;
  else if (role === "bot") {
    body = item.kind === "message"
      ? <BotReply chat={chat} post={item.post} message={item.message} turn={null} html={item.message.html} doing="" steps={item.steps} startedAt={item.startedAt} agentUrl={item.agentUrl} saved={saved} send={send} find={find} foundAt={foundAt} />
      : item.kind === "live" && <BotReply chat={chat} message={null} turn={item.turn} html={item.activity?.html ?? ""} doing={item.activity?.doing ?? ""} steps={item.activity?.steps ?? []} to={item.to} agentUrl="" saved={saved} send={send} />;
  } else if (item.kind === "message") body = <Html html={item.message.html} className="text-center text-[13px] text-muted" />;
  return (
    <article data-key={item.key} data-role={role} data-kind={item.kind} data-message-id={id} data-from={other ? "other" : undefined} data-turn-id={turn || undefined} data-post={item.kind === "message" ? item.post?.reason : undefined} data-post-status={item.kind === "message" ? item.post?.status : undefined} data-highlighted={highlighted || undefined}
      className={cx("group/msg relative min-w-0 max-w-full", role === "user" ? cx("max-w-[85%] md:max-w-[72%]", other ? "self-start" : "self-end") : role === "bot" || item.kind === "stop" ? "self-stretch" : "max-w-[34rem] self-center", highlighted && "jump-highlight")}>
      {body}
    </article>
  );
}, (a, b) => a.chat === b.chat && a.saved === b.saved && a.highlighted === b.highlighted && a.find === b.find && a.foundAt === b.foundAt && a.send === b.send && a.retry === b.retry && a.retryLabel === b.retryLabel && sameItem(a.item, b.item));

function sameItem(a: ChatItem, b: ChatItem): boolean {
  if (a.kind === "message" && b.kind === "message") return a.message === b.message && a.agentUrl === b.agentUrl && a.start === b.start && a.next === b.next && a.change === b.change && a.post === b.post && (a.steps === b.steps || (!a.steps.length && !b.steps.length));
  if (a.kind === "out" && b.kind === "out") return a.out === b.out;
  if (a.kind === "start" && b.kind === "start") return a.start === b.start;
  if (a.kind === "stop" && b.kind === "stop") return a.stop.turnId === b.stop.turnId && a.stop.at === b.stop.at;
  if (a.kind === "live" && b.kind === "live") return a.activity === b.activity && a.turn.id === b.turn.id && a.turn.agentUrl === b.turn.agentUrl && a.turn.status === b.turn.status && a.turn.startedAt === b.turn.startedAt && a.to === b.to;
  return a.kind === "failed" && b.kind === "failed" && a.turn.error === b.turn.error && a.turn.canRetry === b.turn.canRetry && a.turn.agentUrl === b.turn.agentUrl;
}
