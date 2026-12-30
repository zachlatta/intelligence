// The controls of the Merging page: the one switch, and what the owner does with a branch.

import { removeMerge, retryMerge, switchMerging } from "../api/merges";

export function mountMerges(root: Document, saved: () => void, ask: (question: string) => string | null = (q) => prompt(q)): void {
  const progress = root.querySelector<HTMLElement>("#merge-progress");
  const say = (kind: string, text: string): void => {
    if (!progress) return;
    progress.className = `progress ${kind}`;
    progress.textContent = text;
  };

  const on = (scope: Element, act: string, work: () => Promise<unknown> | null): void => {
    const button = scope.querySelector<HTMLButtonElement>(`[data-act="${act}"]`);
    button?.addEventListener("click", () => {
      const doing = work();
      if (!doing) return;
      button.disabled = true;
      say("meta", "Saving…");
      doing.then(saved, (err: unknown) => {
        say("warn", `Not saved: ${err instanceof Error ? err.message : String(err)}`);
        button.disabled = false;
      });
    });
  };

  const box = root.querySelector("[data-merge-switch]");
  if (box) {
    on(box, "off", () => {
      const why = ask("Why stop all merging? Finished work waits until you switch it on again.");
      return why === null ? null : switchMerging({ on: false, why });
    });
    on(box, "on", () => switchMerging({ on: true }));
  }
  for (const item of root.querySelectorAll<HTMLElement>("[data-merge]")) {
    const id = item.dataset.merge ?? "";
    on(item, "retry", () => retryMerge(id));
    on(item, "remove", () => {
      const why = ask("Why should this not be merged?");
      return why === null ? null : removeMerge(id, { why });
    });
  }
}
