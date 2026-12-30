// Type-only declarations for the globals the classic scripts in internal/web share through
// `window`. Nothing here is emitted or served: tsc reads it when `make typecheck` checks the
// JavaScript. Types stay loose (`any`) until the files that set them move to TypeScript.

interface Window {
  /** Set by dictation.js; used by the page templates. */
  dictation?: (options: any) => any;
  /** Injected by the Android WebView (WebViewConfigurator.kt) for tactile cues on the same origin. */
  IntelligenceHaptics?: { postMessage: (cue: string) => void };
  /** Injected by the Android WebView: keeps the sign-in page of the origin it is sent in the app, and says it back. */
  IntelligenceSignIn?: { postMessage: (origin: string) => void; onmessage: ((e: MessageEvent) => void) | null };
  /** Set by model-groups.js. */
  modelGroups?: { groups: () => any; open: (...args: any[]) => any };
  /** Safari before 14.1 names AudioContext this way; dictation.js falls back to it. */
  webkitAudioContext?: typeof AudioContext;
}

declare module "*.txt" {
  const text: string;
  export default text;
}

/** A read of the review card, imported as text (ts/mcp_app.ts). */
declare module "*.sql" {
  const text: string;
  export default text;
}

/** Set by localtime.ts: formats instants in the reader's zone and localizes added content. */
declare var localTime:
  | {
      format: (name: string, d: Date) => string;
      scan: (root: Node | null | undefined) => void;
    }
  | undefined;

/** Set by attachments.ts: shared file and image picker for workflow tasks, replies, and prompts. */
declare var imageAttachments:
  | ((
      text: HTMLElement,
      zone?: HTMLElement,
      options?: { panel?: HTMLElement; action?: HTMLElement | null; compact?: boolean },
    ) => {
      hasImages: () => boolean;
      hasFiles: () => boolean;
      setDisabled: (value: boolean) => void;
      clear: () => void;
      prompt: (value: string) => Promise<string>;
    })
  | undefined;

/**
 * isNaN converts its argument to a number, and a Date converts to its time value, so the scripts
 * test a parsed Date with isNaN(d). The standard library types the argument as number only.
 */
declare function isNaN(date: Date): boolean;

/** What an AudioWorklet's own global scope has (dictation_tap.js). */
declare class AudioWorkletProcessor {
  readonly port: MessagePort;
}
declare function registerProcessor(name: string, processor: new () => AudioWorkletProcessor): void;
