import { querySQL } from "./api/client";

// Plans: enroll, refresh, turn off and on, and remove the subscription broker's
// logins, manage leases and edit fees. Changes go through JSON routes and reload the page.

// The server can't see a fragment on an old /credentials bookmark. Let the
// browser carry it over, replacing the temporary flag without a history entry.
const address = new URL(location.href);
if (address.searchParams.get("setup") === "1") {
  address.searchParams.delete("setup");
  if (!address.hash) address.hash = "credentials";
  history.replaceState(history.state, "", address);
}

function openEnrollment(): void {
  const anchor = document.getElementById(location.hash.slice(1));
  if (anchor?.matches(".enroll")) {
    anchor.classList.add("open");
    anchor.scrollIntoView();
  }
}
openEnrollment();
window.addEventListener("hashchange", openEnrollment);
if (address.hash === "#credentials") document.getElementById("credentials")?.scrollIntoView();

const progress = document.getElementById("progress");

function say(text: string, warn?: boolean): void {
  if (!progress) {
    if (warn) alert(text);
    return;
  }
  progress.textContent = text;
  progress.className = warn ? "progress warn" : "progress meta";
}

async function api(method: string, path: string, body?: Record<string, unknown>): Promise<Record<string, unknown>> {
  const res = await fetch(path, {
    method,
    cache: "no-store",
    redirect: "error",
    headers: { "Content-Type": "application/json" },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  if (res.status === 401) {
    location.href = "/login?next=" + encodeURIComponent(location.pathname + location.search);
    return new Promise(() => {});
  }
  // Only the broker's enrollment handler can supply a reason. Never show
  // raw HTTP errors, proxy pages or an echo of the submitted value.
  if (path === "/api/broker/enroll/file" || path === "/api/broker/enroll/finish") {
    if (res.ok) return {};
    if (res.headers.get("X-Enrollment-Error") === "1") {
      const reply = await res.json().catch(() => null);
      const reason = reply?.message;
      const pasted = String(body?.file ?? body?.code ?? "").trim();
      if (typeof reason === "string" && reason.trim() && !(pasted && reason.includes(pasted))) {
        throw new Error("Sign-in failed. " + reason);
      }
    }
    throw new Error("Sign-in failed. No details were available.");
  }
  const text = await res.text();
  let parsed: Record<string, unknown> = {};
  try {
    parsed = text ? (JSON.parse(text) as Record<string, unknown>) : {};
  } catch {
    parsed = { error: text };
  }
  if (!res.ok) throw new Error(String(parsed.error || parsed.message || text || res.statusText));
  return parsed;
}

function enrollBox(provider: string): HTMLElement | null {
  return document.getElementById("enroll-" + provider);
}

function field(box: Element, name: string): HTMLInputElement | null {
  return box.querySelector<HTMLInputElement>(`[name="${name}"]`);
}

for (const form of document.querySelectorAll<HTMLFormElement>(".plan-limit form")) {
  form.addEventListener("submit", async (event) => {
    event.preventDefault();
    const card = form.closest<HTMLElement>(".plan-card")!;
    const buttons = form.querySelectorAll("button");
    if (buttons[0]?.disabled) return;
    const reset = event.submitter?.getAttribute("name") === "resetLimit";
    const status = form.querySelector('[role="status"]')!;
    const input = field(form, "limit")!;
    const limitPct = reset ? null : input.valueAsNumber;
    if (limitPct !== null && !Number.isInteger(limitPct)) {
      status.textContent = "Enter a whole percentage from 0 to 100.";
      return;
    }
    buttons.forEach((button) => { button.disabled = true; });
    status.textContent = "Saving…";
    try {
      await api("PUT", "/api/usage/limit", { provider: card.dataset.provider, login: card.dataset.account, limitPct });
      location.reload();
    } catch {
      status.textContent = "Could not save the limit. Try again.";
      buttons.forEach((button) => { button.disabled = false; });
    }
  });
}

const fees = document.querySelector<HTMLFormElement>("#fee-form");
fees?.addEventListener("submit", async (e) => {
  e.preventDefault();
  const button = fees.querySelector("button")!;
  if (button.disabled) return;
  const status = fees.querySelector('[role="status"]')!;
  const changes = Array.from(fees.querySelectorAll<HTMLElement>("[data-login]"))
    .filter((row) => Array.from(row.querySelectorAll("input")).some((input) => input.value !== input.defaultValue))
    .map((row) => ({
      provider: row.dataset.provider,
      login: row.dataset.login,
      monthly: field(row, "monthly")!.value,
      currency: field(row, "currency")!.value,
      renewal: field(row, "renewal")!.value,
    }));
  if (!changes.length) {
    status.textContent = "No changes to save.";
    return;
  }
  button.disabled = true;
  status.textContent = "Saving…";
  try {
    await api("PUT", "/api/usage/fees", { fees: changes });
    location.reload();
  } catch {
    status.textContent = "Could not save fees. Check the entries and try again.";
    button.disabled = false;
  }
});

const value = document.querySelector<HTMLDetailsElement>("#hour-value");
value?.addEventListener("toggle", async () => {
  if (!value.open) return;
  const status = value.querySelector("span")!;
  status.textContent = "Checking API prices…";
  try {
    const { rows, truncated } = await querySQL(`SELECT provider, est_cost_usd FROM plan_subscriptions
      LEFT JOIN plan_hour_value USING (provider,login) ORDER BY provider,login`);
    if (truncated) throw new Error("Incomplete estimates");
    const missing: string[] = [];
    let total = 0;
    for (const [provider, amount] of rows) {
      if (!/^\d+(\.\d+)?$/.test(String(amount)) || !Number.isFinite(Number(amount))) missing.push(String(provider));
      else total += Number(amount);
    }
    const priced = rows.length - missing.length;
    const amount = total.toLocaleString("en-US", { style: "currency", currency: "USD",
      maximumFractionDigits: missing.length || total < 0.01 ? 6 : 2 });
    const estimate = !priced ? "unknown" : (missing.length ? "at least " : "about ") + amount;
    const omitted = missing.length ? ` Excludes ${missing.length} login${missing.length === 1 ? "" : "s"} without prices or readings (${[...new Set(missing)].join(", ")}).` : "";
    status.textContent = "Last full hour of gateway usage at API prices · " + estimate + "." + omitted;
  } catch {
    status.textContent = "API value unknown. Close and reopen to retry.";
  }
});

// tickets of started browser sign-ins, by provider; kept only in this page
const tickets = new Map<string, string>();

function take(box: Element, name: string): string {
  const input = field(box, name);
  const value = input?.value ?? "";
  if (input) input.value = "";
  return value;
}

function resetSignIn(box: HTMLElement): void {
  tickets.delete(box.dataset.provider ?? "");
  take(box, "code");
  take(box, "file");
  box.querySelector("[data-step=finish]")?.setAttribute("hidden", "");
  const hint = box.querySelector("[data-hint]");
  if (hint) hint.textContent = "";
}

const boxes = document.querySelectorAll<HTMLElement>(".enroll");
for (const box of boxes) {
  field(box, "login")?.addEventListener("input", () => resetSignIn(box));
  field(box, "file-login")?.addEventListener("input", () => take(box, "file"));
  const details = box.querySelector("details");
  details?.addEventListener("toggle", () => { if (!details.open) take(box, "file"); });
}
window.addEventListener("pagehide", () => boxes.forEach(resetSignIn));

async function act(b: HTMLButtonElement): Promise<boolean> {
  const id = b.dataset.id ?? "";
  const login = "/api/broker/logins/" + encodeURIComponent(id);
  switch (b.dataset.act) {
    case "refresh":
      say("Refreshing…");
      await api("POST", login + "/refresh", {});
      return true;
    case "disable":
    case "enable":
      await api("POST", login + "/enabled", { enabled: b.dataset.act === "enable" });
      return true;
    case "remove":
      await api("DELETE", login);
      return true;
    case "revoke":
      await api("POST", "/api/broker/leases/" + encodeURIComponent(id) + "/revoke", {});
      return true;
    case "lease-host": {
      const row = b.closest("tr");
      const providers = Array.from(row?.querySelectorAll<HTMLInputElement>("input[name=provider]:checked") ?? []).map((x) => x.value);
      if (providers.length === 0) throw new Error("tick at least one provider, or press Stop");
      await api("POST", "/api/broker/hosts", { host: b.dataset.host, providers });
      return true;
    }
    case "unlease-host":
      await api("DELETE", "/api/broker/hosts/" + encodeURIComponent(b.dataset.host ?? ""));
      return true;
    case "reenroll": {
      const box = enrollBox(b.dataset.provider ?? "");
      if (!box) return false;
      resetSignIn(box);
      box.classList.add("open");
      for (const name of ["login", "file-login"]) {
        const input = field(box, name);
        if (input) input.value = b.dataset.login ?? "";
      }
      box.scrollIntoView({ block: "center" });
      say("Sign " + (b.dataset.login ?? "") + " in again below: the new grant replaces the old one, and every host gets it on its next sync.");
      return false;
    }
    case "start": {
      const box = b.closest<HTMLElement>(".enroll");
      if (!box) return false;
      const provider = box.dataset.provider ?? "";
      resetSignIn(box);
      const email = field(box, "login")?.value ?? "";
      const out = await api("POST", "/api/broker/enroll/start", { provider, login: email });
      if (!box.classList.contains("open") || email !== field(box, "login")?.value) return false;
      const url = String(out.authorizeUrl ?? "");
      if (!/^https:\/\//.test(url)) throw new Error("the server returned no sign-in page");
      tickets.set(provider, String(out.ticket ?? ""));
      window.open(url, "_blank", "noopener");
      box.querySelector<HTMLElement>("[data-step=finish]")?.removeAttribute("hidden");
      const hint = box.querySelector<HTMLElement>("[data-hint]");
      if (hint) hint.textContent = "Paste " + String(out.paste ?? "what it shows") + ".";
      say("Sign in in the new tab, then paste back what it shows.");
      return false;
    }
    case "finish": {
      const box = b.closest<HTMLElement>(".enroll");
      if (!box) return false;
      const provider = box.dataset.provider ?? "";
      const ticket = tickets.get(provider);
      if (!ticket) throw new Error("press Start sign-in first");
      await api("POST", "/api/broker/enroll/finish", { ticket, code: take(box, "code") });
      tickets.delete(provider);
      say("Login saved.");
      return true;
    }
    case "file": {
      const box = b.closest<HTMLElement>(".enroll");
      if (!box) return false;
      await api("POST", "/api/broker/enroll/file", {
        provider: box.dataset.provider,
        login: field(box, "file-login")?.value ?? "",
        file: take(box, "file"),
      });
      say("Login saved.");
      return true;
    }
  }
  return false;
}

document.addEventListener("click", async (e) => {
  const target = e.target;
  if (!(target instanceof Element)) return;
  const toggle = target.closest<HTMLButtonElement>("button[data-toggle]");
  if (toggle) {
    const box = document.getElementById(toggle.dataset.toggle ?? "");
    if (box) {
      resetSignIn(box);
      box.classList.toggle("open");
      for (const input of box.querySelectorAll<HTMLInputElement>("input")) input.value = "";
      say("");
    }
    return;
  }
  const b = target.closest<HTMLButtonElement>("button[data-act]");
  if (!b) return;
  if (b.dataset.confirm && !confirm(b.dataset.confirm)) return;
  b.disabled = true;
  try {
    if (await act(b)) location.reload();
  } catch (err) {
    say(err instanceof Error ? err.message : String(err), true);
  } finally {
    b.disabled = false;
  }
});
