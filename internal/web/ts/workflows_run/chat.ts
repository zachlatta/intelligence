// The run page's live chat: what the run's agents say and do, and the run's own moves between
// them, as GET /api/workflow-runs/{id}/stream sends them. Every agent's transcript blocks and every
// run event are one list in time order; a tab shows one agent's alone. The list follows the newest
// while the reader is at its end, and stays put (offering "Jump to latest") once they scroll up.

import { openSSEStream, type SSEStream } from "../api/sse";
import type {
  RunSSEEventMap,
  RunStreamAgent,
  RunStreamAgents,
  RunStreamBlocks,
  RunStreamEvent,
  RunStreamRun,
} from "../api/types.gen";

export interface RunChatOptions {
  /** The run's id. */
  run: string;
  /** Called when the run's state changes, or a move arrives: the page refreshes around the chat. */
  onRunChange?: (state: RunStreamRun) => void;
  /** Formats a time for an item's header; the page's local time when it has one. */
  formatTime?: (d: Date) => string;
}

export interface RunChat {
  /** The stream, while it is open. */
  readonly stream: SSEStream<RunSSEEventMap> | null;
  /** Whether the list follows the newest item. */
  readonly following: boolean;
  /** The agent the tabs show ("" for all). */
  readonly selected: string;
  select(agent: string): void;
  jumpToLatest(): void;
  close(): void;
}

// How close to the end (px) counts as at the end, so a reader who scrolled near it still follows.
const NEAR_END = 48;

// What a move says, as the divider between the agents' words shows it.
function moveTitle(e: RunStreamEvent): string {
  const step = e.stepTitle ? e.stepTitle : "the step";
  switch (e.kind) {
    case "next":
      return e.toStepTitle ? `✓ ${step} → ${e.toStepTitle}` : `✓ ${step} done`;
    case "skip":
      return e.toStepTitle ? `↷ Skipped ${step} → ${e.toStepTitle}` : `↷ Skipped ${step}`;
    case "back":
      return `↩ Sent back to ${e.toStepTitle || "an earlier step"}`;
    case "done":
      return "✓ Run finished";
    case "fail":
      return "✕ Run failed";
    case "cancel":
      return "Run canceled";
    case "ask":
      return e.toStepTitle ? `? Asked you ahead, for ${e.toStepTitle}` : `? Asking you${e.stepTitle ? ` at ${e.stepTitle}` : ""}`;
    case "reply":
      return "↪ Reply sent";
    case "signoff_approved":
      return "✓ Sign-off approved";
    case "land_check":
      return "Land check";
    case "denied":
      return "✕ Denied";
    case "signoff_required":
      return "Sign-off needs you";
    case "started":
      return "Run started";
    case "submitted":
      return "Submitted";
    case "workspace":
      return "Orchestrator started";
    case "stalled":
      return "Stalled";
    case "resume":
      return "Resumed";
    default:
      return e.kind;
  }
}

/** What the tabs and headers call an agent: its role for the run's own two, else its title. */
export function shortLabel(a: RunStreamAgent): string {
  if (a.role === "orchestrator") return "Orchestrator";
  if (a.role === "project") return "Project finder";
  return a.title || a.id;
}

function at(el: Element): number {
  return Number((el as HTMLElement).dataset.at || 0);
}

