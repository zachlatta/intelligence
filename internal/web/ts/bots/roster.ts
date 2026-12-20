// The roster page (/bots): the New bot drawer. Its preset fills in a template, emoji and role; the
// slug follows the name until edited; Make bot sends POST /api/bots and opens the new bot's chat.

import { fetchJSON } from "../api/client";
import type { Bot, BotSpec } from "../api/types.gen";
import { botFormValues } from "./inspector";
import { botSpec, slugify } from "./logic";

type Say = (text: string, warn?: boolean) => void;

export function mountRoster(root: HTMLElement, say: Say, go: (url: string) => void = (u) => (location.href = u)): void {
  const form = root.querySelector<HTMLFormElement>("form[data-bot-form=create]");
  if (!form) return;
  const toggles = root.querySelectorAll<HTMLButtonElement>("[data-bots-new]");
  const setOpen = (open: boolean): void => {
    form.hidden = !open;
    toggles.forEach((t) => t.setAttribute("aria-expanded", String(open)));
    if (open) form.querySelector<HTMLInputElement>("input[name=name]")?.focus();
  };
  toggles.forEach((t) => t.addEventListener("click", () => setOpen(form.hidden === true)));

  const field = <T extends HTMLElement>(name: string): T | null => form.querySelector<T>(`[name=${name}]`);
  const name = field<HTMLInputElement>("name");
  const slug = field<HTMLInputElement>("slug");
  const emoji = field<HTMLInputElement>("emoji");
  const role = field<HTMLTextAreaElement>("role");
  const preset = field<HTMLSelectElement>("preset");
  let slugEdited = false;
  slug?.addEventListener("input", () => (slugEdited = slug.value !== ""));
  name?.addEventListener("input", () => {
    if (slug && !slugEdited) slug.value = slugify(name.value);
  });
  let lastRole = "";
  const applyPreset = (): void => {
    const opt = preset?.selectedOptions[0];
    if (!opt) return;
    if (emoji) emoji.value = opt.dataset.emoji ?? "";
    // keep what the owner wrote; replace only a role a preset filled in
    if (role && (role.value === "" || role.value === lastRole)) role.value = opt.dataset.role ?? "";
    lastRole = opt.dataset.role ?? "";
    if (name && !name.value) name.placeholder = opt.textContent ?? "";
  };
  preset?.addEventListener("change", applyPreset);
  applyPreset();

  form.addEventListener("submit", async (e) => {
    e.preventDefault();
    const submit = form.querySelector<HTMLButtonElement>("button[type=submit]");
    if (submit) submit.disabled = true;
    say("Making it…");
    try {
      const b = await fetchJSON<Bot, BotSpec>("POST", "/api/bots", botSpec(botFormValues(form), Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC"),
        { redirectOnUnauthorized: true });
      go("/bots/" + encodeURIComponent(b.slug));
    } catch (err) {
      say(err instanceof Error ? err.message : String(err), true);
      if (submit) submit.disabled = false;
    }
  });
}
