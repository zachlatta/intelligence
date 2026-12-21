// The bot roster sidebar (search/filter) and the zero-friction New bot modal (/bots).
// Starter pills pick a preset, emoji and starter instructions; slug auto-generates from name
// until edited; Create bot sends POST /api/bots and opens the new bot's chat.

import { fetchJSON } from "../api/client";
import type { Bot, BotSpec } from "../api/types.gen";
import { botFormValues } from "./inspector";
import { botSpec, inboxTime, matchesRosterFilter, slugify } from "./logic";

type Say = (text: string, warn?: boolean) => void;

/** localizeInboxTimes says each roster time again in the reader's own days ("Yesterday", "Saturday"). */
export function localizeInboxTimes(root: ParentNode, now: Date = new Date()): void {
  for (const el of root.querySelectorAll<HTMLTimeElement>("time[data-inbox-time]")) {
    const at = new Date(el.dateTime || el.getAttribute("datetime") || "");
    if (!isNaN(at)) el.textContent = inboxTime(at, now);
  }
}

/**
 * mountRosterSearch wires the sidebar's live bot search input on both /bots and /bots/{slug}. While
 * a search is typed, the primary bot's hero steps aside (root gets data-searching) so its row can
 * match like any other.
 */
export function mountRosterSearch(root: HTMLElement): void {
  localizeInboxTimes(root);
  const input = root.querySelector<HTMLInputElement>("[data-roster-search]");
  if (!input) return;
  const hero = root.querySelector<HTMLElement>("[data-bot-hero]");
  const filter = (): void => {
    const q = input.value;
    const searching = q.trim() !== "";
    root.toggleAttribute("data-searching", searching);
    if (hero) hero.hidden = searching;
    for (const row of root.querySelectorAll<HTMLElement>(".bot-row[data-bot-search]")) {
      row.hidden = !matchesRosterFilter(row.dataset.botSearch ?? "", q);
    }
  };
  input.addEventListener("input", filter);
}

export function mountRoster(root: HTMLElement, say: Say, go: (url: string) => void = (u) => (location.href = u)): void {
  mountRosterSearch(root);

  const modal = root.querySelector<HTMLElement>("#bot-new-modal");
  const form = root.querySelector<HTMLFormElement>("form[data-bot-form=create]");
  if (!form) return;
  const host = modal ?? form;
  const toggles = root.querySelectorAll<HTMLButtonElement>("[data-bots-new]");
  const setOpen = (open: boolean): void => {
    host.hidden = !open;
    toggles.forEach((t) => t.setAttribute("aria-expanded", String(open)));
    if (open) form.querySelector<HTMLInputElement>("input[name=name]")?.focus();
  };
  toggles.forEach((t) => t.addEventListener("click", () => setOpen(host.hidden === true)));
  modal?.addEventListener("click", (e) => {
    if (e.target === modal) setOpen(false);
  });
  document.addEventListener("keydown", (e) => {
    if (e.key === "Escape" && !host.hidden) setOpen(false);
  });

  const field = <T extends HTMLElement>(name: string): T | null => form.querySelector<T>(`[name=${name}]`);
  const name = field<HTMLInputElement>("name");
  const slug = field<HTMLInputElement>("slug");
  const emoji = field<HTMLInputElement>("emoji");
  const role = field<HTMLTextAreaElement>("role");
  const preset = field<HTMLSelectElement>("preset");
  const pills = [...form.querySelectorAll<HTMLButtonElement>("[data-starter]")];
  let slugEdited = false;
  slug?.addEventListener("input", () => (slugEdited = slug.value !== ""));
  name?.addEventListener("input", () => {
    if (slug && !slugEdited) slug.value = slugify(name.value);
  });
  let lastRole = "";
  const syncPills = (): void => {
    const cur = preset?.value ?? "";
    for (const p of pills) p.setAttribute("aria-pressed", String(p.dataset.starter === cur));
  };
  const applyPreset = (): void => {
    const opt = preset?.selectedOptions[0];
    if (!opt) return;
    if (emoji) emoji.value = opt.dataset.emoji ?? "";
    // keep what the owner wrote; replace only a role a preset filled in
    if (role && (role.value === "" || role.value === lastRole)) role.value = opt.dataset.role ?? "";
    lastRole = opt.dataset.role ?? "";
    if (name && !name.value) name.placeholder = opt.textContent ?? "";
    syncPills();
  };
  preset?.addEventListener("change", applyPreset);
  for (const p of pills) {
    p.addEventListener("click", () => {
      if (preset && p.dataset.starter) {
        preset.value = p.dataset.starter;
        applyPreset();
      }
    });
  }
  applyPreset();

  form.addEventListener("submit", async (e) => {
    e.preventDefault();
    const submit = form.querySelector<HTMLButtonElement>("button[type=submit]");
    if (submit) submit.disabled = true;
    say("Creating bot…");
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
