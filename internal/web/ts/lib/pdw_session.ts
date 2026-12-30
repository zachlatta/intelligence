// This browser's sign-in to PDW (scope review), and its calls to PDW's /mcp. It is kept in this origin's
// localStorage, so all tabs and windows of the browser share one. Nothing here goes to this site's own server,
// and no error carries anything of the sign-in or of what PDW answered about a request.
//
// A renewal runs in one window at a time (a Web Lock), within MAX_SENDS. Another window can sign out, or in,
// while it waits for PDW: so after each answer it looks at what is stored now, and changes only what it began
// with. EPOCH is new after each sign-out, and what was stored under another is not used.

const CLIENT = "pdw-review-page";
const TOKENS = "pdw-review:tokens";
const EPOCH = "pdw-review:epoch";
const SIGNING_IN = "pdw-review:signing-in";
const CHANGED = "pdw-review:changed";
const LOCK = "pdw-review";
const RETURN_PATH = "/app-signin/pdw";
const TIMEOUT_MS = 20_000;
const MAX_SENDS = 2;

/** sent: counts towards MAX_SENDS, for all windows; stored before each try. */
interface Tokens { origin: string; access: string; refresh: string; sent: number; epoch: string }
/** at: how many pages the window's history had when it left, 0 for not known. */
interface SigningIn { origin: string; verifier: string; state: string; next: string; at: number; epoch: string }

/** signed-out: the reader has to sign in. later: PDW cannot answer now. refused: it will not help to ask again. */
export type PDWTrouble = "signed-out" | "later" | "refused";

export class PDWError extends Error {
  constructor(readonly trouble: PDWTrouble, message: string) {
    super(message);
    this.name = "PDWError";
  }
}

const base64url = (bytes: Uint8Array): string =>
  btoa(String.fromCharCode(...bytes)).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
const random = (): string => base64url(crypto.getRandomValues(new Uint8Array(32)));

const epochNow = (): string => localStorage.getItem(EPOCH) ?? "";

/** readTokens gives the sign-in there is now, null for none. What was stored under another EPOCH is removed. */
function readTokens(origin: string): Tokens | null {
  try {
    const t = JSON.parse(localStorage.getItem(TOKENS) ?? "null") as Partial<Tokens> | null;
    if (!t || t.origin !== origin || typeof t.access !== "string" || typeof t.refresh !== "string" || !t.refresh || typeof t.sent !== "number" || typeof t.epoch !== "string") return null;
    if (t.epoch === epochNow()) return t as Tokens;
    localStorage.removeItem(TOKENS);
  } catch { /* unreadable is signed out */ }
  return null;
}

function writeTokens(t: Tokens): void {
  try {
    localStorage.setItem(TOKENS, JSON.stringify(t));
  } catch {
    throw new PDWError("refused", "This browser could not keep the PDW sign-in.");
  }
}

/** dropTokens removes what is stored, and tells this window; the storage event is only for the others. */
function dropTokens(): void {
  try {
    localStorage.removeItem(TOKENS);
  } catch { /* there was none */ }
  window.dispatchEvent(new Event(CHANGED));
}

/** forgetPDWSignIn removes the sign-in from this browser, for every window. Signing out here calls it. */
export function forgetPDWSignIn(): void {
  try {
    if (localStorage.getItem(EPOCH) !== null) {
      localStorage.removeItem(EPOCH); // so that a full storage has room
      localStorage.setItem(EPOCH, random());
    }
  } catch { /* then there is no EPOCH, which fits no sign-in */ }
  dropTokens();
}

export const signedInToPDW = (origin: string): boolean => readTokens(origin) !== null;

/** onPDWSignIn calls f when this or another window may have signed in or out. */
export function onPDWSignIn(f: () => void): () => void {
  const heard = (e: Event): void => {
    if (e.type !== "storage" || [TOKENS, EPOCH, null].includes((e as StorageEvent).key)) f();
  };
  const events = ["storage", "pageshow", CHANGED];
  for (const e of events) window.addEventListener(e, heard);
  return () => { for (const e of events) window.removeEventListener(e, heard); };
}

/** Whether a sign-in begun here can come back here: not in an Android app from before it could. */
export const canSignInToPDW = (): boolean => !/\bIntelligenceAndroid\//.test(navigator.userAgent) || window.IntelligenceSignIn !== undefined;

async function tellApp(origin: string): Promise<void> {
  const app = window.IntelligenceSignIn; // it keeps PDW's sign-in page, and no other site's, in its own window
  if (!app) return;
  const heard = await new Promise<unknown>((done) => {
    const late = setTimeout(done, 3000);
    app.onmessage = (e) => { clearTimeout(late); done(e.data); };
    app.postMessage(origin);
  });
  if (heard !== origin) throw new PDWError("refused", "The app would not open PDW's sign-in.");
}

