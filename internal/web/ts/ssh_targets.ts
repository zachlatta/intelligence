// The SSH targets page (/ssh-targets): review a target and register it only after the owner
// confirms they checked its host keys themselves; remove one after seeing, fresh, what removing it
// ends. Every change goes through /api/ssh-targets (same-origin JSON), every read through
// /api/sql. A draft lives only in the form: nothing is kept in storage, the form is cleared when
// the page is left, and a field that looks like a private key or credential is cleared at once
// and never sent.

import { APIError, fetchJSON, querySQLRows } from "./api/client";
import {
  draftOf,
  errorText,
  impactOf,
  impactSQL,
  impactText,
  looksSecret,
  looksSecretKeyLines,
  sessionText,
  type TargetDraft,
  type TargetReview,
} from "./lib/sshtargets";

const progress = document.getElementById("ssh-progress");
const form = document.getElementById("register") as HTMLFormElement | null;
const reviewBox = document.getElementById("ssh-review");
const reviewFields = document.getElementById("ssh-review-fields");
const verified = document.getElementById("ssh-verified") as HTMLInputElement | null;
const registerBtn = document.getElementById("ssh-register-btn") as HTMLButtonElement | null;

function say(text: string, warn = false): void {
  if (!progress) return;
  progress.textContent = text;
  progress.className = warn ? "progress warn" : "progress meta";
}

function statusOf(err: unknown): [number, string] {
  if (err instanceof APIError) return [err.status, err.message];
  return [0, ""];
}

function input(name: string): HTMLInputElement | HTMLTextAreaElement | null {
  return form?.querySelector<HTMLInputElement | HTMLTextAreaElement>(`[name="${name}"]`) ?? null;
}

function value(name: string): string {
  return input(name)?.value ?? "";
}

// The draft the owner reviewed, and its fingerprints: registering sends exactly these.
let reviewed: { draft: TargetDraft; fingerprints: string[] } | null = null;

function dropReview(): void {
  reviewed = null;
  if (reviewBox) reviewBox.hidden = true;
  if (verified) verified.checked = false;
  if (registerBtn) registerBtn.disabled = true;
  reviewFields?.replaceChildren();
}

function clearForm(): void {
  form?.reset();
  dropReview();
}

const SECRET_WARNING =
  "That looked like a private key, passphrase, password or token, so the field was cleared and nothing was sent. " +
  "A target is public metadata only: paste the target's public host key lines (ssh-ed25519 AAAA...).";

// refuseSecrets clears any field that looks like a secret, and says so. True if it cleared one.
function refuseSecrets(): boolean {
  let found = false;
  for (const name of ["name", "address", "login", "principal"]) {
    const el = input(name);
    if (el && looksSecret(el.value)) {
      el.value = "";
      found = true;
    }
  }
  const keys = input("host_keys");
  if (keys && looksSecretKeyLines(keys.value)) {
    keys.value = "";
    found = true;
  }
  if (found) {
    dropReview();
    say(SECRET_WARNING, true);
  }
  return found;
}

function row(dl: Element, label: string, text: string, mono = true): void {
  const dt = document.createElement("dt");
  dt.textContent = label;
  const dd = document.createElement("dd");
  if (mono) {
    const code = document.createElement("code");
    code.textContent = text;
    dd.append(code);
  } else {
    dd.textContent = text;
  }
  dl.append(dt, dd);
}

function showReview(r: TargetReview): void {
  if (!reviewFields || !reviewBox) return;
  reviewFields.replaceChildren();
  row(reviewFields, "Name", r.name);
  row(reviewFields, "Destination", r.address + " port " + r.port);
  row(reviewFields, "Login", r.login);
  row(reviewFields, "Principal", r.principal);
  row(reviewFields, "Longest session", sessionText(r.max_session_seconds), false);
  const dt = document.createElement("dt");
  dt.textContent = "Pinned host keys";
  const dd = document.createElement("dd");
  const list = document.createElement("ul");
  list.className = "fp-list";
  for (const k of r.host_keys) {
    const li = document.createElement("li");
    const type = document.createElement("span");
    type.className = "meta";
    type.textContent = k.type + " ";
    const fp = document.createElement("span");
    fp.className = "fp";
    fp.textContent = k.fingerprint;
    li.append(type, fp);
    list.append(li);
  }
  dd.append(list);
  reviewFields.append(dt, dd);
  reviewBox.hidden = false;
  if (verified) verified.checked = false;
  if (registerBtn) registerBtn.disabled = true;
}

