// Archive buttons (button[data-archive]: workspace or agent, on data-host, data-id) send
// archive_workspace or archive_agent through the commands API and follow the command through the
// read-only SQL API. Archiving a workspace archives its agents too: the host archives each, then the
// workspace. One that would stop a running agent (data-running) or remove a worktree with
// uncommitted changes (data-dirty) asks again: the first click arms the button, a second within 5
// seconds archives. Once archived, the button's row goes, or the page goes to data-then.

const disarmTimers = new WeakMap<HTMLButtonElement, ReturnType<typeof setTimeout>>();

// the agent page's status changes live (an agentstatus event); its button follows it
document.addEventListener("agentstatus", (e) => {
  const b = document.querySelector<HTMLButtonElement>("#archive[data-archive=agent]");
  const detail = (e as CustomEvent<string>).detail;
  if (b) b.dataset.running = detail === "running" || detail === "initializing" ? "1" : "0";
});

function archiveWarning(b: HTMLButtonElement): string {
  const running = Number(b.dataset.running) || 0;
  const parts: string[] = [];
  if (running) {
    parts.push(
      b.dataset.archive === "agent"
        ? "it is running"
        : running + (running === 1 ? " agent" : " agents") + " running",
    );
  }
  if (b.dataset.dirty) parts.push("uncommitted changes");
  return parts.join(", ");
}

async function archive(b: HTMLButtonElement): Promise<void> {
  const kind = "archive_" + (b.dataset.archive ?? "");
  const args =
    b.dataset.archive === "workspace" ? { workspaceId: b.dataset.id } : { agentId: b.dataset.id };
  const host = b.dataset.host ?? "";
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
    const r = await fetch("/api/sql", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ query: "SELECT status, error FROM commands WHERE id = '" + id + "'" }),
    });
    const body = (await r.json()) as { rows?: [string, string][]; error?: string };
    if (!r.ok) throw new Error(body.error || "SQL query failed");
    const [status, error] = body.rows?.[0] || [];
    if (status === "succeeded") return;
    if (status === "failed" || status === "expired") throw new Error(error || "the command " + status);
    b.textContent = status === "queued" ? "Waiting for " + host + "…" : "Archiving…";
    await new Promise((ok) => setTimeout(ok, 700));
  }
}

function disarm(b: HTMLButtonElement): void {
  const timer = disarmTimers.get(b);
  if (timer !== undefined) clearTimeout(timer);
  disarmTimers.delete(b);
  delete b.dataset.armed;
  b.classList.remove("danger");
  b.textContent = b.dataset.label || "Archive";
}

document.addEventListener("click", async (e) => {
  const target = e.target;
  if (!(target instanceof Element)) return;
  const b = target.closest<HTMLButtonElement>("button[data-archive]");
  if (!b) return;
  e.preventDefault(); // in a summary, a click would also fold its details
  if (b.disabled) return;
  b.dataset.label ||= b.textContent ?? "";
  const warning = archiveWarning(b);
  if (warning && !b.dataset.armed) {
    b.dataset.armed = "1";
    b.classList.add("danger");
    b.textContent = "Archive? " + warning;
    disarmTimers.set(
      b,
      setTimeout(() => disarm(b), 5000),
    );
    return;
  }
  const timer = disarmTimers.get(b);
  if (timer !== undefined) clearTimeout(timer);
  disarmTimers.delete(b);
  b.disabled = true;
  b.textContent = "Archiving…";
  try {
    await archive(b);
    if (b.dataset.then) {
      location.href = b.dataset.then;
      return;
    }
    (b.closest("li, details.ws") || b).remove();
  } catch (err) {
    b.disabled = false;
    disarm(b);
    const msg = err instanceof Error ? err.message : String(err);
    alert("Could not archive " + (b.dataset.name || b.dataset.id) + ": " + msg);
  }
});
