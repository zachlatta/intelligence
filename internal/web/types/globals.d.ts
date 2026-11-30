// Type-only declarations for the globals the classic scripts in internal/web share through
// `window`. Nothing here is emitted or served: tsc reads it when `make typecheck` checks the
// JavaScript. Types stay loose (`any`) until the files that set them move to TypeScript.

interface Window {
  /** Set by dictation.js; used by grimm.js and the page templates. */
  dictation?: (options: any) => any;
  /** Set by grimm.ts: renders Markdown to HTML; grimm_runs.ts reuses it. */
  grimmMd?: (src: string, names?: string[], worktreeOverride?: string) => string;
  /** Set by grimm.ts: label and rendering helpers shared with tests and the console. */
  grimmLabels?: Record<string, any>;
  /** Set by grimm_runs.ts: run cards and message actions that grimm.ts calls. */
  grimmRuns?: import("../ts/grimm/types").GrimmRunsAPI;
  /** Set by workflow_dag.ts: the interactive workflow map /workflows and Grimm mount. */
  workflowDag?: import("../ts/workflow_dag").WorkflowDagAPI;
  /** Set by model-groups.js. */
  modelGroups?: { groups: () => any; open: (...args: any[]) => any };
  /** Safari before 14.1 names AudioContext this way; dictation.js falls back to it. */
  webkitAudioContext?: typeof AudioContext;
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
      options?: { panel?: HTMLElement; action?: HTMLElement | null },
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
