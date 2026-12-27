// The controls of the Merge queue page: stop and start a queue, take a change out or put it back, put one
// first, and the owner's settings. Each goes through /api/queue/.

import { putFirstInQueue, saveQueueSettings, startQueue, stopQueue, takeOutOfQueue } from "../api/mergequeue";

/** The bot names typed in a list field, one comma or space apart. */
export function parseNames(text: string): string[] {
  return text.split(/[\s,]+/).filter((name) => name !== "");
}

export function mountMergeQueue(root: Document, saved: () => void, ask: (question: string) => string | null = (q) => prompt(q)): void {
  const progress = root.querySelector<HTMLElement>("#queue-progress");

  async function run(control: HTMLButtonElement, work: () => Promise<unknown>): Promise<void> {
    control.disabled = true;
    if (progress) {
      progress.className = "progress meta";
      progress.textContent = "Saving…";
    }
    try {
      await work();
      saved();
    } catch (err) {
      if (progress) {
        progress.className = "progress warn";
        progress.textContent = `Not saved: ${err instanceof Error ? err.message : String(err)}`;
      }
      control.disabled = false;
    }
  }

  const on = (scope: Element, act: string, work: () => Promise<unknown> | null): void => {
    const button = scope.querySelector<HTMLButtonElement>(`[data-act="${act}"]`);
    button?.addEventListener("click", () => {
      const doing = work();
      if (doing) void run(button, () => doing);
    });
  };

  for (const card of root.querySelectorAll<HTMLElement>("[data-queue]")) {
    const repo = card.dataset.queue ?? "";
    on(card, "stop", () => {
      const why = ask("Why stop the queue?");
      return why === null ? null : stopQueue({ repo, why });
    });
    on(card, "start", () => startQueue({ repo }));
  }
  for (const item of root.querySelectorAll<HTMLElement>("[data-change]")) {
    const id = item.dataset.change ?? "";
    on(item, "remove", () => {
      const why = ask("Why take this change out? Its run and its sign-off stay as they are.");
      return why === null ? null : takeOutOfQueue(id, { why });
    });
    on(item, "undo", () => takeOutOfQueue(id, { undo: true }));
    on(item, "first", () => putFirstInQueue(id));
  }
  for (const card of root.querySelectorAll<HTMLElement>("[data-queue-settings]")) {
    const form = card.querySelector<HTMLFormElement>("form");
    const button = form?.querySelector<HTMLButtonElement>("button[type=submit]");
    if (!form || !button) continue;
    form.addEventListener("submit", (event) => {
      event.preventDefault();
      const value = (name: string): string => form.querySelector<HTMLInputElement | HTMLSelectElement>(`[name="${name}"]`)?.value ?? "";
      const edits = (role: string): string[] | undefined => {
        const input = form.querySelector<HTMLInputElement>(`[name="${role}"]`);
        return input && input.value !== input.defaultValue ? parseNames(input.value) : undefined;
      };
      const stop = edits("stop");
      const reorder = edits("reorder");
      const names = new Set([...(stop ?? []), ...(reorder ?? [])]);
      const options = Array.from(root.querySelectorAll<HTMLOptionElement>("#queue-bots option"));
      const ids = Object.fromEntries(options.filter((option) => names.has(option.value)).map((option) => [option.value, option.dataset.id ?? ""]));
      void run(button, () =>
        saveQueueSettings({
          repo: card.dataset.queueSettings ?? "",
          mode: value("mode"),
          ...(stop ? { stopBotSlugs: stop } : {}),
          ...(reorder ? { reorderBotSlugs: reorder } : {}),
          ...(stop || reorder ? { botIds: ids } : {}),
        }),
      );
    });
  }
}
