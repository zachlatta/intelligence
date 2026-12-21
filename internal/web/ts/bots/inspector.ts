// The bot page's inspector: its tabs (pages, memory, skills, routines, soul & settings), the file
// editor (reads through /api/sql, writes through PUT/DELETE /api/bots/{id}/files with the SHA-256
// it read, so it never overwrites the bot's own change), full-text search, routines and settings.
// Reads are SQL; every change is an /api/bots call.

import { fetchJSON, querySQLRows } from "../api/client";
import type { Bot, BotFileRequest, BotPatch, BotRoutine, BotRoutineSpec, BotRunResponse } from "../api/types.gen";
import { mountGateTests } from "./gatetest";
import {
  botPatch,
  fileQuery,
  highlightSegments,
  localInputValue,
  newFileContent,
  newFilePath,
  revisionsQuery,
  routineSpec,
  searchQuery,
  type BotFormValues,
  type RoutineFormValues,
} from "./logic";

type Say = (text: string, warn?: boolean) => void;

const browserTz = (): string => Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC";
const message = (err: unknown): string => (err instanceof Error ? err.message : String(err));

function value(form: HTMLFormElement, name: string): string {
  const el = form.elements.namedItem(name);
  if (el instanceof HTMLInputElement || el instanceof HTMLTextAreaElement || el instanceof HTMLSelectElement) return el.value;
  return "";
}

function checked(form: HTMLFormElement, name: string): boolean {
  const el = form.elements.namedItem(name);
  return el instanceof HTMLInputElement && el.checked;
}

/** botFormValues reads a bot form (New bot, or settings). */
export function botFormValues(form: HTMLFormElement): BotFormValues {
  const preset = form.querySelector<HTMLSelectElement>("select[name=preset]");
  const opt = preset?.selectedOptions[0];
  return {
    name: value(form, "name"),
    emoji: value(form, "emoji"),
    slug: value(form, "slug"),
    role: value(form, "role"),
    template: opt?.dataset.template ?? "",
    primary: checked(form, "primary"),
    modelGroup: value(form, "modelGroup"),
    bgModelGroup: value(form, "bgModelGroup"),
    model: value(form, "model"),
    thinking: value(form, "thinking"),
    bgModel: value(form, "bgModel"),
    bgThinking: value(form, "bgThinking"),
    runtime: value(form, "runtime"),
    host: value(form, "host"),
    pdwCapabilities: [...form.querySelectorAll<HTMLInputElement>("input[name=pdwCapabilities]:checked")].map((c) => c.value),
    notifyPolicy: value(form, "notifyPolicy"),
    quietStart: value(form, "quietStart"),
    quietEnd: value(form, "quietEnd"),
    quietTz: value(form, "quietTz"),
    repo: value(form, "repo"),
    repoUrl: value(form, "repoUrl"),
  };
}

function routineFormValues(form: HTMLFormElement): RoutineFormValues {
  return {
    name: value(form, "name"),
    instructions: value(form, "instructions"),
    cadence: form.querySelector<HTMLInputElement>("[name=cadence]:checked")?.value ?? "cron",
    cron: value(form, "cron"),
    tz: value(form, "tz"),
    every: value(form, "every"),
    at: value(form, "at"),
    gateCommand: value(form, "gateCommand"),
    overlapPolicy: value(form, "overlapPolicy"),
    modelClass: value(form, "modelClass"),
    maxConsecutiveFailures: value(form, "maxConsecutiveFailures"),
    isolatedSession: checked(form, "isolatedSession"),
  };
}

/** selectTab shows one inspector panel, and remembers it in the address (#memory). */
export function selectTab(root: HTMLElement, tab: string): void {
  const tabs = [...root.querySelectorAll<HTMLButtonElement>("[data-tab]")];
  if (!tabs.some((t) => t.dataset.tab === tab)) return;
  for (const t of tabs) t.setAttribute("aria-selected", String(t.dataset.tab === tab));
  for (const p of root.querySelectorAll<HTMLElement>("[data-panel]")) p.hidden = p.dataset.panel !== tab;
}

interface OpenFile {
  path: string;
  sha256: string; // "new" for a file not written yet
}

