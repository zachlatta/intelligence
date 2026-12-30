import { createHash } from "node:crypto";
import { afterEach, beforeEach, expect, test } from "bun:test";
import { callPDW, canSignInToPDW, finishPDWSignIn, forgetPDWSignIn, PDWError, signedInToPDW, startPDWSignIn } from "./lib/pdw_session.ts";
import { installDom, type DomEnv } from "./testutil/dom.ts";

const PDW = "https://pdw.example.com";
const TOKENS = "pdw-review:tokens";
const EPOCH = "pdw-review:epoch";
const BACK = "https://example.com/app-signin/pdw";

/** A stand-in for PDW's token and MCP addresses. */
class FakePDW {
  access = "access-0";
  refresh = "refresh-0";
  ended = false;
  code = "code-1";
  n = 0;
  asked: string[] = [];
  /** What the next requests get instead, by path: an answer, or none ("lost" on the way back, "away" on the way there). */
  wrong: Record<string, ("lost" | "away" | Response)[]> = { "/mcp": [], "/oauth/token": [] };

  fetch = async (url: string, init: RequestInit): Promise<Response> => {
    const path = url.slice(PDW.length);
    const wrong = this.wrong[path]?.shift();
    const form = init.body instanceof URLSearchParams ? init.body : null;
    this.asked.push(form ? `${form.get("grant_type")} ${form.get("refresh_token") ?? form.get("code")}` : `mcp ${new Headers(init.headers).get("Authorization")?.slice(7)}`);
    expect(init.credentials).toBe("omit");
    if (wrong === "away") throw new TypeError("Failed to fetch");
    if (wrong instanceof Response) return wrong;
    const answer = form ? this.token(form) : this.mcp(new Headers(init.headers).get("Authorization") ?? "");
    if (wrong === "lost") throw new TypeError("Failed to fetch");
    return answer;
  };
  private token(form: URLSearchParams): Response {
    if (form.get("client_id") !== "pdw-review-page") return json(400, { error: "invalid_grant" });
    const given = form.get("refresh_token") ?? form.get("code");
    const live = form.has("code") ? this.code : this.refresh;
    if (this.ended || given !== live) {
      this.ended = true;
      return json(400, { error: "invalid_grant" });
    }
    this.code = "";
    this.n++;
    [this.access, this.refresh] = [`access-${this.n}`, `refresh-${this.n}`];
    return json(200, { access_token: this.access, refresh_token: this.refresh, token_type: "Bearer", scope: "review" });
  }
  private mcp(auth: string): Response {
    if (this.ended || auth !== `Bearer ${this.access}`) return json(401, { error: "invalid_token" });
    return json(200, { jsonrpc: "2.0", id: 1, result: { ok: this.access } });
  }
}
const json = (status: number, body: unknown): Response => new Response(JSON.stringify(body), { status });

let dom: DomEnv;
let pdw: FakePDW;
let busy: Promise<unknown>;
const realFetch = globalThis.fetch;
const realTimer = globalThis.setTimeout;

beforeEach(() => {
  dom = installDom({ url: "https://example.com/bots/chief" });
  pdw = new FakePDW();
  globalThis.fetch = pdw.fetch as unknown as typeof fetch;
  busy = Promise.resolve();
  // one lock for the whole browser, held until what it was given is done
  Object.defineProperty(navigator, "locks", { configurable: true, value: { request: (_: string, _o: LockOptions, f: () => Promise<unknown>) => {
    const run = busy.then(f);
    busy = run.catch(() => {});
    return run;
  } } });
});
afterEach(async () => {
  globalThis.fetch = realFetch;
  globalThis.setTimeout = realTimer;
  await dom.cleanup();
});

