// Narrow read-only SQL tokens on the account page (/account#sql-tokens): create one with
// POST /api/sql-tokens (its isql_ token is shown once, then hidden), list the live ones from
// sql_read_token_status through /api/sql, and revoke one with POST /api/sql-tokens/{id}/revoke.

const jsonHeaders = { "Content-Type": "application/json" };

type SQLTokenRow = [
  id: string,
  name: string,
  prefix: string,
  created: string,
  lastUsed: string | null,
  expires: string,
];

function timeCell(at: string | null, empty: string): HTMLTableCellElement {
  const cell = document.createElement("td");
  cell.className = "meta";
  if (!at) {
    cell.textContent = empty;
    return cell;
  }
  const t = document.createElement("time");
  t.dateTime = new Date(at).toISOString();
  t.dataset.format = "minute";
  t.textContent = t.dateTime;
  cell.append(t);
  globalThis.localTime?.scan(t);
  return cell;
}

export function renderSQLTokens(list: HTMLElement, rows: SQLTokenRow[]): void {
  list.replaceChildren();
  for (const [id, name, prefix, created, lastUsed, expires] of rows) {
    const row = document.createElement("tr");
    row.dataset.tokenId = id;
    const nameCell = document.createElement("td");
    const b = document.createElement("b");
    b.textContent = name;
    nameCell.append(b);
    const prefixCell = document.createElement("td");
    prefixCell.className = "meta";
    const code = document.createElement("code");
    code.textContent = prefix + "…";
    prefixCell.append(code);
    const actions = document.createElement("td");
    const button = document.createElement("button");
    button.type = "button";
    button.className = "btn ghost sm sql-token-revoke";
    button.dataset.tokenId = id;
    button.textContent = "Revoke";
    actions.append(button);
    row.append(nameCell, prefixCell, timeCell(created, ""), timeCell(lastUsed, "never"), timeCell(expires, ""), actions);
    list.append(row);
  }
  if (!rows.length) {
    const row = document.createElement("tr");
    const cell = document.createElement("td");
    cell.colSpan = 6;
    cell.className = "meta";
    cell.textContent = "No read-only SQL tokens yet.";
    row.append(cell);
    list.append(row);
  }
}

export function wireSQLTokens(): void {
  const form = document.getElementById("sql-token-create") as HTMLFormElement | null;
  const list = document.getElementById("sql-tokens-list");
  const out = document.getElementById("sql-token-progress");
  const secret = document.getElementById("sql-token-secret");
  const value = document.getElementById("sql-token-value") as HTMLInputElement | null;
  const submit = document.getElementById("sql-token-submit") as HTMLButtonElement | null;
  if (!form || !list || !out || !secret || !value || !submit) return;

  const warn = (err: unknown): void => {
    out.className = "progress warn";
    out.textContent = err instanceof Error ? err.message : String(err);
  };
  const note = (text: string): void => {
    out.className = "progress meta";
    out.textContent = text;
  };
  let shownID = "";
  const hide = (): void => {
    value.value = "";
    shownID = "";
    secret.hidden = true;
    submit.disabled = false;
  };
  document.getElementById("sql-token-dismiss")?.addEventListener("click", hide);
  window.addEventListener("pagehide", hide);

  const refresh = async (): Promise<void> => {
    const res = await fetch("/api/sql", {
      method: "POST",
      headers: jsonHeaders,
      body: JSON.stringify({ query: list.dataset.sqlTokensSql ?? "", limit: 1000 }),
    });
    if (!res.ok) throw new Error("Could not refresh SQL tokens: " + (await res.text()));
    const data = (await res.json()) as { rows: SQLTokenRow[] };
    renderSQLTokens(list, data.rows);
  };

  form.addEventListener("submit", async (e) => {
    e.preventDefault();
    const nameEl = form.elements.namedItem("name") as HTMLInputElement | null;
    const daysEl = form.elements.namedItem("ttl_days") as HTMLInputElement | null;
    const body = {
      name: nameEl?.value.trim() ?? "",
      ttl_days: Number(daysEl?.value.trim() || "365"),
    };
    submit.disabled = true;
    note("Creating SQL token…");
    try {
      const res = await fetch("/api/sql-tokens", { method: "POST", headers: jsonHeaders, body: JSON.stringify(body) });
      if (!res.ok) throw new Error(await res.text());
      const token = (await res.json()) as { id: string; token: string; expires_at: string };
      shownID = token.id;
      value.value = token.token;
      secret.hidden = false;
      note("Read-only SQL token created. Expires " + new Date(token.expires_at).toLocaleString() + ".");
      value.focus();
      value.select();
      if (nameEl) nameEl.value = "";
      await refresh();
    } catch (err) {
      warn(err);
    } finally {
      submit.disabled = !secret.hidden;
    }
  });

  list.addEventListener("click", async (e) => {
    const target = e.target;
    if (!(target instanceof Element)) return;
    const button = target.closest<HTMLButtonElement>("button.sql-token-revoke");
    if (!button || button.disabled || !confirm("Revoke this read-only SQL token? Clients using it stop working at once.")) return;
    button.disabled = true;
    try {
      const id = button.dataset.tokenId ?? "";
      const res = await fetch("/api/sql-tokens/" + encodeURIComponent(id) + "/revoke", {
        method: "POST",
        headers: jsonHeaders,
        body: "{}",
      });
      if (!res.ok) throw new Error(await res.text());
      if (shownID === id) hide();
      note("Read-only SQL token revoked.");
      await refresh();
    } catch (err) {
      warn(err);
      button.disabled = false;
    }
  });
}
