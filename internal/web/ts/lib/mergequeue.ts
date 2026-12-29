// The controls of the Merge queue page: stop and start a queue, take a change out or put it back, put one
// first, resolve a stuck release, clear a stopped one, check the release login, and the owner's mode and settings. Each goes
// through /api/queue/.

import {
  checkReleaseLogin,
  putFirstInQueue,
  resolveStuckRelease,
  saveQueueSettings,
  startQueue,
  stopQueue,
  takeOutOfQueue,
} from "../api/mergequeue";

/** The bot names typed in a list field, one comma or space apart. */
export function parseNames(text: string): string[] {
  return text.split(/[\s,]+/).filter((name) => name !== "");
}

export function mountMergeQueue(root: Document, saved: () => void, ask: (question: string) => string | null = (q) => prompt(q)): void {
  const progress = root.querySelector<HTMLElement>("#queue-progress");

  const say = (out: HTMLElement | null, kind: string, text: string): void => {
    if (!out) return;
    out.className = `progress ${kind}`.trim();
    out.textContent = text;
  };

  // A control far down the page answers beside itself, in out, with the server's words as they are.
  async function run(control: HTMLButtonElement, work: () => Promise<unknown>, out: HTMLElement | null = null): Promise<void> {
    control.disabled = true;
    say(out ?? progress, "meta", out ? "Working…" : "Saving…");
    try {
      await work();
      saved();
    } catch (err) {
      const why = err instanceof Error ? err.message : String(err);
      say(out ?? progress, "warn", out ? why : `Not saved: ${why}`);
      control.disabled = false;
    }
  }

  const on = (scope: Element, act: string, work: () => Promise<unknown> | null, out: HTMLElement | null = null): void => {
    const button = scope.querySelector<HTMLButtonElement>(`[data-act="${act}"]`);
    button?.addEventListener("click", () => {
      const doing = work();
      if (doing) void run(button, () => doing, out);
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
  for (const box of root.querySelectorAll<HTMLElement>("[data-resolve]")) {
    on(box, "resolve", () => resolveStuckRelease(box.dataset.resolve ?? ""), box.querySelector<HTMLElement>("[data-result]"));
  }
  for (const box of root.querySelectorAll<HTMLElement>("[data-clear]")) {
    const form = box.querySelector<HTMLFormElement>("form");
    const button = form?.querySelector<HTMLButtonElement>("button[type=submit]");
    const out = box.querySelector<HTMLElement>("[data-result]");
    if (!form || !button) continue;
    form.addEventListener("submit", (event) => {
      event.preventDefault();
      if (button.disabled) return;
      const resolution = form.querySelector<HTMLInputElement>('[name="why"]')?.value.trim() ?? "";
      if (resolution === "") {
        say(out, "warn", "Write why it can be cleared.");
        return;
      }
      const { repo = "", clear: resolveLease = "", tip: observedTip = "" } = box.dataset;
      void run(button, () => saveQueueSettings({ repo, resolveLease, observedTip, sendersDrained: true, resolution }), out);
    });
  }
  for (const card of root.querySelectorAll<HTMLElement>("[data-queue-mode]")) {
    const repo = card.dataset.queueMode ?? "";
    const out = card.querySelector<HTMLElement>("[data-result]");
    on(card, "mode-off", () => saveQueueSettings({ repo, mode: "off" }), out);
    on(card, "mode-shadow", () => saveQueueSettings({ repo, mode: "shadow" }), out);
    // The server keeps the whole answer, and the page shows it as it is drawn again.
    const check = async (): Promise<void> => {
      const found = await checkReleaseLogin(repo);
      say(out, found.ok ? "" : "warn", found.ok ? "The release login has what it needs." : (found.reason ?? "The release login does not work."));
    };
    on(card, "check-login", check, out);

    const panel = card.querySelector<HTMLElement>("[data-land-panel]");
    const land = card.querySelector<HTMLButtonElement>('[data-act="mode-land"]');
    const form = panel?.querySelector<HTMLFormElement>("form");
    const password = form?.querySelector<HTMLInputElement>('[name="password"]');
    const confirm = form?.querySelector<HTMLButtonElement>("button[type=submit]");
    land?.addEventListener("click", () => {
      if (!panel) return;
      panel.hidden = !panel.hidden;
      land.setAttribute("aria-expanded", String(!panel.hidden));
      if (password && panel.hidden) password.value = "";
      else password?.focus();
    });
    if (!form || !password || !confirm) continue;
    form.addEventListener("submit", (event) => {
      event.preventDefault();
      if (confirm.disabled) return;
      const typed = password.value;
      password.value = "";
      if (typed === "") {
        say(out, "warn", "Type your password.");
        return;
      }
      const landBinding = form.dataset.binding ?? "";
      if (landBinding === "") {
        say(out, "warn", "The release setup is not ready. Reload the page.");
        return;
      }
      void run(confirm, () => saveQueueSettings({ repo, mode: "land", password: typed, landBinding }), out);
    });
  }
  for (const card of root.querySelectorAll<HTMLElement>("[data-queue-hosts]")) {
    const form = card.querySelector<HTMLFormElement>("form");
    const button = form?.querySelector<HTMLButtonElement>("button[type=submit]");
    const out = card.querySelector<HTMLElement>("[data-result]");
    if (!form || !button) continue;
    form.addEventListener("submit", (event) => {
      event.preventDefault();
      const inputs = Array.from(form.querySelectorAll<HTMLInputElement>("input"));
      if (inputs.every((input) => input.value === input.defaultValue)) {
        say(out, "", "Nothing changed.");
        return;
      }
      const hosts = new Map<string, string[]>();
      for (const row of form.querySelectorAll<HTMLElement>("[data-hosts]")) {
        const release = row.querySelector<HTMLInputElement>('[name="release"]')?.value.trim() ?? "";
        const runs = parseNames(row.querySelector<HTMLInputElement>('[name="runs"]')?.value ?? "");
        if (runs.length === 0) continue;
        if (release === "") {
          say(out, "warn", `Name the release host that may test runs from ${runs.join(", ")}.`);
          return;
        }
        hosts.set(release, [...(hosts.get(release) ?? []), ...runs]);
      }
      // The whole list, and no mode: land stays land.
      void run(button, () => saveQueueSettings({ repo: card.dataset.queueHosts ?? "", unwalledHostAllowlist: Object.fromEntries(hosts) }), out);
    });
  }
  for (const card of root.querySelectorAll<HTMLElement>("[data-queue-settings]")) {
    const form = card.querySelector<HTMLFormElement>("form");
    const button = form?.querySelector<HTMLButtonElement>("button[type=submit]");
    if (!form || !button) continue;
    form.addEventListener("submit", (event) => {
      event.preventDefault();
      const edits = (role: string): string[] | undefined => {
        const input = form.querySelector<HTMLInputElement>(`[name="${role}"]`);
        return input && input.value !== input.defaultValue ? parseNames(input.value) : undefined;
      };
      const stop = edits("stop");
      const reorder = edits("reorder");
      if (!stop && !reorder) {
        say(progress, "", "Nothing changed.");
        return;
      }
      const names = new Set([...(stop ?? []), ...(reorder ?? [])]);
      const options = Array.from(root.querySelectorAll<HTMLOptionElement>("#queue-bots option"));
      const ids = Object.fromEntries(options.filter((option) => names.has(option.value)).map((option) => [option.value, option.dataset.id ?? ""]));
      // No mode: saving the names never changes what the queue does.
      void run(button, () =>
        saveQueueSettings({
          repo: card.dataset.queueSettings ?? "",
          ...(stop ? { stopBotSlugs: stop } : {}),
          ...(reorder ? { reorderBotSlugs: reorder } : {}),
          botIds: ids,
        }),
      );
    });
  }
}