const signIn = (access = "access-0", refresh = "refresh-0"): void => localStorage.setItem(TOKENS, JSON.stringify({ origin: PDW, access, refresh, sent: 0, epoch: localStorage.getItem(EPOCH) ?? "" }));
const keeps = (): unknown[] => [kept()?.access, kept()?.refresh, kept()?.sent];
const kept = (): { access: string; refresh: string; sent: number } | null => JSON.parse(localStorage.getItem(TOKENS) ?? "null");
const call = (): Promise<unknown> => callPDW(PDW, "tools/list", {});
const trouble = (p: Promise<unknown>): Promise<string> => p.then(() => "none", (e: unknown) => (e instanceof PDWError ? e.trouble : `not a PDWError: ${String(e)}`));
const hurry = (): void => { globalThis.setTimeout = ((f: () => void) => realTimer(f, 0)) as typeof setTimeout; };

test("signed in, PDW is asked; without a sign-in nothing is asked", async () => {
  expect(await trouble(call())).toBe("signed-out");
  expect(pdw.asked).toEqual([]);
  signIn();
  expect(await call()).toEqual({ ok: "access-0" });
  expect(pdw.asked).toEqual(["mcp access-0"]);
});

test("a request that PDW refuses renews the sign-in, stores it and asks again", async () => {
  signIn("old");
  const before: unknown[] = [];
  globalThis.fetch = (async (url: string, init: RequestInit) => {
    before.push(kept()?.access);
    return pdw.fetch(url, init);
  }) as unknown as typeof fetch;
  expect(await call()).toEqual({ ok: "access-1" });
  expect(pdw.asked).toEqual(["mcp old", "refresh_token refresh-0", "mcp access-1"]);
  expect(before).toEqual(["old", "old", "access-1"]);
  expect(keeps()).toEqual(["access-1", "refresh-1", 0]);
});

test("windows that need a renewal at the same time share one", async () => {
  signIn("old");
  expect(await Promise.all([call(), call(), call()])).toEqual([{ ok: "access-1" }, { ok: "access-1" }, { ok: "access-1" }]);
  expect(pdw.asked.filter((a) => a.startsWith("refresh"))).toEqual(["refresh_token refresh-0"]);
});

test("renewals that get no answer end in signed out, and then nothing is asked", async () => {
  signIn("old");
  pdw.wrong["/oauth/token"] = ["lost"];
  expect(await trouble(call())).toBe("later");
  expect(keeps()).toEqual(["old", "refresh-0", 1]); // for all windows
  expect(await trouble(call())).toBe("signed-out");
  expect([kept(), signedInToPDW(PDW)]).toEqual([null, false]);
  const asked = pdw.asked.length;
  expect(await trouble(call())).toBe("signed-out");
  expect(pdw.asked.length).toBe(asked); // no loop
  expect(pdw.asked.filter((a) => a.startsWith("refresh")).length).toBe(2);
});

test("a renewal can follow one that got no answer, within MAX_SENDS", async () => {
  signIn("old");
  pdw.wrong["/oauth/token"] = ["away"];
  expect(await trouble(call())).toBe("later");
  expect(await call()).toEqual({ ok: "access-1" });
  signIn("old", "refresh-1");
  pdw.wrong["/oauth/token"] = ["away", new Response("<html>bad gateway", { status: 502 }), "away"];
  expect([await trouble(call()), await trouble(call()), await trouble(call())]).toEqual(["later", "signed-out", "signed-out"]);
  expect(pdw.wrong["/oauth/token"]?.length).toBe(1);
});

test("a window that closes in the middle of a renewal leaves it to the next one", async () => {
  signIn("old");
  const real = globalThis.fetch;
  globalThis.fetch = ((url: string, init: RequestInit) => (url.endsWith("/token") ? new Promise(() => {}) : pdw.fetch(url, init))) as unknown as typeof fetch;
  void call();
  await new Promise((r) => realTimer(r, 5));
  busy = Promise.resolve(); // the browser gives the lock of a closed window to the next
  globalThis.fetch = real;
  expect(kept()?.sent).toBe(1);
  expect(await call()).toEqual({ ok: "access-1" });
});