/** startPDWSignIn leaves for PDW's sign-in page, which returns to RETURN_PATH; next is where to go then. */
export async function startPDWSignIn(origin: string, next: string): Promise<void> {
  const s: SigningIn = { origin, verifier: random(), state: random(), next, at: 0, epoch: "" };
  const digest = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(s.verifier));
  await tellApp(origin);
  // An entry of its own, last in the history, that PDW's page then takes: so the way back can be counted.
  window.history.pushState(window.history.state, "");
  s.at = window.history.length;
  try {
    if (!epochNow()) localStorage.setItem(EPOCH, random());
    s.epoch = epochNow();
    sessionStorage.setItem(SIGNING_IN, JSON.stringify(s));
  } catch {
    throw new PDWError("refused", "This browser keeps nothing for this site, so it cannot sign in to PDW.");
  }
  location.replace(`${origin}/oauth/authorize?${new URLSearchParams({
    client_id: CLIENT, redirect_uri: location.origin + RETURN_PATH, response_type: "code", scope: "review",
    code_challenge: base64url(new Uint8Array(digest)), code_challenge_method: "S256", state: s.state,
  }).toString()}`);
}

/**
 * finishPDWSignIn trades the code PDW returned with (query) for tokens. It gives the page of this site to go on
 * to, and how many steps back in the history that is, 0 when that is not known. Only the window that began the
 * sign-in has its state and verifier.
 */
export async function finishPDWSignIn(origin: string, query: string): Promise<{ next: string; back: number }> {
  const got = new URLSearchParams(query);
  let s: Partial<SigningIn> | null = null;
  try {
    s = JSON.parse(sessionStorage.getItem(SIGNING_IN) ?? "null") as Partial<SigningIn> | null;
  } catch { /* as if there were none */ }
  const [code, state] = [got.getAll("code"), got.getAll("state")];
  if (!s || s.origin !== origin || !s.state || !s.verifier || code.length !== 1 || !code[0] || state.length !== 1 || state[0] !== s.state) {
    throw new PDWError("signed-out", "It was not started in this window, or was finished before.");
  }
  sessionStorage.removeItem(SIGNING_IN);
  const form = { grant_type: "authorization_code", code: code[0], redirect_uri: location.origin + RETURN_PATH, code_verifier: s.verifier };
  const epoch = s.epoch ?? "";
  const stillWanted = (): void => {
    if (!epoch || epochNow() !== epoch) throw new PDWError("signed-out", "You signed out here meanwhile.");
  };
  await withLock(async () => {
    for (let i = 1; ; i++) {
      stillWanted();
      const answer = await ask(origin, form);
      stillWanted();
      if (typeof answer === "object") return writeTokens({ origin, ...answer, sent: 0, epoch });
      if (answer === "ended") throw new PDWError("signed-out", "PDW did not take the code.");
      if (i === (answer === "busy" ? 4 : MAX_SENDS)) throw new PDWError("later", "PDW did not answer.");
      await new Promise((r) => setTimeout(r, answer === "busy" ? 5000 : 500));
    }
  });
  const steps = s.at && window.history.length < 50 ? window.history.length - s.at + 1 : 0; // a browser keeps 50 entries, and then drops the first
  return { next: ownPage(s.next), back: Math.max(0, steps) };
}

/** ownPage is a page of this site that raw names, or the chats. */
function ownPage(raw: unknown): string {
  try {
    const u = new URL(typeof raw === "string" ? raw : "", location.origin);
    if (typeof raw === "string" && raw.startsWith("/") && u.origin === location.origin && u.pathname !== RETURN_PATH) return u.pathname + u.search + u.hash;
  } catch { /* no address */ }
  return "/bots";
}

function withLock<T>(f: () => Promise<T>): Promise<T> {
  if (!navigator.locks) return Promise.reject(new PDWError("refused", "This browser cannot share a PDW sign-in between its windows."));
  // Not for ever: a window that the system has frozen can hold it.
  return navigator.locks.request(LOCK, { signal: AbortSignal.timeout(3 * TIMEOUT_MS) }, f).catch((err: unknown) => {
    throw err instanceof PDWError ? err : new PDWError("later", "Another window is busy with the PDW sign-in.");
  }) as Promise<T>;
}

/**
 * ask sends one request to PDW's token address. It gives the answer, or ended (the reader has to sign in), busy
 * (PDW says to come back later) or lost (no answer that can be read).
 */
