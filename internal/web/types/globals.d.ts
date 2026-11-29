// Type-only declarations for the globals the classic scripts in internal/web share through
// `window`. Nothing here is emitted or served: tsc reads it when `make typecheck` checks the
// JavaScript. Types stay loose (`any`) until the files that set them move to TypeScript.

interface Window {
  /** Set by dictation.js; used by grimm.js and the page templates. */
  dictation?: (options: any) => any;
  /** Set by grimm.js: renders Markdown to HTML; grimm_runs.js reuses it. */
  grimmMd?: (src: string, names?: any) => string;
  /** Set by grimm.js: label and rendering helpers shared with grimm_runs.js. */
  grimmLabels?: Record<string, any>;
  /** Set by grimm_runs.js: run cards and message actions that grimm.js calls. */
  grimmRuns?: Record<string, any>;
  /** Set by model-groups.js. */
  modelGroups?: { groups: () => any; open: (...args: any[]) => any };
  /** Safari before 14.1 names AudioContext this way; dictation.js falls back to it. */
  webkitAudioContext?: typeof AudioContext;
}
