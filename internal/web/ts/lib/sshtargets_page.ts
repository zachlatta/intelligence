// The SSH targets page's controller (ssh_targets.ts mounts it): review a target and register it
// only after the owner confirms they checked its host keys themselves; remove one after seeing,
// fresh, what removing it ends. Its requests come through deps, so tests can hold and reorder
// their answers.
//
// A draft lives only in the page's fields: nothing is kept in storage, the fields are cleared when
// the page is left, and a field that looks like a private key or credential is cleared at once and
// never sent. Host key lines are checked here first (a supported type and that type's wire data)
// and sent without their comments. Every review has a generation: an edit, Clear, leaving the page
// or a newer review aborts the one in flight and makes its answer, if one still comes, ignored, so
// a late answer can neither fill a cleared draft, replace a newer review nor be registered.
// Registering sends exactly the reviewed draft with its review's digest, which the server checks
// against every field.

import {
  BadKeyLine,
  draftOf,
  errorText,
  type Impact,
  impactText,
  looksSecret,
  looksSecretKeyLines,
  sessionText,
  type TargetDraft,
  type TargetReview,
} from "./sshtargets";

export interface ReviewAnswer extends TargetReview {
  digest: string;
}

export interface RegisterRequest extends TargetDraft {
  host_keys_verified: true;
  fingerprints: string[];
  review_digest: string;
}

// RequestError is a refused request's status and the server's text.
export interface RequestError {
  status: number;
  text: string;
}

export interface SSHTargetsDeps {
  review(draft: TargetDraft, signal: AbortSignal): Promise<ReviewAnswer>;
  register(req: RegisterRequest): Promise<{ id: string }>;
  impact(id: string): Promise<Impact | null>;
  remove(id: string): Promise<void>;
  // errorOf is a failed request's status and text; null for an abort.
  errorOf(err: unknown): RequestError | null;
  // go shows the page again: at url (a registered target's anchor), else as it is.
  go(url?: string): void;
  later(fn: () => void, ms: number): void;
}

const SECRET_WARNING =
  "That looked like a private key, passphrase, password or token, so the field was cleared and nothing was sent. " +
  "A target is public metadata only: paste the target's public host key lines (ssh-ed25519 AAAA...).";

const FIELDS = ["ssh-name", "ssh-address", "ssh-port", "ssh-login", "ssh-principal", "ssh-max", "ssh-hostkeys"] as const;
const DEFAULTS: Record<string, string> = { "ssh-port": "22", "ssh-max": "60" };

export interface SSHTargetsPage {
  review(): Promise<void>;
  register(): Promise<void>;
  clear(): void;
}