test("while PDW cannot be reached nothing is renewed, however often it is tried", async () => {
  signIn("old");
  pdw.wrong["/mcp"] = Array.from({ length: 5 }, () => "away" as const);
  for (let i = 0; i < 5; i++) expect(await trouble(call())).toBe("later");
  expect(keeps()).toEqual(["old", "refresh-0", 0]);
  expect(await call()).toEqual({ ok: "access-1" });
});

test("each error answer has its own outcome", async () => {
  const at = async (path: string, answer: Response): Promise<[string, boolean, number | undefined]> => {
    pdw = new FakePDW();
    globalThis.fetch = pdw.fetch as unknown as typeof fetch;
    signIn(path === "/mcp" ? "access-0" : "old");
    pdw.wrong[path] = [answer];
    return [await trouble(call()), signedInToPDW(PDW), kept()?.sent];
  };
  const unavailable = (): Response => json(503, { error: "temporarily_unavailable" });
  expect(await at("/mcp", unavailable())).toEqual(["later", true, 0]);
  expect(await at("/mcp", new Response("Forbidden", { status: 403 }))).toEqual(["refused", true, 0]);
  expect(await at("/mcp", json(200, { error: { code: -32602, message: "private words" } }))).toEqual(["refused", true, 0]);
  expect(await at("/oauth/token", unavailable())).toEqual(["later", true, 0]);
  expect(await at("/oauth/token", json(400, { error: "invalid_grant" }))).toEqual(["signed-out", false, undefined]);
  expect(await at("/oauth/token", json(400, { error: "invalid_scope" }))).toEqual(["refused", true, 0]);
  expect(await at("/oauth/token", json(403, { error: "invalid_request" }))).toEqual(["refused", true, 0]);
});

test("a request refused again after a renewal ends in signed out", async () => {
  signIn("old");
  pdw.wrong["/mcp"] = [json(401, {}), json(401, {})];
  expect(await trouble(call())).toBe("signed-out");
  expect([signedInToPDW(PDW), pdw.asked]).toEqual([false, ["mcp old", "refresh_token refresh-0", "mcp access-1"]]);
});

test("what is kept is not trusted: broken, of another PDW, or gone in the middle", async () => {
  for (const raw of ["{", "null", "[]", '{"access":"a"}', JSON.stringify({ origin: "https://other.example.com", access: "a", refresh: "r", sent: 0 })]) {
    localStorage.setItem(TOKENS, raw);
    expect(signedInToPDW(PDW)).toBe(false);
  }
  signIn("old");
  const real = pdw.fetch;
  globalThis.fetch = (async (url: string, init: RequestInit) => {
    const answer = await real(url, init);
    if (url.endsWith("/token")) forgetPDWSignIn(); // signed out here meanwhile
    return answer;
  }) as unknown as typeof fetch;
  expect(await trouble(call())).toBe("signed-out");
  expect(kept()).toBeNull();
});

test("full storage: no renewal begins, and one that cannot be stored ends in signed out", async () => {
  signIn("old");
  const real = localStorage;
  const full = (writes: number): unknown => Object.defineProperty(globalThis, "localStorage", { configurable: true, writable: true, value: {
    getItem: (k: string) => real.getItem(k), removeItem: (k: string) => real.removeItem(k),
    setItem: (k: string, v: string) => { if (writes-- <= 0) throw new Error("QuotaExceededError"); real.setItem(k, v); },
  } });
  try {
    full(0);
    expect(await trouble(call())).toBe("refused");
    expect(pdw.asked).toEqual(["mcp old"]);
    full(1);
    expect(await trouble(call())).toBe("refused");
    expect(kept()).toBeNull();
  } finally {
    Object.defineProperty(globalThis, "localStorage", { configurable: true, writable: true, value: real });
  }
});

