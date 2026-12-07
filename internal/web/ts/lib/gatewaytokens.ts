// Client gateway tokens on the account page (/account#gateway-tokens): create one with
// POST /api/gateway-tokens (its igt_ token is shown once, then hidden), list the live ones from
// client_gateway_tokens through /api/sql, and revoke one with POST /api/gateway-tokens/{id}/revoke.

const jsonHeaders = { "Content-Type": "application/json" };

type ClientTokenRow = [
  id: string,
  name: string,
  host: string,
  providers: string[] | null,
  capTokens: number | null,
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
  // a time, in the reader's zone (localtime.js)
  const t = document.createElement("time");
  t.dateTime = new Date(at).toISOString();
  t.dataset.format = "minute";
  t.textContent = t.dateTime;
  cell.append(t);
  globalThis.localTime?.scan(t);
  return cell;
}

// renderClientTokens fills list with rows, the columns of the account page's SQL.
export function renderClientTokens(list: HTMLElement, rows: ClientTokenRow[]): void {
  list.replaceChildren();
  for (const [id, name, host, providers, capTokens, created, lastUsed, expires] of rows) {
    const row = document.createElement("tr");
    row.dataset.tokenId = id;
    const nameCell = document.createElement("td");
    const b = document.createElement("b");
    b.textContent = name;
    nameCell.append(b);
    if (capTokens !== null) {
      const cap = document.createElement("div");
      cap.className = "meta";
      cap.textContent = "cap " + capTokens.toLocaleString("en-US") + " tokens";
      nameCell.append(cap);
    }
    const hostCell = document.createElement("td");
    hostCell.textContent = host;
    const providersCell = document.createElement("td");
    providersCell.className = "meta";
    providersCell.textContent = (providers ?? []).join(", ");
    const actions = document.createElement("td");
    const button = document.createElement("button");
    button.type = "button";
    button.className = "btn ghost sm gateway-token-revoke";
    button.dataset.tokenId = id;
    button.textContent = "Revoke";
    actions.append(button);
    row.append(nameCell, hostCell, providersCell, timeCell(created, ""), timeCell(lastUsed, "never"), timeCell(expires, ""), actions);
    list.append(row);
  }
  if (!rows.length) {
    const row = document.createElement("tr");
    const cell = document.createElement("td");
    cell.colSpan = 7;
    cell.className = "meta";
    cell.textContent = "No client gateway tokens yet.";
    row.append(cell);
    list.append(row);
  }
}

// clientTokenRequest is the POST /api/gateway-tokens body for the create form.
export function clientTokenRequest(form: HTMLFormElement): {
  name: string;
  host: string;
  providers: string[];
  ttl_days: number;
  cap_tokens?: number;
} {
  const value = (name: string): string => (form.elements.namedItem(name) as HTMLInputElement | null)?.value.trim() ?? "";
  const providers = Array.from(form.querySelectorAll<HTMLInputElement>('input[name="providers"]:checked')).map((i) => i.value);
  const body: { name: string; host: string; providers: string[]; ttl_days: number; cap_tokens?: number } = {
    name: value("name"),
    host: value("host"),
    providers,
    ttl_days: Number(value("ttl_days") || "365"),
  };
  const cap = value("cap_tokens");
  if (cap !== "") body.cap_tokens = Number(cap);
  return body;
}

export function wireClientGatewayTokens(): void {
  const form = document.getElementById("gateway-token-create") as HTMLFormElement | null;
  const list = document.getElementById("gateway-tokens-list");
  const out = document.getElementById("gateway-token-progress");
  const secret = document.getElementById("gateway-token-secret");
  const value = document.getElementById("gateway-token-value") as HTMLInputElement | null;
  const submit = document.getElementById("gateway-token-submit") as HTMLButtonElement | null;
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
  document.getElementById("gateway-token-dismiss")?.addEventListener("click", hide);
  window.addEventListener("pagehide", hide);

  const refresh = async (): Promise<void> => {
    const res = await fetch("/api/sql", {
      method: "POST",
      headers: jsonHeaders,
      body: JSON.stringify({ query: list.dataset.gatewayTokensSql ?? "", limit: 1000 }),
    });
    if (!res.ok) throw new Error("Could not refresh gateway tokens: " + (await res.text()));
    const data = (await res.json()) as { rows: ClientTokenRow[] };
    renderClientTokens(list, data.rows);
  };

  form.addEventListener("submit", async (e) => {
    e.preventDefault();
    const body = clientTokenRequest(form);
    if (!body.providers.length) {
      warn("Pick at least one provider.");
      return;
    }
    submit.disabled = true;
    note("Creating gateway token…");
    try {
      const res = await fetch("/api/gateway-tokens", { method: "POST", headers: jsonHeaders, body: JSON.stringify(body) });
      if (!res.ok) throw new Error(await res.text());
      const token = (await res.json()) as { credential_id: string; token: string; host: string; expires_at: string };
      shownID = token.credential_id;
      value.value = token.token;
      secret.hidden = false;
      note("Gateway token created for " + token.host + ". Expires " + new Date(token.expires_at).toLocaleString() + ".");
      value.focus();
      value.select();
      for (const field of ["name", "cap_tokens"]) {
        const input = form.elements.namedItem(field) as HTMLInputElement | null;
        if (input) input.value = "";
      }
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
    const button = target.closest<HTMLButtonElement>("button.gateway-token-revoke");
    if (!button || button.disabled || !confirm("Revoke this gateway token? Clients using it stop working at once.")) return;
    button.disabled = true;
    try {
      const id = button.dataset.tokenId ?? "";
      const res = await fetch("/api/gateway-tokens/" + encodeURIComponent(id) + "/revoke", {
        method: "POST",
        headers: jsonHeaders,
        body: "{}",
      });
      if (!res.ok) throw new Error(await res.text());
      if (shownID === id) hide();
      note("Gateway token revoked.");
      await refresh();
    } catch (err) {
      warn(err);
      button.disabled = false;
    }
  });
}
