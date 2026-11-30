// Grimm's page state: the rows the stream last sent and the thread as the page holds it, shared by
// every surface module (thread, header, team, Fleet, focus, composer).

import type { SSEStream } from "../api/sse";
import type { GrimmSessionSSEEventMap, GrimmWorkerSSEEventMap } from "../api/types.gen";
import { $, el, esc, provClass } from "./dom";
import { renderMarkdown } from "./markdown";
import type {
  GrimmBusMessage,
  GrimmDirective,
  GrimmHostRow,
  GrimmLogEntry,
  GrimmQuotaCandidate,
  GrimmSession,
  GrimmThreadItem,
  GrimmWorker,
  GrimmWorkflowItem,
} from "./types";

export interface GrimmState {
  id: string;
  session: GrimmSession;
  workers: GrimmWorker[];
  directives: GrimmDirective[];
  quota: GrimmQuotaCandidate[];
  items: Map<string, GrimmThreadItem>;
  nodes: Map<string, HTMLElement>;
  order: string[];
  bus: GrimmBusMessage[];
  workedOpen: Map<string, boolean>;
  workedNodes: Map<string, HTMLDetailsElement>;
  focus: string | null;
  focusTab: string;
  focusES: SSEStream<GrimmWorkerSSEEventMap> | null;
  focusReconnectTimer: ReturnType<typeof setTimeout> | null;
  focusReconnectDelay: number;
  focusEntries: Map<number, GrimmLogEntry>;
  focusWorker: GrimmWorker | null;
  focusTaskOpen: Map<string, boolean>;
  focusBusOpen: Set<string | number>;
  focusLogOpen: Set<string>;
  es: SSEStream<GrimmSessionSSEEventMap> | null;
  lastEventId: string;
  hiddenAt: number;
  reconnectTimer: ReturnType<typeof setTimeout> | null;
  reconnectDelay: number;
  optimistic: Map<string, GrimmThreadItem>;
  optimisticWorking: boolean;
  mdTimers: Map<string, ReturnType<typeof setTimeout>>;
  mdParsedText: Map<string, string>;
  mdLastAt: Map<string, number>;
  pinned: boolean;
  ready: boolean;
  gotThread: boolean;
  gotState: boolean;
  unseen: number;
  older: boolean;
  beforeCursor: string;
  detached: boolean;
  jumpingToHash: boolean;
  // Fleet: the session's linked workflow runs (the workflow_runs event) and its host's latest reading.
  runs: GrimmWorkflowItem[];
  hostReading: GrimmHostRow | null;
}

let toastTimer: ReturnType<typeof setTimeout> | undefined;
export function toast(msg: string, bad?: boolean): void {
  let t = $("#g-toast");
  if (!t) { t = el("div", "g-toast"); t.id = "g-toast"; t.setAttribute("role", "status"); document.body.append(t); }
  t.textContent = msg; t.className = "g-toast " + (bad ? "bad" : "ok"); t.hidden = false;
  clearTimeout(toastTimer); toastTimer = setTimeout(() => { if (t) t.hidden = true; }, 4200);
}

// ---------- state ----------
export const root = $("#grimm");
export const S: GrimmState = {
  id: root ? root.dataset.session || "" : "",
  session: {}, workers: [], directives: [], quota: [],
  items: new Map(), nodes: new Map(), order: [], bus: [],
  workedOpen: new Map(), workedNodes: new Map(),
  focus: null, focusTab: "updates", focusES: null, focusReconnectTimer: null, focusReconnectDelay: 1000, focusEntries: new Map(), focusWorker: null,
  focusTaskOpen: new Map(), focusBusOpen: new Set(), focusLogOpen: new Set(),
  es: null, lastEventId: "", hiddenAt: 0, reconnectTimer: null, reconnectDelay: 1000,
  optimistic: new Map(), optimisticWorking: false,
  mdTimers: new Map(), mdParsedText: new Map(), mdLastAt: new Map(),
  pinned: true, ready: false, gotThread: false, gotState: false, unseen: 0,
  older: false, beforeCursor: "", detached: false, jumpingToHash: false,
  runs: [], hostReading: null,
};

export function workerByName(name: string | null | undefined): GrimmWorker | undefined {
  return S.workers.find((w) => w.name === name);
}
export function knownNames(): string[] {
  return S.workers.map((w) => w.name).filter((n) => n.length > 2);
}
export function chipHTML(name: string): string {
  const w = workerByName(name);
  return `<span class="g-wchip ${w ? provClass(w.provider) : "p-other"}" data-worker="${esc(name)}"><i></i>${esc(name)}</span>`;
}
export function md(src: unknown, names?: string[], worktreeOverride?: string): string {
  const baseDir = worktreeOverride !== undefined ? worktreeOverride : ((S && S.session && (S.session.worktree || S.session.repo)) || "");
  return renderMarkdown(src, names, baseDir, chipHTML);
}

export function managerWorking(): boolean {
  return !isArchived() && (S.optimisticWorking || ["working", "starting"].includes(S.session.manager_state || ""));
}
export function isArchived(): boolean {
  return (S.session.status || root?.dataset.status) === "archived";
}

// The phone layout: one column with Needs you, Fleet and Chat tabs.
export const PHONE_MQ = "(max-width: 780px)";
export function isPhone(): boolean {
  return typeof matchMedia === "function" && matchMedia(PHONE_MQ).matches;
}
