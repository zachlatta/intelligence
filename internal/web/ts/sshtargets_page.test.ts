import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { type DomEnv, installDom, tick } from "./testutil/dom";
import { ed25519Line } from "./testutil/sshkeys";
import type { TargetDraft } from "./lib/sshtargets";
import { mountSSHTargets, type RegisterRequest, type ReviewAnswer, type SSHTargetsDeps, type SSHTargetsPage } from "./lib/sshtargets_page";

// The register section as ssh_targets.html renders it (no form, no field names).
const HTML = `<body><p id="ssh-progress"></p>
<section id="register">
  <input id="ssh-name"><input id="ssh-address"><input id="ssh-port" value="22"><input id="ssh-login">
  <input id="ssh-principal"><input id="ssh-max" value="60"><textarea id="ssh-hostkeys"></textarea>
  <button type="button" id="ssh-review-btn" disabled>Review</button><button type="button" id="ssh-clear" disabled>Clear</button>
  <div id="ssh-review" hidden><dl id="ssh-review-fields"></dl><input type="checkbox" id="ssh-verified">
    <button type="button" id="ssh-register-btn" disabled>Register</button><button type="button" id="ssh-edit-btn">Edit</button></div>
</section></body>`;

interface Held<T> {
  draft?: TargetDraft;
  signal?: AbortSignal;
  resolve: (v: T) => void;
  reject: (e: unknown) => void;
}

// fakeDeps holds every review and registration until the test answers it, and records what was sent.
function fakeDeps() {
  const reviews: Held<ReviewAnswer>[] = [];
  const registers: (Held<{ id: string }> & { req: RegisterRequest })[] = [];
  const went: (string | undefined)[] = [];
  const deps: SSHTargetsDeps = {
    review: (draft, signal) =>
      new Promise((resolve, reject) => {
        reviews.push({ draft, signal, resolve, reject });
      }),
    register: (req) =>
      new Promise((resolve, reject) => {
        registers.push({ req, resolve, reject });
      }),
    impact: async () => null,
    remove: async () => {},
    errorOf: (err) => (err === "abort" ? null : { status: (err as { status: number }).status ?? 0, text: (err as { text: string }).text ?? "" }),
    go: (url) => void went.push(url),
    later: () => {},
  };
  return { deps, reviews, registers, went };
}

function answerFor(d: TargetDraft, digest: string): ReviewAnswer {
  return {
    name: d.name,
    address: d.address,
    port: d.port,
    login: d.login,
    principal: d.principal || d.login,
    max_session_seconds: d.max_session_seconds,
    host_keys: d.host_keys.map((_, i) => ({ type: "ssh-ed25519", fingerprint: "SHA256:synthetic-" + digest + "-" + i })),
    digest,
  };
}

let env: DomEnv;
let doc: Document;
let page: SSHTargetsPage;
let fake: ReturnType<typeof fakeDeps>;
const KEY = ed25519Line();

function el<T extends HTMLElement>(id: string): T {
  return doc.getElementById(id) as T;
}

function type(id: string, value: string): void {
  const f = el<HTMLInputElement>(id);
  f.value = value;
  f.dispatchEvent(new Event("input", { bubbles: true }));
}

function fill(name: string, address = name + ".example.com", key = KEY + " root@" + name): void {
  type("ssh-name", name);
  type("ssh-address", address);
  type("ssh-login", "ops");
  type("ssh-hostkeys", key);
}

beforeEach(() => {
  env = installDom({ url: "https://intelligence.test/ssh-targets", html: HTML });
  doc = env.document as unknown as Document;
  fake = fakeDeps();
  page = mountSSHTargets(doc, fake.deps)!;
});
afterEach(async () => {
  await env.cleanup();
});