/** mountInspector wires the slide-over workspace drawer and its tabs on the bot page root. */
export function mountInspector(root: HTMLElement, botId: string, say: Say, reload: () => void = () => location.reload()): void {
  const base = `/api/bots/${encodeURIComponent(botId)}`;

  // Slide-over Workspace / Info drawer.
  const drawer = root.querySelector<HTMLElement>("#bot-workspace-drawer");
  const toggles = root.querySelectorAll<HTMLButtonElement>("[data-workspace-toggle]");
  const setDrawerOpen = (open: boolean): void => {
    if (!drawer) return;
    drawer.hidden = !open;
    toggles.forEach((b) => b.setAttribute("aria-expanded", String(open)));
  };
  toggles.forEach((b) => b.addEventListener("click", () => setDrawerOpen(drawer?.hidden === true)));
  // a header shortcut (the settings icon) opens the drawer at its tab
  root.querySelectorAll<HTMLButtonElement>("[data-workspace-tab]").forEach((b) =>
    b.addEventListener("click", () => {
      selectTab(root, b.dataset.workspaceTab ?? "");
      setDrawerOpen(true);
    }),
  );
  drawer?.querySelector("[data-workspace-close]")?.addEventListener("click", () => setDrawerOpen(false));
  drawer?.addEventListener("click", (e) => {
    if (e.target === drawer) setDrawerOpen(false);
  });
  document.addEventListener("keydown", (e) => {
    if (e.key === "Escape" && drawer && !drawer.hidden) setDrawerOpen(false);
  });

  root.querySelectorAll<HTMLButtonElement>("[data-tab]").forEach((t) =>
    t.addEventListener("click", () => {
      selectTab(root, t.dataset.tab ?? "");
      history.replaceState(null, "", "#" + (t.dataset.tab ?? ""));
    }),
  );
  const hash = location.hash.replace(/^#/, "");
  if (hash && root.querySelector(`[data-tab="${CSS.escape(hash)}"]`)) {
    selectTab(root, hash);
    setDrawerOpen(true);
  }

  // Pages: show one rendered page at a time.
  root.querySelectorAll<HTMLButtonElement>("[data-show-page]").forEach((b) =>
    b.addEventListener("click", () => {
      for (const a of root.querySelectorAll<HTMLElement>("[data-page-name]")) a.hidden = a.dataset.pageName !== b.dataset.showPage;
    }),
  );

  // The file editor.
  const editor = root.querySelector<HTMLElement>("#bot-editor");
  const text = editor?.querySelector<HTMLTextAreaElement>("[data-editor-text]") ?? null;
  const pathEl = editor?.querySelector<HTMLElement>("[data-editor-path]") ?? null;
  const metaEl = editor?.querySelector<HTMLElement>("[data-editor-meta]") ?? null;
  const revs = editor?.querySelector<HTMLElement>("[data-editor-revisions]") ?? null;
  let open: OpenFile | null = null;

  const show = (f: OpenFile, content: string, meta: string): void => {
    open = f;
    if (pathEl) pathEl.textContent = f.path;
    if (metaEl) metaEl.textContent = meta;
    if (text) text.value = content;
    revs?.replaceChildren();
    if (editor) {
      editor.hidden = false;
      editor.scrollIntoView?.({ block: "nearest" });
    }
  };

  const openFile = async (path: string): Promise<void> => {
    try {
      const rows = await querySQLRows(fileQuery(botId, path), { redirectOnUnauthorized: true });
      const r = rows[0];
      if (!r) {
        say(`${path} is gone.`, true);
        return;
      }
      show({ path, sha256: String(r[2]) }, String(r[1] ?? ""), `revision ${String(r[3])} · by ${String(r[4])}`);
    } catch (err) {
      say(message(err), true);
    }
  };

  root.addEventListener("click", (e) => {
    const b = (e.target as Element | null)?.closest<HTMLElement>("[data-file-path]");
    if (b?.dataset.filePath) void openFile(b.dataset.filePath);
  });

  root.querySelectorAll<HTMLButtonElement>("[data-new-file-go]").forEach((b) =>
    b.addEventListener("click", () => {
      const kind = b.dataset.newFileGo ?? "";
      const input = root.querySelector<HTMLInputElement>(`input[data-new-file="${kind}"]`);
      const path = newFilePath(kind, input?.value ?? "");
      if (!path) {
        say("Give it a name first.", true);
        return;
      }
      show({ path, sha256: "new" }, newFileContent(kind, input?.value ?? ""), "new file");
    }),
  );

  editor?.querySelector("[data-editor-close]")?.addEventListener("click", () => {
    editor.hidden = true;
    open = null;
  });

  editor?.querySelector("[data-editor-save]")?.addEventListener("click", async () => {
    if (!open || !text) return;
    try {
      await fetchJSON<unknown, BotFileRequest>("PUT", `${base}/files`, { path: open.path, content: text.value, expectSha256: open.sha256 },
        { redirectOnUnauthorized: true });
      say(`Saved ${open.path}.`);
      reload();
    } catch (err) {
      say(message(err), true);
    }
  });

  editor?.querySelector("[data-editor-delete]")?.addEventListener("click", async () => {
    if (!open || open.sha256 === "new" || !confirm(`Delete ${open.path}? Its revisions stay.`)) return;
    try {
      await fetchJSON("DELETE", `${base}/files`, { path: open.path }, { redirectOnUnauthorized: true });
      reload();
    } catch (err) {
      say(message(err), true);
    }
  });

  editor?.querySelector("[data-editor-history]")?.addEventListener("click", async () => {
    if (!open || !revs) return;
    try {
      const rows = await querySQLRows(revisionsQuery(botId, open.path), { redirectOnUnauthorized: true });
      revs.replaceChildren(
        ...rows.map((r) => {
          const li = document.createElement("li");
          const b = document.createElement("button");
          b.type = "button";
          b.className = "btn sm";
          b.textContent = `rev ${String(r[0])}`;
          b.addEventListener("click", () => {
            if (text) text.value = String(r[6] ?? "");
          });
          const t = document.createElement("time");
          t.dateTime = String(r[4]);
          t.dataset.format = "short";
          t.textContent = String(r[4]);
          const meta = document.createElement("span");
          meta.className = "meta";
          meta.textContent = ` ${String(r[1])} by ${String(r[2])} (${String(r[3])}) · ${String(r[5])} bytes · `;
          li.append(b, meta, t);
          return li;
        }),
      );
      if (!rows.length) revs.textContent = "No revisions.";
    } catch (err) {
      say(message(err), true);
    }
  });

  // Memory: full-text search of the bot's own files.
  const q = root.querySelector<HTMLInputElement>("#bot-memory-q");
  const hits = root.querySelector<HTMLElement>("#bot-memory-hits");
  const search = async (): Promise<void> => {
    if (!q || !hits) return;
    const term = q.value.trim();
    if (!term) {
      hits.replaceChildren();
      return;
    }
    try {
      const rows = await querySQLRows(searchQuery(botId, term), { redirectOnUnauthorized: true });
      hits.replaceChildren(
        ...rows.map((r) => {
          const li = document.createElement("li");
          const b = document.createElement("button");
          b.type = "button";
          b.className = "link";
          b.dataset.filePath = String(r[0]);
          b.textContent = String(r[0]);
          const snip = document.createElement("div");
          snip.className = "meta";
          for (const seg of highlightSegments(String(r[1] ?? ""))) {
            if (seg.hit) {
              const m = document.createElement("mark");
              m.textContent = seg.text;
              snip.append(m);
            } else snip.append(seg.text);
          }
          li.append(b, snip);
          return li;
        }),
      );
      if (!rows.length) hits.textContent = "Nothing matches.";
    } catch (err) {
      say(message(err), true);
    }
  };
  root.querySelector("[data-memory-search]")?.addEventListener("click", () => void search());
  q?.addEventListener("keydown", (e) => {
    if (e.key === "Enter") {
      e.preventDefault();
      void search();
    }
  });

  // Routines.
  const rform = root.querySelector<HTMLFormElement>("[data-routine-form]");
  if (rform) mountRoutineForm(rform, base, say, reload);
  mountGateTests(root, base, say);
  root.querySelectorAll<HTMLButtonElement>("[data-routine-action]").forEach((b) =>
    b.addEventListener("click", async () => {
      if (b.dataset.confirm && !confirm(b.dataset.confirm)) return;
      const id = encodeURIComponent(b.dataset.routineId ?? "");
      const action = b.dataset.routineAction;
      b.disabled = true;
      try {
        if (action === "run") {
          await fetchJSON<BotRunResponse>("POST", `${base}/routines/${id}/run`, {}, { redirectOnUnauthorized: true });
          say("Queued: its turn shows in the chat.");
        } else if (action === "pause" || action === "resume") {
          await fetchJSON<BotRoutine, BotRoutineSpec>("PUT", `${base}/routines/${id}`, { status: action === "pause" ? "paused" : "active" },
            { redirectOnUnauthorized: true });
        } else if (action === "delete") {
          await fetchJSON("DELETE", `${base}/routines/${id}`, undefined, { redirectOnUnauthorized: true });
        }
        if (action !== "run") reload();
      } catch (err) {
        say(message(err), true);
      } finally {
        b.disabled = false;
      }
    }),
  );
  root.querySelectorAll<HTMLButtonElement>("[data-routine-edit]").forEach((b) =>
    b.addEventListener("click", () => {
      if (!rform) return;
      fillRoutineForm(rform, b.dataset);
      rform.scrollIntoView?.({ block: "nearest" });
    }),
  );

  // Soul & settings.
  const settings = root.querySelector<HTMLFormElement>("[data-bot-settings]");
  settings?.addEventListener("submit", async (e) => {
    e.preventDefault();
    try {
      await fetchJSON<Bot, BotPatch>("PUT", base, botPatch(botFormValues(settings), browserTz()), { redirectOnUnauthorized: true });
      say("Saved.");
      reload();
    } catch (err) {
      say(message(err), true);
    }
  });
  root.querySelectorAll<HTMLButtonElement>("[data-bot-action]").forEach((b) =>
    b.addEventListener("click", async () => {
      if (b.dataset.confirm && !confirm(b.dataset.confirm)) return;
      try {
        if (b.dataset.botAction === "archive") {
          await fetchJSON("DELETE", base, undefined, { redirectOnUnauthorized: true });
          location.href = "/bots";
          return;
        }
        await fetchJSON<Bot, BotPatch>("PUT", base, { status: b.dataset.botAction === "pause" ? "paused" : "active" }, { redirectOnUnauthorized: true });
        reload();
      } catch (err) {
        say(message(err), true);
      }
    }),
  );
}

function showCadence(form: HTMLFormElement): void {
  const kind = form.querySelector<HTMLInputElement>("[name=cadence]:checked")?.value ?? "cron";
  form.querySelectorAll<HTMLElement>("[data-cadence]").forEach((el) => {
    el.hidden = el.dataset.cadence !== kind;
  });
}

function setValue(form: HTMLFormElement, name: string, v: string): void {
  const el = form.elements.namedItem(name);
  if (el instanceof HTMLInputElement || el instanceof HTMLTextAreaElement || el instanceof HTMLSelectElement) el.value = v;
}

/** fillRoutineForm loads a routine (its Edit button's data) into the form. */
export function fillRoutineForm(form: HTMLFormElement, d: DOMStringMap): void {
  setValue(form, "id", d.routineEdit ?? "");
  setValue(form, "name", d.name ?? "");
  setValue(form, "instructions", d.instructions ?? "");
  setValue(form, "cron", d.cron ?? "");
  setValue(form, "tz", d.tz ?? "");
  setValue(form, "every", d.every ?? "");
  setValue(form, "at", d.at ? localInputValue(d.at) : "");
  setValue(form, "gateCommand", d.gate ?? "");
  setValue(form, "overlapPolicy", d.overlap ?? "skip");
  setValue(form, "modelClass", d.modelClass ?? "background");
  setValue(form, "maxConsecutiveFailures", d.maxFailures ?? "3");
  const iso = form.elements.namedItem("isolatedSession");
  if (iso instanceof HTMLInputElement) iso.checked = d.isolated === "true";
  const kind = d.cron ? "cron" : d.every ? "every" : d.at ? "at" : "cron";
  form.querySelectorAll<HTMLInputElement>("[name=cadence]").forEach((r) => (r.checked = r.value === kind));
  const title = form.querySelector<HTMLElement>("[data-routine-form-title]");
  if (title) title.textContent = `Edit ${d.name ?? "routine"}`;
  showCadence(form);
}

/** isolateNewRoutine checks isolated session, a new routine's default (its own session, not the chat's). */
function isolateNewRoutine(form: HTMLFormElement): void {
  const iso = form.elements.namedItem("isolatedSession");
  if (iso instanceof HTMLInputElement) iso.checked = true;
  const title = form.querySelector<HTMLElement>("[data-routine-form-title]");
  if (title) title.textContent = "New routine";
}

/** newRoutineForm empties the form for a new routine, isolated by default. */
export function newRoutineForm(form: HTMLFormElement): void {
  form.reset();
  setValue(form, "id", "");
  isolateNewRoutine(form);
  showCadence(form);
}

function mountRoutineForm(form: HTMLFormElement, base: string, say: Say, reload: () => void): void {
  form.querySelectorAll<HTMLInputElement>("[name=cadence]").forEach((r) => r.addEventListener("change", () => showCadence(form)));
  showCadence(form);
  const tz = form.elements.namedItem("tz");
  if (tz instanceof HTMLInputElement) tz.placeholder = browserTz();
  if (!value(form, "id")) isolateNewRoutine(form);
  form.addEventListener("reset", () => {
    // after the reset itself has restored the fields: a new routine is isolated again
    setTimeout(() => {
      isolateNewRoutine(form);
      showCadence(form);
    });
  });
  form.addEventListener("submit", async (e) => {
    e.preventDefault();
    const id = value(form, "id");
    const spec = routineSpec(routineFormValues(form), browserTz());
    try {
      if (id) await fetchJSON<BotRoutine, BotRoutineSpec>("PUT", `${base}/routines/${encodeURIComponent(id)}`, spec, { redirectOnUnauthorized: true });
      else await fetchJSON<BotRoutine, BotRoutineSpec>("POST", `${base}/routines`, spec, { redirectOnUnauthorized: true });
      reload();
    } catch (err) {
      say(message(err), true);
    }
  });
}