test("without Web Locks nothing is renewed or signed in", async () => {
  Object.defineProperty(navigator, "locks", { configurable: true, value: undefined });
  signIn("old");
  expect(await trouble(call())).toBe("refused");
  expect(pdw.asked).toEqual(["mcp old"]);
});

test("a window that never gives the lock back does not hold the others for ever", async () => {
  Object.defineProperty(navigator, "locks", { configurable: true, value: { request: (_: string, o: LockOptions) =>
    new Promise((_done, fail) => { expect(o.signal instanceof AbortSignal).toBe(true); fail(new DOMException("timed out", "TimeoutError")); }) } });
  signIn("old");
  expect(await trouble(call())).toBe("later");
  expect(keeps()).toEqual(["old", "refresh-0", 0]);
});

/** begin starts a sign-in and gives the address it went to. */
async function begin(next = "/bots/chief?thread=t"): Promise<URL> {
  let to = "";
  const real = location.replace;
  Object.defineProperty(location, "replace", { configurable: true, value: (u: string) => { to = u; } });
  try {
    await startPDWSignIn(PDW, next);
  } finally {
    Object.defineProperty(location, "replace", { configurable: true, value: real });
  }
  return new URL(to);
}

test("a sign-in asks PDW for just the review scope, with PKCE, and its answer signs this browser in once", async () => {
  const to = await begin();
  const q = to.searchParams;
  expect(to.origin + to.pathname).toBe(`${PDW}/oauth/authorize`);
  expect([...q.keys()].sort()).toEqual(["client_id", "code_challenge", "code_challenge_method", "redirect_uri", "response_type", "scope", "state"]);
  expect([q.get("client_id"), q.get("scope"), q.get("redirect_uri"), q.get("code_challenge_method"), q.get("response_type")]).toEqual(["pdw-review-page", "review", BACK, "S256", "code"]);
  expect(q.get("code_challenge")).toMatch(/^[\w-]{43}$/);
  const { verifier } = JSON.parse(sessionStorage.getItem("pdw-review:signing-in") ?? "{}") as { verifier: string };
  expect(createHash("sha256").update(verifier).digest("base64url")).toBe(q.get("code_challenge") ?? "");
  let sent = new URLSearchParams();
  globalThis.fetch = (async (url: string, init: RequestInit) => { sent = init.body as URLSearchParams; return pdw.fetch(url, init); }) as unknown as typeof fetch;
  const answer = `?code=code-1&state=${q.get("state")}`;
  expect((await finishPDWSignIn(PDW, answer)).next).toBe("/bots/chief?thread=t");
  expect([sent.get("code_verifier"), sent.get("redirect_uri"), sent.has("scope")]).toEqual([verifier, BACK, false]);
  expect([signedInToPDW(PDW), sessionStorage.length]).toEqual([true, 0]);
  // a reload, or the same answer again
  const asked = pdw.asked.length;
  expect(await trouble(finishPDWSignIn(PDW, answer))).toBe("signed-out");
  expect([pdw.asked.length, signedInToPDW(PDW)]).toEqual([asked, true]);
});

test("another site can neither begin nor finish a sign-in here", async () => {
  expect(await trouble(finishPDWSignIn(PDW, "?code=code-1&state=made-up"))).toBe("signed-out"); // none was begun in this window
  const state = (await begin()).searchParams.get("state") ?? "";
  for (const q of ["", "?code=code-1", `?state=${state}`, "?code=code-1&state=", "?code=code-1&state=made-up", `?code=code-1&state=x&state=${state}`, `?code=evil&code=code-1&state=${state}`]) {
    expect(await trouble(finishPDWSignIn(PDW, q))).toBe("signed-out");
  }
  expect(pdw.asked).toEqual([]);
  expect((await finishPDWSignIn(PDW, `?code=code-1&state=${state}`)).next).toBe("/bots/chief?thread=t"); // the real one still counts
});

