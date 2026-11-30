// Schedules list, detail/edit, and new schedule pages.
// Each change goes through the commands API; the page follows the command through the read-only SQL
// API. The host sends its schedules before the command's result, so a reload then shows the change.
import { providerPickers } from "./lib/pickers.ts";

const mainEl = document.querySelector<HTMLElement>("main[data-command-sql]");
const commandSQL = mainEl?.dataset.commandSql || document.body.dataset.commandSql || "";
const pageKind = mainEl?.dataset.page || document.body.dataset.page || "";
const progress = document.getElementById("progress");

function say(text: string, warn?: boolean): void {
  if (!progress) {
    if (warn) alert(text);
    return;
  }
  progress.textContent = text;
  progress.className = warn ? "progress warn" : "progress meta";
}

async function sql(query: string): Promise<unknown[][]> {
  const res = await fetch("/api/sql", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ query }),
  });
  const body = (await res.json()) as { rows?: unknown[][]; error?: string };
  if (!res.ok) throw new Error(body.error || "SQL query failed");
  return body.rows ?? [];
}

// command sends one command to host and resolves with the schedule it made or changed once the host ran it.
async function command(host: string, kind: string, args: Record<string, unknown>): Promise<string> {
  const res = await fetch("/api/hosts/" + encodeURIComponent(host) + "/commands", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ kind, args }),
  });
  if (res.status === 401) {
    location.href = "/login?next=" + encodeURIComponent(location.pathname);
    return new Promise(() => {});
  }
  if (!res.ok) throw new Error(await res.text());
  const { id } = (await res.json()) as { id: string };
  if (!/^[0-9a-f-]{36}$/.test(id)) throw new Error("the server returned a bad command id");
  for (;;) {
    const [row] = await sql(commandSQL.replaceAll("$ID", id));
    const [status, error, schedule] = (row || []) as [string?, string?, string?];
    if (status === "succeeded") return schedule ?? "";
    if (status === "failed" || status === "expired") throw new Error(error || "the command " + status);
    say(status === "queued" ? "Waiting for " + host + " to connect…" : host + " is on it…");
    await new Promise((r) => setTimeout(r, 700));
  }
}

document.addEventListener("click", async (e) => {
  const target = e.target;
  if (!(target instanceof Element)) return;
  const b = target.closest<HTMLButtonElement>("button[data-kind]");
  if (!b) return;
  if (b.dataset.confirm && !confirm(b.dataset.confirm)) return;
  const buttons = document.querySelectorAll<HTMLButtonElement>("button[data-kind]");
  buttons.forEach((x) => {
    x.disabled = true;
  });
  say("Sending…");
  try {
    await command(b.dataset.host ?? "", b.dataset.kind ?? "", { scheduleId: b.dataset.id });
    if (b.dataset.kind === "delete_schedule" && pageKind === "schedule") location.href = "/schedules";
    else location.reload();
  } catch (err) {
    say(err instanceof Error ? err.message : String(err), true);
    buttons.forEach((x) => {
      x.disabled = false;
    });
  }
});

// the cadence fields: every or cron (and its zone, the browser's by default)
function cadenceFields(form: HTMLFormElement): () => string {
  const kind = (): string => form.querySelector<HTMLInputElement>("[name=cadence]:checked")?.value ?? "cron";
  const show = (): void => {
    const everyEl = form.querySelector<HTMLElement>("#every-fields");
    const cronEl = form.querySelector<HTMLElement>("#cron-fields");
    if (everyEl) everyEl.hidden = kind() !== "every";
    if (cronEl) cronEl.hidden = kind() !== "cron";
  };
  form.querySelectorAll("[name=cadence]").forEach((r) => r.addEventListener("change", show));
  const tz = form.elements.namedItem("timezone") as HTMLInputElement | null;
  if (tz && !tz.value) tz.value = Intl.DateTimeFormat().resolvedOptions().timeZone || "";
  show();
  return kind;
}

// expiry is a datetime-local input's value as an RFC 3339 time, "" for none.
function expiry(input: HTMLInputElement): string {
  return input.value ? new Date(input.value).toISOString().replace(/\.\d+Z$/, "Z") : "";
}

// a datetime-local input given a UTC time shows it in the browser's zone
document.querySelectorAll<HTMLInputElement>("input[type=datetime-local][data-utc]").forEach((i) => {
  if (!i.dataset.utc) return;
  const d = new Date(i.dataset.utc);
  const p = (n: number): string => String(n).padStart(2, "0");
  i.value = `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())}T${p(d.getHours())}:${p(d.getMinutes())}`;
});

function fieldValue(form: HTMLFormElement, name: string): string {
  const el = form.elements.namedItem(name);
  if (el instanceof HTMLInputElement || el instanceof HTMLTextAreaElement || el instanceof HTMLSelectElement) {
    return el.value;
  }
  return "";
}

