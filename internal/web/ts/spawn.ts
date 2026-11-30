// New agent and new workspace spawn forms.
// The form writes through the commands API and follows its command through the read-only SQL API,
// then opens the new agent's transcript.
import { providerPickers } from "./lib/pickers.ts";

const form = document.getElementById("spawn") as HTMLFormElement | null;
if (form) {
  const { host = "", commands = "", kind = "" } = form.dataset;
  const progressSQL = form.dataset.progressSql ?? "";
  const promptEl = form.elements.namedItem("prompt") as HTMLTextAreaElement;
  const attachments = globalThis.imageAttachments ? globalThis.imageAttachments(promptEl, form) : null;
  const out = document.getElementById("progress");
  providerPickers(form, "default");

  const repo = document.getElementById("repo") as HTMLSelectElement | null;
  const cwd = document.getElementById("cwd") as HTMLInputElement | null;
  const worktree = form.querySelector<HTMLInputElement>("[name=worktree]");
  if (repo && cwd) {
    repo.addEventListener("change", () => {
      cwd.hidden = repo.value !== "";
    });
  }
  if (worktree) {
    worktree.addEventListener("change", () => {
      const wf = document.getElementById("worktree-fields");
      if (wf) wf.hidden = !worktree.checked;
    });
  }

  function fieldVal(name: string): string {
    const el = form!.elements.namedItem(name);
    if (el instanceof HTMLInputElement || el instanceof HTMLTextAreaElement || el instanceof HTMLSelectElement) {
      return el.value;
    }
    return "";
  }

  function agentArgs(): Record<string, string> {
    const a: Record<string, string> = { provider: fieldVal("provider"), prompt: promptEl.value };
    for (const k of ["model", "thinking", "mode", "title"] as const) {
      const v = fieldVal(k).trim();
      if (v) a[k] = v;
    }
    return a;
  }

  function spawnArgs(): Record<string, unknown> {
    if (kind === "create_workspace") {
      const dir = (repo?.value || cwd?.value.trim() || "");
      if (!dir) throw new Error("Choose a repository or type a directory.");
      const agent = agentArgs();
      const args: Record<string, unknown> = { cwd: dir, agent };
      if (agent.title) args.title = agent.title;
      if (worktree?.checked) {
        args.worktree = true;
        const branch = (document.getElementById("branch") as HTMLInputElement | null)?.value.trim() ?? "";
        const base = (document.getElementById("base") as HTMLInputElement | null)?.value.trim() ?? "";
        if (branch) args.branch = branch;
        if (base) args.base = base;
      }
      return args;
    }
    return { workspaceId: form!.dataset.workspace, ...agentArgs() };
  }

  function say(text: string, warn?: boolean): void {
    if (!out) return;
    out.textContent = text;
    out.className = warn ? "progress warn" : "progress meta";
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

  async function follow(id: string): Promise<void> {
    if (!/^[0-9a-f-]{36}$/.test(id)) throw new Error("the server returned a bad command id");
    for (;;) {
      const [row] = await sql(progressSQL.replaceAll("$ID", id));
      const [status, error, , agent, reported] = (row || []) as [string?, string?, string?, string?, boolean?];
      if (status === "failed" || status === "expired") {
        throw new Error(error || "the command " + status);
      }
      if (reported && agent) {
        location.href = "/hosts/" + encodeURIComponent(host) + "/agents/" + encodeURIComponent(agent);
        return;
      }
      say(
        status === "succeeded"
          ? "Started. Waiting for the host to report it…"
          : status === "queued"
            ? "Waiting for the host to connect…"
            : "The host is starting it…",
      );
      await new Promise((r) => setTimeout(r, 1000));
    }
  }

  form.addEventListener("submit", async (e) => {
    e.preventDefault();
    const button = form.querySelector<HTMLButtonElement>(".form-actions .primary");
    if (!button || button.disabled) return;
    button.disabled = true;
    say("Sending…");
    try {
      const args = spawnArgs();
      const agent = (kind === "create_workspace" ? args.agent : args) as Record<string, string>;
      if (attachments) {
        agent.prompt = await attachments.prompt(agent.prompt ?? "");
      }
      const res = await fetch(commands, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ kind, args }),
      });
      if (res.status === 401) {
        location.href = "/login?next=" + encodeURIComponent(location.pathname);
        return;
      }
      if (!res.ok) throw new Error(await res.text());
      await follow(((await res.json()) as { id: string }).id);
    } catch (err) {
      say(err instanceof Error ? err.message : String(err), true);
      button.disabled = false;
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
