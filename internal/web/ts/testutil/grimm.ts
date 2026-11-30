import { readdirSync, readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import type { GrimmRunsAPI } from "../grimm/types.ts";
import { installDom, loadWebScript, type DomEnv } from "./dom.ts";

// Loaders for the bundled Grimm scripts (dist/grimm.js and dist/grimm_runs.js, kept equal to their
// TypeScript sources by TestWebDistMatchesTS) in a fresh happy-dom page.

type StreamListener = (e: { data: string; lastEventId: string }) => void;

/** Stands in for EventSource: records each stream the page opens so a test can push events. */
export class FakeEventSource {
  static sources: FakeEventSource[] = [];
  readonly listeners = new Map<string, StreamListener[]>();
  readyState = 1;
  closed = false;
  onopen: (() => void) | null = null;
  onerror: (() => void) | null = null;
  constructor(readonly url: string) {
    FakeEventSource.sources.push(this);
  }
  addEventListener(ev: string, fn: StreamListener): void {
    const list = this.listeners.get(ev) ?? [];
    list.push(fn);
    this.listeners.set(ev, list);
  }
  /** Delivers an event; data is JSON-encoded unless it is already a string. */
  emit(ev: string, data: unknown, lastEventId = ""): void {
    const raw = typeof data === "string" ? data : JSON.stringify(data);
    for (const fn of this.listeners.get(ev) ?? []) fn({ data: raw, lastEventId });
  }
  close(): void {
    this.closed = true;
    this.readyState = 2;
  }
}

/** The page's session stream: the first EventSource grimm.js opened. */
export function sessionStream(): FakeEventSource {
  const es = FakeEventSource.sources[0];
  if (!es) throw new Error("grimm.js opened no session stream");
  return es;
}

const TAG_FOR_TYPE: Record<string, string> = {
  HTMLAnchorElement: "a",
  HTMLButtonElement: "button",
  HTMLFormElement: "form",
  HTMLInputElement: "input",
  HTMLSelectElement: "select",
  HTMLTextAreaElement: "textarea",
  HTMLDetailsElement: "details",
  HTMLDialogElement: "dialog",
};
// Elements grimm.ts reads form state from without naming their type at the lookup.
const TAG_OVERRIDES: Record<string, string> = {
  "g-composer": "form",
  "g-directive-form": "form",
  "g-focus-form": "form",
  "g-focus-input": "textarea",
  "g-attach-picker": "input",
};
const VOID_TAGS = new Set(["input"]);

let grimmIds: [string, string][] | null = null;

/** grimm.ts and the surface modules it is split into (grimm/*.ts), tests left out. */
function grimmSources(): string {
  const dir = fileURLToPath(new URL("../grimm/", import.meta.url));
  const files = readdirSync(dir)
    .filter((f) => f.endsWith(".ts") && !f.endsWith(".test.ts") && !f.endsWith(".d.ts"))
    .sort()
    .map((f) => dir + f);
  return [fileURLToPath(new URL("../grimm.ts", import.meta.url)), ...files]
    .map((p) => readFileSync(p, "utf8"))
    .join("\n");
}

/** Every element id Grimm's scripts look up, with the tag its lookup's type implies (div otherwise). */
function grimmPageIds(): [string, string][] {
  if (grimmIds) return grimmIds;
  const src = grimmSources();
  const tags = new Map<string, string>();
  for (const m of src.matchAll(/"#([a-z][\w-]*)"/g)) {
    const id = m[1];
    if (id && !tags.has(id)) tags.set(id, "div");
  }
  for (const m of src.matchAll(/\$<(HTML\w+Element)>\("#([a-z][\w-]*)"/g)) {
    const [, type, id] = m;
    if (type && id) tags.set(id, TAG_FOR_TYPE[type] ?? "div");
  }
  for (const [id, tag] of Object.entries(TAG_OVERRIDES)) tags.set(id, tag);
  tags.delete("grimm");
  grimmIds = [...tags.entries()];
  return grimmIds;
}

export interface GrimmPageOptions {
  /** data-* attributes on #grimm (camelCase keys, as in dataset). */
  dataset?: Record<string, string>;
  /** Ids rendered with the hidden attribute. */
  hidden?: string[];
  /** Inner HTML for particular ids. */
  inner?: Record<string, string>;
  /** Ids to leave out of the page. */
  omit?: string[];
  /** Extra markup appended inside #grimm. */
  extra?: string;
}

/** A Grimm page holding every element grimm.ts looks up, inside #grimm. */
export function grimmPageHTML(opts: GrimmPageOptions = {}): string {
  const hidden = new Set(opts.hidden ?? []);
  const omit = new Set(opts.omit ?? []);
  const data = Object.entries(opts.dataset ?? {})
    .map(([k, v]) => ` data-${k.replace(/[A-Z]/g, (c) => "-" + c.toLowerCase())}="${v.replaceAll("&", "&amp;").replaceAll('"', "&quot;")}"`)
    .join("");
  const body = grimmPageIds()
    .filter(([id]) => !omit.has(id))
    .map(([id, tag]) => {
      const attrs = ` id="${id}"${hidden.has(id) ? " hidden" : ""}`;
      return VOID_TAGS.has(tag) ? `<${tag}${attrs}>` : `<${tag}${attrs}>${opts.inner?.[id] ?? ""}</${tag}>`;
    })
    .join("");
  return `<body><div id="grimm"${data}>${body}${opts.extra ?? ""}</div></body>`;
}

export interface GrimmEnv {
  dom: DomEnv;
  // grimmLabels is typed loosely in globals.d.ts until its callers move to TypeScript.
  L: Record<string, any>;
  runs: GrimmRunsAPI | undefined;
}

/**
 * Loads dist/grimm.js (after dist/grimm_runs.js when withRuns) into a page holding html, with
 * EventSource faked, polling intervals off and fetch answering empty unless fetch is given. Only
 * globals installDom restores (see its extraKeys) belong in globals.
 */
export function loadGrimm(
  html = "<body></body>",
  opts: { withRuns?: boolean; fetch?: unknown; url?: string; globals?: Record<string, unknown> } = {},
): GrimmEnv {
  const dom = installDom({ html, url: opts.url });
  const g = globalThis as Record<string, unknown>;
  FakeEventSource.sources = [];
  g.EventSource = FakeEventSource;
  g.setInterval = () => 0;
  g.clearInterval = () => {};
  g.fetch = opts.fetch ?? (async () => ({ ok: true, status: 200, json: async () => ({ rows: [] }), text: async () => "{}" }));
  // Further stubs (setTimeout, sessionStorage...); installDom's cleanup restores the ones it tracks.
  Object.assign(g, opts.globals);
  if (opts.withRuns) loadWebScript("dist/grimm_runs.js");
  loadWebScript("dist/grimm.js");
  const win = dom.window as unknown as Window;
  if (!win.grimmLabels) throw new Error("grimm.js did not publish window.grimmLabels");
  return { dom, L: win.grimmLabels, runs: win.grimmRuns };
}

/** Loads dist/grimm_runs.js alone into a page holding html, with window.grimmMd set when given. */
export function loadGrimmRuns(html: string, opts: { grimmMd?: (t: string) => string; fetch?: unknown } = {}): { dom: DomEnv; api: GrimmRunsAPI } {
  const dom = installDom({ html });
  const g = globalThis as Record<string, unknown>;
  g.fetch = opts.fetch ?? (async () => ({ ok: true, status: 200, json: async () => ({}), text: async () => "{}" }));
  const win = dom.window as unknown as Window;
  if (opts.grimmMd) win.grimmMd = opts.grimmMd;
  loadWebScript("dist/grimm_runs.js");
  if (!win.grimmRuns) throw new Error("grimm_runs.js did not publish window.grimmRuns");
  return { dom, api: win.grimmRuns };
}