async function review(): Promise<void> {
  dropReview();
  if (refuseSecrets()) return;
  const draft = draftOf({
    name: value("name"),
    address: value("address"),
    port: value("port"),
    login: value("login"),
    principal: value("principal"),
    maxMinutes: value("max_minutes"),
    hostKeys: value("host_keys"),
  });
  say("Checking the draft (nothing is stored, and no host is contacted)…");
  try {
    const r = await fetchJSON<TargetReview, TargetDraft>("POST", "/api/ssh-targets/review", draft, { redirectOnUnauthorized: true });
    reviewed = { draft, fingerprints: r.host_keys.map((k) => k.fingerprint) };
    showReview(r);
    say("Check every value and fingerprint below, then confirm.");
    reviewBox?.scrollIntoView({ block: "nearest" });
  } catch (err) {
    const [status, text] = statusOf(err);
    say(errorText("review", status, text), true);
  }
}

async function register(): Promise<void> {
  if (!reviewed || !verified?.checked) {
    say("Review the target and confirm you checked its host keys first.", true);
    return;
  }
  const { draft, fingerprints } = reviewed;
  if (registerBtn) registerBtn.disabled = true;
  try {
    await fetchJSON<{ id: string }>(
      "POST",
      "/api/ssh-targets",
      { ...draft, host_keys_verified: true, fingerprints },
      { redirectOnUnauthorized: true },
    );
    clearForm();
    say("Registered " + draft.name + ". It grants no access by itself: a run still needs its own grant.");
    location.reload();
  } catch (err) {
    const [status, text] = statusOf(err);
    say(errorText("register", status, text), true);
    if (status === 409) dropReview();
    else if (registerBtn) registerBtn.disabled = !verified?.checked;
  }
}

async function askRemove(b: HTMLButtonElement): Promise<void> {
  const card = b.closest<HTMLElement>("article.target");
  const box = card?.querySelector<HTMLElement>("[data-impact]");
  const text = box?.querySelector<HTMLElement>("[data-impact-text]");
  if (!card || !box || !text) return;
  const id = b.dataset.id ?? "";
  const name = b.dataset.name ?? "";
  b.disabled = true;
  say("Reading what removing " + name + " would end…");
  try {
    const impact = impactOf(await querySQLRows(impactSQL(id), { redirectOnUnauthorized: true }));
    if (!impact || !impact.live) {
      say(errorText("remove", 404, ""), true);
      setTimeout(() => location.reload(), 1500);
      return;
    }
    text.textContent = impactText(name, impact);
    box.hidden = false;
    say("");
  } catch (err) {
    const [status, msg] = statusOf(err);
    say(errorText("remove", status, msg), true);
  } finally {
    b.disabled = false;
  }
}

async function confirmRemove(b: HTMLButtonElement): Promise<void> {
  const id = b.dataset.id ?? "";
  const name = b.dataset.name ?? "";
  b.disabled = true;
  try {
    await fetchJSON("DELETE", "/api/ssh-targets/" + encodeURIComponent(id), undefined, { redirectOnUnauthorized: true });
    say("Removed " + name + ": its grants are revoked and its sessions end.");
    location.reload();
  } catch (err) {
    const [status, msg] = statusOf(err);
    say(errorText("remove", status, msg), true);
    if (status === 404) setTimeout(() => location.reload(), 1500);
    b.disabled = false;
  }
}

form?.addEventListener("submit", (e) => {
  e.preventDefault();
  void review();
});
// A draft edited after its review needs a new review; one that looks like a secret is cleared at once.
form?.addEventListener("input", (e) => {
  if (e.target === verified) {
    if (registerBtn) registerBtn.disabled = !(verified?.checked && reviewed);
    return;
  }
  if (!refuseSecrets() && reviewed) {
    dropReview();
    say("Changed since its review: review it again.");
  }
});
document.getElementById("ssh-clear")?.addEventListener("click", () => {
  clearForm();
  say("");
});
document.getElementById("ssh-edit-btn")?.addEventListener("click", () => {
  dropReview();
  input("name")?.focus();
});
registerBtn?.addEventListener("click", () => void register());
// Nothing outlives the page: leaving it (or coming back to it from the back-forward cache)
// clears the draft.
window.addEventListener("pagehide", clearForm);
window.addEventListener("pageshow", (e) => {
  if (e.persisted) clearForm();
});

document.addEventListener("click", (e) => {
  const target = e.target;
  if (!(target instanceof Element)) return;
  const b = target.closest<HTMLButtonElement>("button[data-act]");
  if (!b) return;
  switch (b.dataset.act) {
    case "remove":
      void askRemove(b);
      break;
    case "confirm-remove":
      void confirmRemove(b);
      break;
    case "cancel-remove": {
      const box = b.closest<HTMLElement>("[data-impact]");
      if (box) box.hidden = true;
      say("Kept.");
      break;
    }
  }
});