async function ask(origin: string, form: Record<string, string>): Promise<Pick<Tokens, "access" | "refresh"> | "ended" | "busy" | "lost"> {
  let answer: Response;
  let body: { error?: unknown; access_token?: unknown; refresh_token?: unknown };
  try {
    answer = await fetch(`${origin}/oauth/token`, {
      method: "POST", credentials: "omit", cache: "no-store", redirect: "error", referrerPolicy: "no-referrer", signal: AbortSignal.timeout(TIMEOUT_MS),
      body: new URLSearchParams({ client_id: CLIENT, ...form }),
    });
    body = ((await answer.json()) ?? {}) as typeof body;
  } catch {
    return "lost";
  }
  if (answer.ok && typeof body.access_token === "string" && body.access_token && typeof body.refresh_token === "string" && body.refresh_token) {
    return { access: body.access_token, refresh: body.refresh_token };
  }
  if (answer.status === 503 && body.error === "temporarily_unavailable") return "busy";
  if (answer.status === 400 && body.error === "invalid_grant") return "ended";
  if (answer.status >= 400 && answer.status < 500) throw new PDWError("refused", `PDW refused this page (${answer.status}).`);
  return "lost";
}

/** renew gives an access token other than refused. */
function renew(origin: string, refused: string): Promise<string> {
  return withLock(async () => {
    const t = readTokens(origin);
    if (!t) throw new PDWError("signed-out", "Not signed in to PDW.");
    if (t.access !== refused) return t.access; // another window has renewed it
    const over = (): PDWError => {
      dropTokens();
      return new PDWError("signed-out", "The PDW sign-in has ended.");
    };
    if (t.sent >= MAX_SENDS) throw over();
    writeTokens({ ...t, sent: t.sent + 1 });
    let answer: Awaited<ReturnType<typeof ask>> | PDWError;
    try {
      answer = await ask(origin, { grant_type: "refresh_token", refresh_token: t.refresh });
    } catch (err) { // looked at below, with the other answers
      if (!(err instanceof PDWError)) throw err;
      answer = err;
    }
    // Nothing below waits, so what is stored now is what is written over or dropped.
    const now = readTokens(origin);
    if (!now) throw new PDWError("signed-out", "Not signed in to PDW."); // signed out here meanwhile
    if (now.refresh !== t.refresh) return now.access; // signed in anew meanwhile: the answer is about the old sign-in
    if (answer === "ended" || answer === "lost" && t.sent + 1 >= MAX_SENDS) throw over();
    if (answer === "busy" || answer instanceof PDWError) writeTokens(t);
    if (answer instanceof PDWError) throw answer;
    if (typeof answer === "string") throw new PDWError("later", "PDW cannot renew the sign-in now.");
    try {
      writeTokens({ ...t, ...answer, sent: 0 }); // before anything uses it
    } catch (err) {
      dropTokens(); // what is stored is out of date
      throw err;
    }
    return answer.access;
  });
}

/** callPDW makes one MCP request to PDW as the person signed in here, and gives its result. */
export async function callPDW(origin: string, method: string, params: Record<string, unknown>): Promise<Record<string, unknown>> {
  const send = async (access: string): Promise<Response> => {
    try {
      return await fetch(`${origin}/mcp`, {
        method: "POST", credentials: "omit", cache: "no-store", redirect: "error", referrerPolicy: "no-referrer", signal: AbortSignal.timeout(TIMEOUT_MS),
        headers: { Authorization: `Bearer ${access}`, "Content-Type": "application/json", Accept: "application/json, text/event-stream", "MCP-Protocol-Version": "2025-06-18" },
        body: JSON.stringify({ jsonrpc: "2.0", id: 1, method, params }),
      });
    } catch {
      throw new PDWError("later", "PDW cannot be reached.");
    }
  };
  let access = readTokens(origin)?.access;
  if (access === undefined) throw new PDWError("signed-out", "Not signed in to PDW.");
  let answer = await send(access);
  if (answer.status === 401) {
    access = await renew(origin, access);
    answer = await send(access);
    if (answer.status === 401) {
      // Only what this request used is removed: another window may have stored something newer.
      if (readTokens(origin)?.access === access) dropTokens();
      throw new PDWError("signed-out", "The PDW sign-in has ended.");
    }
  }
  if (answer.status >= 500 || answer.status === 429) throw new PDWError("later", "PDW cannot answer now.");
  if (!answer.ok) throw new PDWError("refused", `PDW refused this page (${answer.status}).`);
  let body: { result?: unknown } | null;
  try {
    body = (await answer.json()) as { result?: unknown } | null;
  } catch {
    throw new PDWError("later", "PDW's answer did not arrive whole.");
  }
  if (typeof body?.result !== "object" || body.result === null) throw new PDWError("refused", "PDW refused the request.");
  return body.result as Record<string, unknown>;
}