test("a sign-in begun twice in one window: only the later one's answer counts", async () => {
  const first = (await begin()).searchParams.get("state");
  const second = (await begin()).searchParams.get("state");
  expect(first).not.toBe(second);
  expect(await trouble(finishPDWSignIn(PDW, `?code=code-1&state=${first}`))).toBe("signed-out");
  expect(await trouble(finishPDWSignIn(PDW, `?code=code-1&state=${second}`))).toBe("none");
});

test("the way on is always a page of this site", async () => {
  for (const [next, want] of [["/bots/chief#x", "/bots/chief#x"], ["https://evil.example/", "/bots"], ["//evil.example/", "/bots"], ["/\\evil.example/", "/bots"], ["javascript:alert(1)", "/bots"], ["", "/bots"], ["/app-signin/pdw?code=x", "/bots"]] as const) {
    pdw = new FakePDW();
    globalThis.fetch = pdw.fetch as unknown as typeof fetch;
    const state = (await begin(next)).searchParams.get("state");
    expect((await finishPDWSignIn(PDW, `?code=code-1&state=${state}`)).next).toBe(want);
  }
});

test("finishing a sign-in waits while PDW is busy, and gives up when PDW does not answer", async () => {
  hurry();
  let state = (await begin()).searchParams.get("state");
  pdw.wrong["/oauth/token"] = [json(503, { error: "temporarily_unavailable" }), json(503, { error: "temporarily_unavailable" })];
  expect(await trouble(finishPDWSignIn(PDW, `?code=code-1&state=${state}`))).toBe("none");
  expect(pdw.asked.length).toBe(3);
  localStorage.clear();
  pdw = new FakePDW();
  globalThis.fetch = pdw.fetch as unknown as typeof fetch;
  state = (await begin()).searchParams.get("state");
  pdw.wrong["/oauth/token"] = ["away", "away", "away"];
  expect(await trouble(finishPDWSignIn(PDW, `?code=code-1&state=${state}`))).toBe("later");
  expect([pdw.asked.length, signedInToPDW(PDW)]).toEqual([2, false]);
});

test("in the Android app a sign-in begins once the app says it will keep PDW's page, and not in an app too old for it", async () => {
  Object.defineProperty(navigator, "userAgent", { configurable: true, value: "Example IntelligenceAndroid/1.0" });
  expect(canSignInToPDW()).toBe(false);
  const said: string[] = [];
  const app = { onmessage: null as ((e: MessageEvent) => void) | null, postMessage(o: string) { said.push(o); queueMicrotask(() => app.onmessage?.({ data: o } as MessageEvent)); } };
  window.IntelligenceSignIn = app;
  try {
    expect(canSignInToPDW()).toBe(true);
    expect((await begin()).origin).toBe(PDW);
    expect(said).toEqual([PDW]);
    app.postMessage = () => queueMicrotask(() => app.onmessage?.({ data: "" } as MessageEvent));
    expect(await trouble(begin())).toBe("refused");
  } finally {
    delete window.IntelligenceSignIn;
  }
});

/** meanwhile has something happen in another window while PDW answers a request for tokens with answer (or not at all). */
function meanwhile(happens: () => void, answer: () => Response): void {
  globalThis.fetch = (async (url: string, init: RequestInit) => {
    if (!url.endsWith("/oauth/token")) return pdw.fetch(url, init);
    happens();
    return answer();
  }) as unknown as typeof fetch;
}
const ANSWERS: Record<string, () => Response> = {
  "renews it": () => json(200, { access_token: "access-9", refresh_token: "refresh-9" }),
  "is busy": () => json(503, { error: "temporarily_unavailable" }),
  "refuses the page": () => json(403, { error: "invalid_request" }),
  "has ended it": () => json(400, { error: "invalid_grant" }),
  "is not heard": () => { throw new TypeError("Failed to fetch"); },
};
const raw = (): string | null => localStorage.getItem(TOKENS);