describe("the review", () => {
  test("sends the draft with comments stripped, and shows the answer", async () => {
    expect(el<HTMLButtonElement>("ssh-review-btn").disabled).toBe(false);
    fill("web-1");
    el("ssh-review-btn").click();
    expect(fake.reviews).toHaveLength(1);
    expect(fake.reviews[0]!.draft!.host_keys).toEqual([KEY]);
    fake.reviews[0]!.resolve(answerFor(fake.reviews[0]!.draft!, "d1"));
    await tick();
    expect(el("ssh-review").hidden).toBe(false);
    expect(el("ssh-review-fields").textContent).toContain("SHA256:synthetic-d1-0");
    expect(el<HTMLButtonElement>("ssh-register-btn").disabled).toBe(true);
  });

  test("a late answer cannot fill a draft cleared since", async () => {
    fill("web-1");
    void page.review();
    const held = fake.reviews[0]!;
    el("ssh-clear").click();
    expect(held.signal!.aborted).toBe(true);
    held.resolve(answerFor(held.draft!, "late"));
    await tick();
    expect(el("ssh-review").hidden).toBe(true);
    expect(el<HTMLInputElement>("ssh-name").value).toBe("");
    expect(el<HTMLTextAreaElement>("ssh-hostkeys").value).toBe("");
    el<HTMLInputElement>("ssh-verified").checked = true;
    await page.register();
    expect(fake.registers).toHaveLength(0);
  });

  test("a late answer cannot replace a newer review, nor be registered", async () => {
    fill("web-1");
    void page.review();
    const first = fake.reviews[0]!;
    type("ssh-address", "198.51.100.10");
    expect(first.signal!.aborted).toBe(true);
    void page.review();
    const second = fake.reviews[1]!;
    expect(second.draft!.address).toBe("198.51.100.10");
    second.resolve(answerFor(second.draft!, "new"));
    await tick();
    first.resolve(answerFor(first.draft!, "old")); // arrives last
    await tick();
    expect(el("ssh-review-fields").textContent).toContain("198.51.100.10");
    expect(el("ssh-review-fields").textContent).not.toContain("web-1.example.com");
    const verified = el<HTMLInputElement>("ssh-verified");
    verified.checked = true;
    verified.dispatchEvent(new Event("input", { bubbles: true }));
    expect(el<HTMLButtonElement>("ssh-register-btn").disabled).toBe(false);
    el("ssh-register-btn").click();
    expect(fake.registers).toHaveLength(1);
    const req = fake.registers[0]!.req;
    expect(req.address).toBe("198.51.100.10");
    expect(req.review_digest).toBe("new");
    expect(req.fingerprints).toEqual(["SHA256:synthetic-new-0"]);
    expect(req.host_keys_verified).toBe(true);
  });

  test("a newer review aborts the one in flight; an edit or leaving the page too", async () => {
    fill("web-1");
    void page.review();
    void page.review();
    expect(fake.reviews[0]!.signal!.aborted).toBe(true);
    expect(fake.reviews[1]!.signal!.aborted).toBe(false);
    type("ssh-login", "root");
    expect(fake.reviews[1]!.signal!.aborted).toBe(true);
    void page.review();
    page.clear(); // what pagehide does
    expect(fake.reviews[2]!.signal!.aborted).toBe(true);
    fake.reviews[2]!.reject("abort");
    await tick();
    expect(el("ssh-progress").className).not.toContain("warn");
  });

  test("an edit after the review needs a new one before registering", async () => {
    fill("web-1");
    void page.review();
    fake.reviews[0]!.resolve(answerFor(fake.reviews[0]!.draft!, "d1"));
    await tick();
    el<HTMLInputElement>("ssh-verified").checked = true;
    type("ssh-max", "480");
    expect(el("ssh-review").hidden).toBe(true);
    el<HTMLInputElement>("ssh-verified").checked = true;
    await page.register();
    expect(fake.registers).toHaveLength(0);
  });

  test("registering sends exactly the reviewed draft, then shows the new target by ID", async () => {
    fill("web-1");
    void page.review();
    const d = fake.reviews[0]!.draft!;
    fake.reviews[0]!.resolve(answerFor(d, "d1"));
    await tick();
    el<HTMLInputElement>("ssh-verified").checked = true;
    void page.register();
    expect(fake.registers[0]!.req).toEqual({ ...d, host_keys_verified: true, fingerprints: ["SHA256:synthetic-d1-0"], review_digest: "d1" });
    fake.registers[0]!.resolve({ id: "00000000-0000-4000-8000-000000000001" });
    await tick();
    expect(fake.went).toEqual(["/ssh-targets#target-00000000-0000-4000-8000-000000000001"]);
    expect(el<HTMLInputElement>("ssh-name").value).toBe("");
  });

  test("a conflict drops the review", async () => {
    fill("web-1");
    void page.review();
    fake.reviews[0]!.resolve(answerFor(fake.reviews[0]!.draft!, "d1"));
    await tick();
    el<HTMLInputElement>("ssh-verified").checked = true;
    void page.register();
    fake.registers[0]!.reject({ status: 409, text: "already exists" });
    await tick();
    expect(el("ssh-progress").textContent).toContain("already has this name");
    expect(el("ssh-review").hidden).toBe(true);
  });
});