/** Mounts the chat on the page's #chat section and opens the stream. */
export function mountRunChat(section: HTMLElement, opts: RunChatOptions): RunChat {
  const scroller = section.querySelector<HTMLElement>("#chat-scroll");
  const log = section.querySelector<HTMLElement>("#chat-log");
  const tabs = section.querySelector<HTMLElement>("#agent-tabs");
  const jump = section.querySelector<HTMLButtonElement>("#jump-latest");
  const status = section.querySelector<HTMLElement>("#stream-status");
  const dot = section.querySelector<HTMLElement>("#stream-dot");
  const activity = section.querySelector<HTMLInputElement>("#show-activity");
  const transcriptLink = section.querySelector<HTMLAnchorElement>("#open-transcript");
  const empty = section.querySelector<HTMLElement>("#chat-empty");
  const noteBox = section.querySelector<HTMLElement>("#transcript-note");
  const fmt =
    opts.formatTime ??
    ((d: Date) => d.toLocaleTimeString(undefined, { hour: "numeric", minute: "2-digit" }));
  const agents = new Map<string, RunStreamAgent>();
  let selected = "";
  let following = true;
  let unseen = 0;
  let stream: SSEStream<RunSSEEventMap> | null = null;
  let finished = false;
  let lastState: RunStreamRun | null = null;
  let order = 0; // ties in time keep arrival order

  const setStatus = (text: string, live: boolean | null): void => {
    if (status) status.textContent = text;
    if (dot) {
      dot.classList.toggle("on", live === true);
      dot.classList.toggle("off", live === false);
    }
  };

  const atEnd = (): boolean =>
    !scroller || scroller.scrollHeight - scroller.scrollTop - scroller.clientHeight <= NEAR_END;

  const toEnd = (): void => {
    if (scroller) scroller.scrollTop = scroller.scrollHeight;
  };

  const showJump = (): void => {
    if (!jump) return;
    jump.hidden = following;
    jump.textContent = unseen > 0 ? `${unseen} new · Jump to latest ↓` : "Jump to latest ↓";
  };

  scroller?.addEventListener("scroll", () => {
    following = atEnd();
    if (following) unseen = 0;
    showJump();
  });
  jump?.addEventListener("click", () => {
    following = true;
    unseen = 0;
    toEnd();
    showJump();
  });
  activity?.addEventListener("change", () => {
    section.classList.toggle("show-activity", activity.checked);
    if (following) toEnd();
  });

  // visible reports whether item shows under the selected tab: an agent's own items and the run's
  // moves for one agent; everything for all.
  const visible = (el: HTMLElement): boolean => {
    if (!selected) return true;
    if (el.dataset.agent) return el.dataset.agent === selected;
    return el.classList.contains("ci-move");
  };

  // relink sets each block's "cont" (its header hidden): it follows a block of the same agent with
  // nothing shown between them.
  const relink = (): void => {
    if (!log) return;
    let prevAgent = "";
    for (const child of Array.from(log.children)) {
      const el = child as HTMLElement;
      if (el.hidden) continue;
      const agent = el.classList.contains("ci-block") ? el.dataset.agent || "" : "";
      el.classList.toggle("cont", agent !== "" && agent === prevAgent);
      prevAgent = agent;
    }
  };

  // place inserts el in time order, after every item at or before its time (most go at the end).
  const place = (el: HTMLElement): void => {
    if (!log) return;
    el.dataset.order = String(++order);
    el.hidden = !visible(el);
    const t = at(el);
    let after: Element | null = log.lastElementChild;
    while (after && at(after) > t) after = after.previousElementSibling;
    if (after) after.after(el);
    else log.prepend(el);
  };

  const agentLabel = (id: string): string => {
    const a = agents.get(id);
    if (!a) return id;
    return shortLabel(a);
  };

  const header = (agent: string, when: Date | null): HTMLElement => {
    const who = document.createElement("div");
    who.className = "ci-who";
    const name = document.createElement("span");
    name.className = "ci-agent";
    const a = agents.get(agent);
    if (a?.role === "orchestrator") name.classList.add("orchestrator");
    const link = document.createElement("a");
    link.href = a?.url || "#";
    link.textContent = agentLabel(agent);
    name.append(link);
    who.append(name);
    if (when) {
      const t = document.createElement("time");
      t.dateTime = when.toISOString();
      t.textContent = fmt(when);
      who.append(t);
    }
    return who;
  };

  // added is called after items arrive: follow them, or count them for the jump button.
  const added = (n: number): void => {
    relink();
    if (n === 0) return;
    if (following) {
      toEnd();
    } else {
      unseen += n;
      showJump();
    }
  };

  const onBlocks = (b: RunStreamBlocks): void => {
    if (!log) return;
    // what was there from b.from on (all of it on a reset) is replaced
    for (const el of Array.from(log.querySelectorAll<HTMLElement>(".ci-block, .ci-earlier"))) {
      if (el.dataset.agent !== b.agentId) continue;
      if (b.reset || (el.classList.contains("ci-block") && Number(el.dataset.seq) >= b.from)) el.remove();
    }
    let fresh = 0;
    let prevAt = 0;
    for (const blk of b.blocks) {
      const el = document.createElement("div");
      el.className = "ci ci-block";
      el.dataset.agent = b.agentId;
      el.dataset.seq = String(blk.seq);
      el.dataset.kind = blk.kind;
      const when = blk.at ? new Date(blk.at) : null;
      const t = when ? when.getTime() : prevAt;
      prevAt = t;
      el.dataset.at = String(t);
      el.append(header(b.agentId, when));
      const body = document.createElement("div");
      body.innerHTML = blk.html; // rendered by the server from the transcript, its HTML escaped
      el.append(...Array.from(body.childNodes));
      place(el);
      fresh++;
    }
    if (b.truncated && b.blocks.length > 0) {
      const first = b.blocks[0];
      const el = document.createElement("p");
      el.className = "ci ci-earlier";
      el.dataset.agent = b.agentId;
      el.dataset.at = String(first?.at ? new Date(first.at).getTime() - 1 : 0);
      const a = document.createElement("a");
      a.href = b.url;
      a.textContent = `Earlier from ${agentLabel(b.agentId)}: open the full transcript ↗`;
      el.append(a);
      place(el);
    }
    added(b.reset ? 0 : fresh);
    if (b.reset && following) toEnd();
  };

  const onEvent = (e: RunStreamEvent): void => {
    if (!log || log.querySelector(`[data-event-id="${e.id}"]`)) return;
    const el = document.createElement("div");
    el.dataset.eventId = String(e.id);
    el.dataset.at = String(new Date(e.at).getTime());
    const html = document.createElement("div");
    html.innerHTML = e.html; // rendered by the server's run-event-body template
    if (e.transition) {
      el.className = `ci ci-move mv-${e.kind}`;
      const mv = document.createElement("div");
      mv.className = "mv";
      const title = document.createElement("span");
      title.className = "mv-title";
      title.textContent = moveTitle(e);
      const text = document.createElement("span");
      text.className = "mv-text";
      text.append(...Array.from(html.childNodes));
      const t = document.createElement("time");
      t.dateTime = e.at;
      t.className = "ev-time";
      t.textContent = fmt(new Date(e.at));
      mv.append(title, text, t);
      el.append(mv);
    } else {
      el.className = `ci ci-event${e.kind === "status" ? " status" : ""}`;
      const t = document.createElement("time");
      t.dateTime = e.at;
      t.className = "ev-time";
      t.textContent = fmt(new Date(e.at));
      el.append(t, ...Array.from(html.childNodes));
    }
    place(el);
    added(e.kind === "status" && !section.classList.contains("show-activity") ? 0 : 1);
    if (e.transition) opts.onRunChange?.(lastState ?? ({} as RunStreamRun));
  };

  const renderTabs = (): void => {
    if (!tabs) return;
    const make = (id: string, label: string, running: boolean): HTMLButtonElement => {
      const b = document.createElement("button");
      b.type = "button";
      b.className = "agent-tab";
      b.setAttribute("role", "tab");
      b.dataset.agent = id;
      b.setAttribute("aria-selected", String(id === selected));
      if (id) {
        const d = document.createElement("span");
        d.className = running ? "ag-dot on" : "ag-dot";
        b.append(d);
      }
      b.append(label);
      return b;
    };
    const list = [make("", "All agents", false)];
    for (const a of agents.values()) {
      const b = make(a.id, shortLabel(a), a.status === "running");
      b.title = `${a.title || a.id} · ${a.provider}${a.model ? ` · ${a.model}` : ""} · ${a.status}`;
      list.push(b);
    }
    tabs.replaceChildren(...list);
  };

  // linkTranscript points the link at the selected agent, else at the newest orchestrator: an agent of the
  // list, which the server knows.
  const linkTranscript = (): void => {
    if (!transcriptLink) return;
    const a = agents.get(selected);
    const target = a ?? Array.from(agents.values()).findLast((x) => x.role === "orchestrator");
    transcriptLink.hidden = !target;
    if (!target) return;
    transcriptLink.href = target.url;
    transcriptLink.textContent = `Open ${a ? `${shortLabel(a)}'s` : "the orchestrator's"} full transcript ↗`;
  };

  const select = (agent: string): void => {
    selected = agents.has(agent) ? agent : "";
    for (const b of Array.from(tabs?.querySelectorAll<HTMLElement>(".agent-tab") ?? [])) {
      b.setAttribute("aria-selected", String((b.dataset.agent || "") === selected));
    }
    for (const child of Array.from(log?.children ?? [])) {
      const el = child as HTMLElement;
      el.hidden = !visible(el);
    }
    linkTranscript();
    relink();
    following = true;
    unseen = 0;
    toEnd();
    showJump();
  };

  tabs?.addEventListener("click", (ev) => {
    const b = (ev.target as Element | null)?.closest<HTMLElement>(".agent-tab");
    if (b) select(b.dataset.agent || "");
  });

  const onAgents = ({ agents: list, note }: RunStreamAgents): void => {
    agents.clear();
    for (const a of list) agents.set(a.id, a);
    renderTabs();
    if (selected && !agents.has(selected)) select("");
    else linkTranscript();
    if (empty) empty.hidden = !!note; // the note says why nothing is there
    if (noteBox) {
      noteBox.textContent = note;
      noteBox.hidden = !note;
    }
    // headers of blocks already shown take the agents' current names
    for (const el of Array.from(log?.querySelectorAll<HTMLElement>(".ci-block .ci-agent a") ?? [])) {
      const id = el.closest<HTMLElement>(".ci-block")?.dataset.agent || "";
      if (agents.has(id)) el.textContent = agentLabel(id);
    }
  };

  const onRun = (s: RunStreamRun): void => {
    const changed =
      lastState !== null &&
      (lastState.status !== s.status ||
        lastState.statusLabel !== s.statusLabel ||
        lastState.step !== s.step ||
        lastState.currentActivity !== s.currentActivity);
    lastState = s;
    if (changed) opts.onRunChange?.(s);
  };

  stream = openSSEStream<RunSSEEventMap>(`/api/workflow-runs/${encodeURIComponent(opts.run)}/stream`, {
    events: ["run", "agents", "run_event", "blocks", "ready", "done"],
    onOpen: () => setStatus("Live", true),
    onError: () => {
      if (!finished) setStatus("Reconnecting…", false);
    },
    on: {
      run: onRun,
      agents: (d) => onAgents(d),
      run_event: onEvent,
      blocks: onBlocks,
      ready: (s) => {
        onRun(s);
        setStatus(s.terminal ? "Run finished" : "Live", !s.terminal);
        following = true;
        toEnd();
      },
      done: (s) => {
        finished = true;
        onRun(s);
        setStatus("Run finished", false);
        stream?.close();
      },
    },
  });

  return {
    get stream() {
      return stream;
    },
    get following() {
      return following;
    },
    get selected() {
      return selected;
    },
    select,
    jumpToLatest: () => jump?.click(),
    close: () => {
      finished = true;
      stream?.close();
    },
  };
}