for (const [what, answer] of Object.entries(ANSWERS)) {
  test(`signed out in another window while PDW ${what}: this browser stays signed out`, async () => {
    signIn("old");
    meanwhile(forgetPDWSignIn, answer);
    expect(await trouble(call())).toBe("signed-out");
    expect([raw(), signedInToPDW(PDW)]).toEqual([null, false]);
  });

  test(`signed in anew in another window while PDW ${what}: the new sign-in stays, and serves this window`, async () => {
    signIn("old");
    pdw.access = "newer";
    meanwhile(() => signIn("newer", "newer-refresh"), answer);
    expect(await call()).toEqual({ ok: "newer" });
    expect(keeps()).toEqual(["newer", "newer-refresh", 0]);
  });
}

test("an older renewal that gets no answer leaves a new sign-in alone", async () => {
  localStorage.setItem(TOKENS, JSON.stringify({ origin: PDW, access: "old", refresh: "refresh-0", sent: 1, epoch: "" }));
  pdw.access = "newer";
  meanwhile(() => signIn("newer", "newer-refresh"), ANSWERS["is not heard"] as () => Response);
  expect(await call()).toEqual({ ok: "newer" });
  expect(keeps()).toEqual(["newer", "newer-refresh", 0]);
});

test("a refused request leaves a sign-in that came after it alone", async () => {
  signIn("old");
  globalThis.fetch = (async (url: string, init: RequestInit) => {
    const answer = await pdw.fetch(url, init);
    if (new Headers(init.headers).get("Authorization") !== "Bearer access-1") return answer;
    signIn("newer", "newer-refresh");
    return json(401, {});
  }) as unknown as typeof fetch;
  expect(await trouble(call())).toBe("signed-out");
  expect(keeps()).toEqual(["newer", "newer-refresh", 0]);
});

test("signed out while the sign-in is under way: at PDW, or while the code is traded, nothing is kept", async () => {
  // at PDW: the code is not even sent
  let state = (await begin()).searchParams.get("state");
  forgetPDWSignIn();
  expect(await trouble(finishPDWSignIn(PDW, `?code=code-1&state=${state}`))).toBe("signed-out");
  expect([raw(), pdw.asked]).toEqual([null, []]);
  // while PDW trades it, or between two tries
  hurry();
  for (const first of [[], [ANSWERS["is busy"]], [ANSWERS["is not heard"]]]) {
    state = (await begin()).searchParams.get("state");
    const answers = [...first, ANSWERS["renews it"]] as (() => Response)[];
    meanwhile(forgetPDWSignIn, () => (answers.shift() as () => Response)());
    expect(await trouble(finishPDWSignIn(PDW, `?code=code-1&state=${state}`))).toBe("signed-out");
    expect([raw(), signedInToPDW(PDW)]).toEqual([null, false]);
  }
});

test("an ended sign-in, in this window or another, does not stop the new one that is under way", async () => {
  signIn("old");
  const state = (await begin()).searchParams.get("state");
  meanwhile(() => {}, ANSWERS["has ended it"] as () => Response);
  expect(await trouble(call())).toBe("signed-out");
  globalThis.fetch = pdw.fetch as unknown as typeof fetch;
  expect(await trouble(finishPDWSignIn(PDW, `?code=code-1&state=${state}`))).toBe("none");
  expect(signedInToPDW(PDW)).toBe(true);
});

test("what a window stores just after a sign-out it has not seen yet is not used, and goes", () => {
  localStorage.setItem(EPOCH, "first");
  signIn("old");
  forgetPDWSignIn();
  // Each window has its own copy of the storage for a moment: the write comes last, with what was there before.
  localStorage.setItem(TOKENS, JSON.stringify({ origin: PDW, access: "old", refresh: "refresh-0", sent: 1, epoch: "first" }));
  expect(signedInToPDW(PDW)).toBe(false);
  expect(raw()).toBeNull();
});

test("where nobody ever signed in to PDW, forgetting leaves nothing behind", () => {
  forgetPDWSignIn();
  expect(localStorage.length).toBe(0);
});
