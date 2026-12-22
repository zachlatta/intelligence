// One row of a chat. A sent message and the same message back from the server are one component
// under one key, as are a live reply and the reply it becomes, so each changes in place.

import { memo, useLayoutEffect, useRef, useState, type ReactNode } from "react";
import type { BotStreamCard, BotStreamMessage, BotStreamStart, BotStreamTool, BotStreamTurn } from "../api/types.gen";
import { toolSummary } from "../bots/logic";
import { mountMCPAppCard } from "../bots/mcp_host";
import { showFiles } from "./attachments";
import { startText, type ChatItem, type OutMessage } from "./chatstate";
import { patchHTML } from "./html";
import { cx, Icon, Time, useApp, useEngine } from "./ui";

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

/** McpApp is one MCP App card: mounted once, so its frame is never loaded again while it shows. */
const McpApp = memo(function McpApp({ card, send }: { card: BotStreamCard; send: (text: string) => Promise<void> }): ReactNode {
  const ref = useRef<HTMLDivElement>(null);
  const sendRef = useRef(send);
  sendRef.current = send;
  const cardRef = useRef(card);
  useLayoutEffect(() => {
    const app = mountMCPAppCard(cardRef.current, { sendMessage: (text) => sendRef.current(text) });
    ref.current?.append(app.element);
    return () => {
      app.destroy();
      app.element.remove();
    };
  }, []);
  return <div ref={ref} />;
}, (a, b) => a.card.id === b.card.id);

function Steps({ tools, turn, open, onToggle }: { tools: BotStreamTool[]; turn: BotStreamTurn | null; open: boolean; onToggle: (open: boolean) => void }): ReactNode {
  const text = toolSummary(tools);
  if (!text) return null;
  const last = tools[tools.length - 1];
  const busy = turn !== null && (last?.status === "running" || last?.status === "");
  return (
    <details className="group/steps mb-2 text-[13px] text-muted" open={open} onToggle={(e) => onToggle(e.currentTarget.open)} data-tools>
      <summary className="tap -ml-2 inline-flex max-w-full items-center gap-2 rounded-lg px-2 py-1 hover:bg-raised">
        <span className={cx("inline-flex", busy && "breathe")}><Icon name="tool" size={14} /></span>
        <span className="truncate">{text}</span>
        <span className="inline-flex transition-transform group-open/steps:rotate-180"><Icon name="chevron" size={14} /></span>
      </summary>
      <ul className="ml-1 mt-1 grid gap-1 border-0 border-l border-solid border-line pl-3">
        {tools.map((t) => (
          <li key={t.seq} title={t.tool} className={cx("text-[12.5px] wrap-anywhere", t.status === "failed" && "text-red", (t.status === "running" || !t.status) && "text-fg-2")}>{t.label}</li>
        ))}
      </ul>
      {open && turn && <LiveTranscript turn={turn} />}
    </details>
  );
}

/** LiveTranscript is the running turn's agent's own transcript, as its page shows it. */
function LiveTranscript({ turn }: { turn: BotStreamTurn }): ReactNode {
  const blocks = useApp((s) => {
    const t = Object.values(s.threads).find((x) => x.transcript.agentId !== "" && x.transcript.agentId === turn.agentId);
    return t?.transcript.blocks;
  });
  if (!turn.agentUrl) return null;
  return (
    <div className="mt-2 pl-1" data-live-steps>
      {blocks && blocks.length > 0 && (
        <div className="max-h-52 overflow-y-auto border-0 border-l border-solid border-line pl-3 text-[12.5px]">
          {blocks.map((b) => <Html key={b.seq} html={b.html} />)}
        </div>
      )}
    </div>
  );
}

function Meta({ m, agentUrl }: { m: BotStreamMessage; agentUrl: string }): ReactNode {
  const who = m.role === "bot" && m.originClass === "routine" ? "Routine" : "";
  return (
    <div className={cx("mt-1 flex min-h-[1.1rem] items-center gap-2 text-xs text-muted", !who && "opacity-0 transition-opacity group-hover/msg:opacity-100 group-focus-within/msg:opacity-100 [@media(hover:none)]:opacity-100",
      m.fromOwner && "justify-end")}>
      {who && <span className="font-medium">{who}</span>}
      <Time at={m.createdAt} />
      {agentUrl && <a data-transcript className="text-muted hover:text-fg hover:underline" href={agentUrl} target="_blank" rel="noopener">Transcript</a>}
    </div>
  );
}