describe("nothing secret or malformed leaves the page", () => {
  const D = "-----";
  for (const [what, value] of [
    ["a private key", D + "BEGIN OPENSSH PRIVATE KEY" + D + "\nb3BlbnNzaC1rZXktdjEAAAAA"],
    ["a token on its own line", KEY + "\nghp_" + "A1b2C3d4".repeat(4)],
    ["a labelled passphrase", "passphrase: correct horse battery"],
    ["a token in a comment", KEY + " igt_" + "a".repeat(40)],
  ] as const) {
    test(what + " is cleared as typed", () => {
      fill("web-1", "web-1.example.com", value);
      expect(el<HTMLTextAreaElement>("ssh-hostkeys").value).toBe("");
      expect(el("ssh-progress").textContent).toContain("nothing was sent");
      el("ssh-review-btn").click();
      expect(fake.reviews.every((r) => !JSON.stringify(r.draft).includes("A1b2C3d4"))).toBe(true);
    });
  }
  for (const value of ["hunter2hunter2", "ssh-ed25519 AAAAnotbase64", KEY.slice(0, -8), "ssh-dss " + KEY.split(" ")[1]]) {
    test("a malformed key line is refused before any request: " + value.slice(0, 16), () => {
      fill("web-1", "web-1.example.com", value);
      el("ssh-review-btn").click();
      expect(fake.reviews).toHaveLength(0);
      expect(el<HTMLTextAreaElement>("ssh-hostkeys").value).toBe("");
      expect(el("ssh-progress").textContent).toContain("nothing was sent");
      expect(el("ssh-progress").textContent).not.toContain(value);
    });
  }
  test("no host key, no request", () => {
    fill("web-1", "web-1.example.com", "");
    el("ssh-review-btn").click();
    expect(fake.reviews).toHaveLength(0);
    expect(el("ssh-progress").textContent).toContain("nothing was sent");
  });
  test("a token in the principal is cleared", () => {
    fill("web-1");
    type("ssh-principal", "ghp_" + "A1b2C3d4".repeat(4));
    expect(el<HTMLInputElement>("ssh-principal").value).toBe("");
  });
  test("Enter in a field reviews; nothing else submits", () => {
    fill("web-1");
    el("ssh-name").dispatchEvent(new KeyboardEvent("keydown", { key: "Enter", bubbles: true }));
    expect(fake.reviews).toHaveLength(1);
    expect(doc.querySelector("form")).toBeNull();
    expect(doc.querySelector("#register [name]")).toBeNull();
  });
  test("nothing is kept in storage", () => {
    fill("web-1");
    void page.review();
    expect(localStorage.length + sessionStorage.length).toBe(0);
  });
});