// Schedule detail edit form.
const edit = document.getElementById("edit") as HTMLFormElement | null;
if (edit) {
  const kind = cadenceFields(edit);
  providerPickers(edit, "unchanged");
  edit.addEventListener("submit", async (e) => {
    e.preventDefault();
    const o = edit.dataset;
    const args: Record<string, unknown> = { scheduleId: o.id };
    const agent: Record<string, unknown> = {};
    if (fieldValue(edit, "name").trim() !== o.name) args.name = fieldValue(edit, "name").trim();
    if (fieldValue(edit, "prompt") !== o.prompt) args.prompt = fieldValue(edit, "prompt");
    if (kind() === "every" && fieldValue(edit, "every").trim() !== o.every) args.every = fieldValue(edit, "every").trim();
    if (
      kind() === "cron" &&
      (fieldValue(edit, "cron").trim() !== o.cron || fieldValue(edit, "timezone").trim() !== o.timezone)
    ) {
      args.cron = fieldValue(edit, "cron").trim();
      if (fieldValue(edit, "timezone").trim()) args.timezone = fieldValue(edit, "timezone").trim();
    }
    for (const [k, d] of [
      ["provider", "provider"],
      ["model", "model"],
      ["thinking", "thinking"],
      ["mode", "mode"],
      ["cwd", "cwd"],
      ["isolation", "isolation"],
    ] as const) {
      const v = fieldValue(edit, k).trim();
      if (v && v !== o[d]) agent[k] = v;
    }
    const archiveEl = edit.elements.namedItem("archiveOnFinish") as HTMLInputElement;
    if (archiveEl.checked !== (o.archive === "true")) agent.archiveOnFinish = archiveEl.checked;
    if (Object.keys(agent).length) args.agent = agent;
    const maxRunsVal = fieldValue(edit, "maxRuns");
    if (maxRunsVal !== o.maxRuns) args.maxRuns = maxRunsVal ? Number(maxRunsVal) : 0;
    const expiresInput = edit.elements.namedItem("expiresAt") as HTMLInputElement;
    const exp = expiry(expiresInput);
    if (exp !== o.expires) args.expiresAt = exp;
    if (Object.keys(args).length === 1) {
      say("Nothing changed.");
      return;
    }
    const button = edit.querySelector<HTMLButtonElement>("button[type=submit]");
    if (button) button.disabled = true;
    say("Saving…");
    try {
      await command(o.host ?? "", "update_schedule", args);
      location.reload();
    } catch (err) {
      say(err instanceof Error ? err.message : String(err), true);
      if (button) button.disabled = false;
    }
  });

  if (typeof window.dictation === "function" && edit.dataset.dictation) {
    // only puts words in the prompt: the schedule is saved with Save, never by dictation
    window.dictation({
      text: edit.elements.namedItem("prompt"),
      tokenPath: edit.dataset.dictation,
      mic: document.getElementById("dictate"),
      row: edit.querySelector(".form-actions"),
      label: () => "Done",
      insertOnly: true,
      warn: (msg: string) => say(msg, true),
    });
  }
}

// New schedule form.
const form = document.getElementById("schedule") as HTMLFormElement | null;
if (form) {
  const kind = cadenceFields(form);
  const dir = form.elements.namedItem("dir") as HTMLSelectElement;
  const cwd = form.elements.namedItem("cwd") as HTMLInputElement;
  dir.addEventListener("change", () => {
    cwd.hidden = dir.value !== "";
  });
  providerPickers(form, "default");
  const promptEl = form.elements.namedItem("prompt") as HTMLTextAreaElement;
  if (promptEl.labels?.[0]) promptEl.labels[0].textContent = "What should each run do?";

  form.addEventListener("submit", async (e) => {
    e.preventDefault();
    const button = form.querySelector<HTMLButtonElement>("button[type=submit]");
    try {
      const where = dir.value || cwd.value.trim();
      if (!where) throw new Error("Choose a directory or type one.");
      const archiveEl = form.elements.namedItem("archiveOnFinish") as HTMLInputElement;
      const runNowEl = form.elements.namedItem("runNow") as HTMLInputElement;
      const agent: Record<string, unknown> = {
        provider: fieldValue(form, "provider"),
        cwd: where,
        isolation: fieldValue(form, "isolation"),
        archiveOnFinish: archiveEl.checked,
      };
      for (const k of ["model", "thinking", "mode", "title"] as const) {
        const v = fieldValue(form, k).trim();
        if (v) agent[k] = v;
      }
      const args: Record<string, unknown> = { prompt: promptEl.value, agent, runNow: runNowEl.checked };
      if (fieldValue(form, "name").trim()) args.name = fieldValue(form, "name").trim();
      if (kind() === "every") {
        args.every = fieldValue(form, "every").trim();
      } else {
        args.cron = fieldValue(form, "cron").trim();
        if (fieldValue(form, "timezone").trim()) args.timezone = fieldValue(form, "timezone").trim();
      }
      if (fieldValue(form, "maxRuns")) args.maxRuns = Number(fieldValue(form, "maxRuns"));
      const expiresInput = form.elements.namedItem("expiresAt") as HTMLInputElement;
      if (expiresInput.value) args.expiresAt = expiry(expiresInput);
      if (button) button.disabled = true;
      say("Sending…");
      const host = form.dataset.host ?? "";
      const id = await command(host, "create_schedule", args);
      location.href = "/hosts/" + encodeURIComponent(host) + "/schedules/" + encodeURIComponent(id);
    } catch (err) {
      say(err instanceof Error ? err.message : String(err), true);
      if (button) button.disabled = false;
    }
  });

  if (typeof window.dictation === "function" && form.dataset.dictation) {
    const start = form.querySelector<HTMLElement>(".form-actions .primary");
    window.dictation({
      text: promptEl,
      tokenPath: form.dataset.dictation,
      mic: document.getElementById("dictate"),
      row: form.querySelector(".form-actions"),
      label: () => start?.textContent ?? "",
      send: () => form.requestSubmit(),
      warn: (msg: string) => say(msg, true),
    });
  }
}