export function mountSSHTargets(doc: Document, deps: SSHTargetsDeps): SSHTargetsPage | null {
  const box = doc.getElementById("register");
  const progress = doc.getElementById("ssh-progress");
  const reviewBox = doc.getElementById("ssh-review");
  const reviewFields = doc.getElementById("ssh-review-fields");
  const verified = doc.getElementById("ssh-verified") as HTMLInputElement | null;
  const reviewBtn = doc.getElementById("ssh-review-btn") as HTMLButtonElement | null;
  const registerBtn = doc.getElementById("ssh-register-btn") as HTMLButtonElement | null;
  const clearBtn = doc.getElementById("ssh-clear") as HTMLButtonElement | null;
  if (!box || !reviewBox || !reviewFields || !verified || !reviewBtn || !registerBtn) return null;

  const field = (id: string): HTMLInputElement | HTMLTextAreaElement | null =>
    doc.getElementById(id) as HTMLInputElement | HTMLTextAreaElement | null;
  const value = (id: string): string => field(id)?.value ?? "";

  function say(text: string, warn = false): void {
    if (!progress) return;
    progress.textContent = text;
    progress.className = warn ? "progress warn" : "progress meta";
  }

  // The review in flight, and the one confirmed: registering sends exactly the latter.
  let generation = 0;
  let inflight: AbortController | null = null;
  let reviewed: { draft: TargetDraft; answer: ReviewAnswer } | null = null;
  let registering = false;

  // invalidate ends any review in flight and drops the shown one.
  function invalidate(): void {
    generation++;
    inflight?.abort();
    inflight = null;
    reviewed = null;
    reviewBox!.hidden = true;
    verified!.checked = false;
    registerBtn!.disabled = true;
    reviewFields!.replaceChildren();
  }

  function clear(): void {
    invalidate();
    for (const id of FIELDS) {
      const f = field(id);
      if (f) f.value = DEFAULTS[id] ?? "";
    }
  }

  // refuseSecrets clears any field that looks like a secret, and says so. True if it cleared one.
  function refuseSecrets(): boolean {
    let found = false;
    for (const id of ["ssh-name", "ssh-address", "ssh-login", "ssh-principal"]) {
      const f = field(id);
      if (f && looksSecret(f.value)) {
        f.value = "";
        found = true;
      }
    }
    const keys = field("ssh-hostkeys");
    if (keys && looksSecretKeyLines(keys.value)) {
      keys.value = "";
      found = true;
    }
    if (found) {
      invalidate();
      say(SECRET_WARNING, true);
    }
    return found;
  }

  function row(label: string, text: string, mono = true): void {
    const dt = doc.createElement("dt");
    dt.textContent = label;
    const dd = doc.createElement("dd");
    if (mono) {
      const code = doc.createElement("code");
      code.textContent = text;
      dd.append(code);
    } else {
      dd.textContent = text;
    }
    reviewFields!.append(dt, dd);
  }

  function showReview(r: TargetReview): void {
    reviewFields!.replaceChildren();
    row("Name", r.name);
    row("Destination", r.address + " port " + r.port);
    row("Login", r.login);
    row("Principal", r.principal);
    row("Longest session", sessionText(r.max_session_seconds), false);
    const dt = doc.createElement("dt");
    dt.textContent = "Pinned host keys";
    const dd = doc.createElement("dd");
    const list = doc.createElement("ul");
    list.className = "fp-list";
    for (const k of r.host_keys) {
      const li = doc.createElement("li");
      const type = doc.createElement("span");
      type.className = "meta";
      type.textContent = k.type + " ";
      const fp = doc.createElement("span");
      fp.className = "fp";
      fp.textContent = k.fingerprint;
      li.append(type, fp);
      list.append(li);
    }
    dd.append(list);
    reviewFields!.append(dt, dd);
    reviewBox!.hidden = false;
    verified!.checked = false;
    registerBtn!.disabled = true;
  }

  async function review(): Promise<void> {
    invalidate();
    if (refuseSecrets()) return;
    let draft: TargetDraft;
    try {
      draft = draftOf({
        name: value("ssh-name"),
        address: value("ssh-address"),
        port: value("ssh-port"),
        login: value("ssh-login"),
        principal: value("ssh-principal"),
        maxMinutes: value("ssh-max"),
        hostKeys: value("ssh-hostkeys"),
      });
    } catch (err) {
      if (!(err instanceof BadKeyLine)) throw err;
      const keys = field("ssh-hostkeys");
      if (keys) keys.value = "";
      say(err.message, true);
      return;
    }
    if (draft.host_keys.length === 0) {
      say("Paste at least one of the target's public host key lines first: nothing was sent.", true);
      return;
    }
    const mine = generation;
    const ctl = new AbortController();
    inflight = ctl;
    say("Checking the draft (nothing is stored, and no host is contacted)…");
    try {
      const answer = await deps.review(draft, ctl.signal);
      if (mine !== generation) return; // edited, cleared, left or reviewed again since
      inflight = null;
      reviewed = { draft, answer };
      showReview(answer);
      say("Check every value and fingerprint below, then confirm.");
      reviewBox!.scrollIntoView?.({ block: "nearest" });
    } catch (err) {
      if (mine !== generation) return;
      inflight = null;
      const e = deps.errorOf(err);
      if (e) say(errorText("review", e.status, e.text), true);
    }
  }

  async function register(): Promise<void> {
    const confirmed = reviewed;
    if (!confirmed || !verified!.checked || registering) {
      say("Review the target and confirm you checked its host keys first.", true);
      return;
    }
    const mine = generation;
    registering = true;
    registerBtn!.disabled = true;
    try {
      const { id } = await deps.register({
        ...confirmed.draft,
        host_keys_verified: true,
        fingerprints: confirmed.answer.host_keys.map((k) => k.fingerprint),
        review_digest: confirmed.answer.digest,
      });
      clear();
      say(`Registered ${confirmed.draft.name} (ID ${id}). It grants no access by itself: a run still needs its own grant.`);
      deps.go("/ssh-targets#target-" + encodeURIComponent(id));
    } catch (err) {
      const e = deps.errorOf(err);
      if (e) say(errorText("register", e.status, e.text), true);
      if (!e || e.status === 409 || mine !== generation) invalidate();
      else registerBtn!.disabled = !verified!.checked;
    } finally {
      registering = false;
    }
  }

  async function askRemove(b: HTMLButtonElement): Promise<void> {
    const card = b.closest<HTMLElement>("article.target");
    const impactBox = card?.querySelector<HTMLElement>("[data-impact]");
    const text = impactBox?.querySelector<HTMLElement>("[data-impact-text]");
    if (!card || !impactBox || !text) return;
    const id = b.dataset.id ?? "";
    const name = b.dataset.name ?? "";
    b.disabled = true;
    say("Reading what removing " + name + " would end…");
    try {
      const impact = await deps.impact(id);
      if (!impact || !impact.live) {
        say(errorText("remove", 404, ""), true);
        deps.later(() => deps.go(), 1500);
        return;
      }
      text.textContent = impactText(name, impact);
      impactBox.hidden = false;
      say("");
    } catch (err) {
      const e = deps.errorOf(err);
      if (e) say(errorText("remove", e.status, e.text), true);
    } finally {
      b.disabled = false;
    }
  }

  async function confirmRemove(b: HTMLButtonElement): Promise<void> {
    const id = b.dataset.id ?? "";
    const name = b.dataset.name ?? "";
    b.disabled = true;
    try {
      await deps.remove(id);
      say("Removed " + name + ": its grants are revoked and its sessions end.");
      deps.go();
    } catch (err) {
      const e = deps.errorOf(err);
      if (e) say(errorText("remove", e.status, e.text), true);
      if (e?.status === 404) deps.later(() => deps.go(), 1500);
      b.disabled = false;
    }
  }

  // Any edit makes the shown review (and one in flight) stale; one that looks like a secret is
  // cleared at once.
  box.addEventListener("input", (e) => {
    if (e.target === verified) {
      registerBtn!.disabled = !(verified!.checked && reviewed);
      return;
    }
    const had = reviewed !== null || inflight !== null;
    if (!refuseSecrets()) {
      invalidate();
      if (had) say("Changed since its review: review it again.");
    }
  });
  // Enter in a one-line field reviews: there is no form to submit.
  box.addEventListener("keydown", (e) => {
    const t = e.target;
    if (e.key === "Enter" && t instanceof HTMLElement && t.tagName === "INPUT" && t !== verified) {
      e.preventDefault();
      void review();
    }
  });
  reviewBtn.addEventListener("click", () => void review());
  registerBtn.addEventListener("click", () => void register());
  clearBtn?.addEventListener("click", () => {
    clear();
    say("");
  });
  doc.getElementById("ssh-edit-btn")?.addEventListener("click", () => {
    invalidate();
    field("ssh-name")?.focus();
  });
  doc.addEventListener("click", (e) => {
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
        const impactBox = b.closest<HTMLElement>("[data-impact]");
        if (impactBox) impactBox.hidden = true;
        say("Kept.");
        break;
      }
    }
  });
  reviewBtn.disabled = false;
  if (clearBtn) clearBtn.disabled = false;
  return { review, register, clear };
}
