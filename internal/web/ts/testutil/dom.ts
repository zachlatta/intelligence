import { execFileSync } from "node:child_process";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { Window } from "happy-dom";

// Global keys mirrored from a happy-dom Window onto globalThis while a DOM test runs.
const DOM_GLOBAL_KEYS = [
  "window",
  "document",
  "navigator",
  "location",
  "HTMLElement",
  "HTMLInputElement",
  "HTMLTextAreaElement",
  "HTMLButtonElement",
  "HTMLFormElement",
  "HTMLSelectElement",
  "HTMLAnchorElement",
  "HTMLImageElement",
  "HTMLSpanElement",
  "HTMLDivElement",
  "HTMLDialogElement",
  "HTMLDetailsElement",
  "Element",
  "Node",
  "Event",
  "CustomEvent",
  "MessageEvent",
  "KeyboardEvent",
  "MouseEvent",
  "MutationObserver",
  "DOMParser",
  "getComputedStyle",
  "matchMedia",
  "CSS",
  "localStorage",
  "sessionStorage",
  "requestAnimationFrame",
  "addEventListener",
  "removeEventListener",
] as const;

// Window methods that need the Window as `this` when scripts call them as bare globals.
const BOUND_METHODS = new Set<string>(["addEventListener", "removeEventListener", "matchMedia", "getComputedStyle", "requestAnimationFrame"]);

export interface DomEnv {
  window: Window;
  document: Window["document"];
  cleanup: () => Promise<void>;
}

/**
 * Installs a fresh happy-dom Window on globalThis for the duration of a test and returns a
 * cleanup function that closes the window and restores prior global descriptors.
 */
export function installDom(options?: { url?: string; html?: string }): DomEnv {
  // Navigation stays off: a script setting location.href must not make happy-dom fetch a page.
  const win = new Window({
    url: options?.url ?? "https://intelligence.test/",
    settings: { navigation: { disableMainFrameNavigation: true } },
  });
  if (options?.html !== undefined) {
    win.document.documentElement.innerHTML = options.html;
  }

  const saved = new Map<string, PropertyDescriptor | undefined>();
  const g = globalThis as Record<string, unknown>;
  const w = win as unknown as Record<string, unknown>;

  for (const key of DOM_GLOBAL_KEYS) {
    saved.set(key, Object.getOwnPropertyDescriptor(g, key));
    const raw = key === "window" ? win : w[key];
    const val = BOUND_METHODS.has(key) && typeof raw === "function"
      ? (raw as (...args: unknown[]) => unknown).bind(win)
      : raw;
    Object.defineProperty(g, key, {
      configurable: true,
      writable: true,
      value: val,
    });
  }

  // Globals tests may override (and the window.* namespaces scripts publish), restored on cleanup;
  // URL.createObjectURL, URL.revokeObjectURL and Date.now are restored below.
  const extraKeys = [
    "fetch", "performance", "FileReader", "WebSocket", "AudioContext", "EventSource",
    "setInterval", "clearInterval", "setTimeout", "clearTimeout", "ResizeObserver", "IntersectionObserver",
    "imageAttachments", "dictation", "modelGroups", "api", "err",
  ] as const;
  for (const key of extraKeys) {
    saved.set(key, Object.getOwnPropertyDescriptor(g, key));
  }

  const origCreateObjectURL = URL.createObjectURL;
  const origRevokeObjectURL = URL.revokeObjectURL;
  const origDateNow = Date.now;

  return {
    window: win,
    document: win.document,
    async cleanup() {
      URL.createObjectURL = origCreateObjectURL;
      URL.revokeObjectURL = origRevokeObjectURL;
      Date.now = origDateNow;
      for (const key of extraKeys) {
        const desc = saved.get(key);
        if (desc) Object.defineProperty(g, key, desc);
        else delete g[key];
      }
      await win.happyDOM.close();
      for (const key of DOM_GLOBAL_KEYS) {
        const desc = saved.get(key);
        if (desc) Object.defineProperty(g, key, desc);
        else delete g[key];
      }
    },
  };
}

const transpiledCache = new Map<string, string>();

/**
 * Bundles and executes a TypeScript script under internal/web/ts/ fresh against the current
 * happy-dom globals. Avoids ESM module caching so top-level side effects run cleanly per test,
 * while resolving local ES module imports (e.g. ./api/*).
 */
export function loadTSModule(tsFilename: string): void {
  let js = transpiledCache.get(tsFilename);
  if (js === undefined) {
    const filePath = fileURLToPath(new URL(`../${tsFilename}`, import.meta.url));
    js = execFileSync(process.execPath, ["build", filePath, "--target=browser", "--format=iife"], {
      encoding: "utf8",
    });
    transpiledCache.set(tsFilename, js);
  }
  (new Function(js) as () => void)();
}

/**
 * Loads and executes a classic JS script under internal/web/ (e.g. "dictation.js") fresh against
 * the current happy-dom globals.
 */
export function loadWebScript(jsFilename: string): void {
  const filePath = fileURLToPath(new URL(`../../${jsFilename}`, import.meta.url));
  const src = readFileSync(filePath, "utf8");
  (new Function(src) as () => void)();
}

/** Flushes queued microtasks and macrotasks so async DOM handlers settle. */
export function tick(ms = 10): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

/**
 * Returns the inline script in an internal/web/ template (e.g. "workflows.html") that starts at
 * start and runs up to, not including, end; throws if either marker is missing.
 */
export function templateScript(templateFile: string, start: string, end: string): string {
  const filePath = fileURLToPath(new URL(`../../${templateFile}`, import.meta.url));
  const src = readFileSync(filePath, "utf8");
  const i = src.indexOf(start);
  if (i < 0) throw new Error(`${templateFile}: no ${JSON.stringify(start)}`);
  const j = src.indexOf(end, i + start.length);
  if (j < 0) throw new Error(`${templateFile}: no ${JSON.stringify(end)} after ${JSON.stringify(start)}`);
  return src.slice(i, j);
}

/**
 * Runs a classic script against the current happy-dom globals, with scope's entries shadowing
 * globals of the same name (stubs such as api, fetch or setTimeout), and returns the script's own
 * top-level bindings named in exports.
 */
export function runScript(src: string, scope: Record<string, unknown> = {}, exports: string[] = []): Record<string, unknown> {
  const names = Object.keys(scope);
  const fn = new Function(...names, `${src}\n;return { ${exports.join(", ")} };`) as (...args: unknown[]) => Record<string, unknown>;
  return fn(...names.map((n) => scope[n]));
}