/** BotReply is a bot's reply, live (turn) or posted (message). */
function BotReply(props: { message: BotStreamMessage | null; turn: BotStreamTurn | null; html: string; tools: BotStreamTool[]; agentUrl: string; send: (text: string) => Promise<void> }): ReactNode {
  const [open, setOpen] = useState(false); // steps the reader opened stay open as they change
  const { message, turn, html } = props;
  return (
    <>
      <Steps tools={props.tools} turn={turn} open={open} onToggle={setOpen} />
      {html ? <Html html={html} className="text-base" /> : <p className="breathe text-[15px] text-muted">Thinking…</p>}
      {message?.cards?.map((c) => c.appUrl && <McpApp key={c.id} card={c} send={props.send} />)}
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
  if (out.status !== "failed") {
    const text = { uploading: "Uploading…", sending: "Sending…", sent: "Sent" }[out.status];
    return <div className="mt-1 min-h-[1.1rem] text-right text-xs text-muted" data-out={out.status}>{text}</div>;
  }
  const act = "tap rounded-md px-1.5 font-medium text-fg underline underline-offset-2";
  const edit = (): void => {
    const words = engine.outbox.discard(out.clientId);
    const goal = out.goalId && engine.goal(out.botId, out.goalId);
    if (goal) engine.answering(out.threadId, goal);
    window.dispatchEvent(new CustomEvent("bots-next:edit", { detail: { threadId: out.threadId, text: words } }));
  };
  return (
    <div className="mt-1 flex flex-wrap items-center justify-end gap-x-1 text-xs text-red" role="alert" data-out="failed">
      <span>Not sent. {out.error}{out.lostFiles && " Attach its files again."}</span>
      {!out.lostFiles && <button type="button" className={act} onClick={() => engine.outbox.retry(out.clientId)}>Retry</button>}
      <button type="button" className={act} onClick={edit}>Edit</button>
      <button type="button" className={act} onClick={() => engine.outbox.discard(out.clientId)}>Discard</button>
    </div>
  );
}

/** StartLine says why a turn could not start and whether it is being tried again, with a Retry once it is not. */
function StartLine({ start, retry, className }: { start: BotStreamStart; retry: (turnId: string) => Promise<boolean>; className?: string }): ReactNode {
  const { before, at, after } = startText(start);
  return (
    <div className={cx("text-[13px] leading-normal", start.retrying ? "text-muted" : "text-fg-2", className)} role="status" title={start.detail}
      data-start={start.turnId} data-retrying={start.retrying || undefined}>
      <span>{before}{at && <Time at={at} />}{after}</span>
      {start.canRetry && <StartRetry retry={() => retry(start.turnId)} />}
    </div>
  );
}

function StartRetry({ retry }: { retry: () => Promise<boolean> }): ReactNode {
  const [busy, setBusy] = useState(false); // until the stream says it is being tried again
  const click = (): void => {
    setBusy(true);
    void retry().then((ok) => ok || setBusy(false));
  };
  return (
    <button type="button" disabled={busy} onClick={click}
      className="tap ml-2 rounded-full border border-solid border-line-strong px-3.5 py-1 font-semibold text-fg hover:bg-raised disabled:opacity-60">Retry</button>
  );
}

/** OtherMessage is what another bot or an agent wrote to this one: on the other side from the owner's words, under its name. */
function OtherMessage({ message, start, retry }: { message: BotStreamMessage; start?: BotStreamStart; retry: (turnId: string) => Promise<boolean> }): ReactNode {
  return (
    <>
      <div className="mb-1 text-[13px] font-semibold text-fg-2 wrap-anywhere" data-sender>{message.sender}</div>
      <Html html={message.html} className="rounded-[20px] border border-solid border-line-strong px-4 py-2.5 text-[15px] leading-normal" />
      {start && <StartLine start={start} retry={retry} className="mt-1.5" />}
      <Meta m={message} agentUrl="" />
    </>
  );
}

/** UserMessage is the owner's own message, sent or being sent. */
function UserMessage({ message, out, start, retry }: { message: BotStreamMessage | null; out: OutMessage | null; start?: BotStreamStart; retry: (turnId: string) => Promise<boolean> }): ReactNode {
  const bubble = "on-raised rounded-[20px] bg-raised px-4 py-2.5 text-[15px] leading-normal";
  return (
    <>
      {message ? <Html html={message.html} className={bubble} /> : (
        <div className={cx("prose whitespace-pre-wrap", bubble)}>
          {out?.text}
          {out?.files.map((f, i) => <div key={i} className="text-[12.5px] text-muted">{f}</div>)}
        </div>
      )}
      {start && <StartLine start={start} retry={retry} className="mt-1.5 text-right" />}
      {message ? <Meta m={message} agentUrl="" /> : out && <OutState out={out} />}
    </>
  );
}

/** TurnFailed says a turn that did start ended without a reply. */
function TurnFailed({ turn }: { turn: BotStreamTurn }): ReactNode {
  return (
    <div className="rounded-xl bg-red-bg px-4 py-2.5 text-[13.5px] text-red" role="status" data-turn-failed={turn.id}>
      <strong className="font-semibold">This turn failed.</strong> <span className="wrap-anywhere">{turn.error}</span>
      {turn.agentUrl && <a className="ml-2 text-red underline" href={turn.agentUrl} target="_blank" rel="noopener">Transcript</a>}
    </div>
  );
}

export const Row = memo(function Row({ item, send, retry }: { item: ChatItem; send: (text: string) => Promise<void>; retry: (turnId: string) => Promise<boolean> }): ReactNode {
  const role = item.kind === "message" ? item.message.role : item.kind === "out" ? "user" : item.kind === "start" ? "system" : "bot";
  const id = item.kind === "message" ? item.message.id : undefined;
  const turn = item.kind === "message" ? item.message.turnId : item.kind === "out" ? undefined : item.kind === "start" ? item.start.turnId : item.turn.id;
  const other = item.kind === "message" && role === "user" && !item.message.fromOwner;
  let body: ReactNode;
  if (item.kind === "failed") body = <TurnFailed turn={item.turn} />;
  else if (item.kind === "start") body = <StartLine start={item.start} retry={retry} className="text-center" />;
  else if (other) body = <OtherMessage message={item.message} start={item.start} retry={retry} />;
  else if (role === "user") body = <UserMessage message={item.kind === "message" ? item.message : null} out={item.kind === "out" ? item.out : null}
    start={item.kind === "message" ? item.start : undefined} retry={retry} />;
  else if (role === "bot") {
    body = item.kind === "message"
      ? <BotReply message={item.message} turn={null} html={item.message.html} tools={item.tools} agentUrl={item.agentUrl} send={send} />
      : item.kind === "live" && <BotReply message={null} turn={item.turn} html={item.activity?.html ?? ""} tools={item.activity?.tools ?? []} agentUrl="" send={send} />;
  } else if (item.kind === "message") body = <Html html={item.message.html} className="text-center text-[13px] text-muted" />;
  return (
    <article data-key={item.key} data-role={role} data-kind={item.kind} data-message-id={id} data-from={other ? "other" : undefined} data-turn-id={turn || undefined}
      className={cx("group/msg relative min-w-0 max-w-full", role === "user" ? cx("max-w-[85%] md:max-w-[72%]", other ? "self-start" : "self-end") : role === "bot" ? "self-stretch" : "max-w-[34rem] self-center")}>
      {body}
    </article>
  );
}, (a, b) => a.send === b.send && a.retry === b.retry && sameItem(a.item, b.item));

function sameItem(a: ChatItem, b: ChatItem): boolean {
  if (a.kind === "message" && b.kind === "message") return a.message === b.message && a.agentUrl === b.agentUrl && a.start === b.start && (a.tools === b.tools || (!a.tools.length && !b.tools.length));
  if (a.kind === "out" && b.kind === "out") return a.out === b.out;
  if (a.kind === "start" && b.kind === "start") return a.start === b.start;
  if (a.kind === "live" && b.kind === "live") return a.activity === b.activity && a.turn.id === b.turn.id && a.turn.agentUrl === b.turn.agentUrl;
  return a.kind === "failed" && b.kind === "failed" && a.turn.error === b.turn.error && a.turn.agentUrl === b.turn.agentUrl;
}
