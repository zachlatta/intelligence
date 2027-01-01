// "Work allowed on devboxes" in the Devboxes section of /hosts: which workflow and repository the
// system may put on a burst devbox (settings, scope devbox_work). The server renders the list; a change goes
// through /api/devbox/allowed-work and reloads the page.

import { allowDevboxWork, disallowDevboxWork } from "../api/devboxes";

export function mountDevboxWork(section: HTMLElement): void {
  const panel = section.querySelector<HTMLElement>("#devbox-work");
  if (!panel) return;
  const error = panel.querySelector<HTMLElement>("[data-devbox-work-error]");
  const change = async (button: HTMLButtonElement | null, save: () => Promise<void>): Promise<void> => {
    if (button?.disabled) return;
    if (button) button.disabled = true;
    if (error) error.hidden = true;
    try {
      await save();
      location.reload();
    } catch (e) {
      if (error) {
        error.textContent = e instanceof Error ? e.message : String(e);
        error.hidden = false;
      }
      if (button) button.disabled = false;
    }
  };
  panel.addEventListener("click", (e) => {
    const target = e.target as Element | null;
    const button = target?.closest<HTMLButtonElement>("button[data-devbox-disallow]");
    if (!button) return;
    void change(button, () => disallowDevboxWork(button.dataset.devboxDisallow ?? "", button.dataset.repository ?? ""));
  });
  const form = panel.querySelector<HTMLFormElement>("form[data-devbox-allow]");
  form?.addEventListener("submit", (e) => {
    e.preventDefault();
    const workflowId = form.querySelector<HTMLSelectElement>("[name=workflow]")?.value ?? "";
    const repository = (form.querySelector<HTMLInputElement>("[name=repository]")?.value ?? "").trim();
    void change(form.querySelector<HTMLButtonElement>("button[type=submit]"), () => allowDevboxWork({ workflowId, repository }));
  });
}
