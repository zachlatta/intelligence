// A PDW request under a message: PDW's own review app, which this browser reads from PDW with its own
// sign-in there (lib/pdw_session.ts). Signed out, or with PDW away, it is the link and one button.

import { useEffect, useLayoutEffect, useRef, useState, type ReactNode } from "react";
import type { BotStreamCard } from "../api/types.gen";
import { mountMCPAppCard } from "../bots/mcp_host";
import { callPDW, canSignInToPDW, onPDWSignIn, PDWError, signedInToPDW, startPDWSignIn } from "../lib/pdw_session";

const REVIEW_APP = "ui://pdw/mutation-review";
/** The tools that PDW's app may call here. */
const APP_TOOLS = new Set(["mutation_review_status"]);
/** How long the app's HTML serves the cards that come after it, and how long a card waits to try PDW again. */
const APP_MS = 10 * 60_000;
const AGAIN_MS = 30_000;

export const isPDWCard = (c: BotStreamCard): boolean => c.server === "pdw";

const requestOf = (card: BotStreamCard): string => {
  const id = card.structuredContent?.request_id;
  return card.resourceUri === REVIEW_APP && typeof id === "string" && /^[\w-]{1,100}$/.test(id) ? id : "";
};

/** The app itself, the same for every request. */
let app: { origin: string; at: number; html: Promise<string> } | null = null;
function readApp(origin: string): Promise<string> {
  if (app?.origin === origin && Date.now() - app.at < APP_MS) return app.html;
  const html = callPDW(origin, "resources/read", { uri: REVIEW_APP }).then((r) => {
    const text = (r.contents as { text?: unknown }[] | undefined)?.[0]?.text;
    if (typeof text !== "string" || !text) throw new PDWError("refused", "PDW sent no review app.");
    return text;
  });
  const mine = app = { origin, at: Date.now(), html };
  html.catch(() => { if (app === mine) app = null; });
  return html;
}

/** The app shows only in a page with the strict policy: one kept from before the setting was on has none. */
const policyAllows = (origin: string): boolean =>
  document.querySelector<HTMLMetaElement>('meta[http-equiv="Content-Security-Policy"]')?.content.split(/[ ;]+/).includes(origin) ?? false;

export function PDWCard({ card, origin }: { card: BotStreamCard; origin: string }): ReactNode {
  const request = requestOf(card);
  const strict = policyAllows(origin);
  const [signedIn, setSignedIn] = useState(() => signedInToPDW(origin));
  const [state, setState] = useState<"loading" | "shown" | "failed">("loading");
  const [trouble, setTrouble] = useState("");
  const [tries, setTries] = useState(0);
  const host = useRef<HTMLDivElement>(null);
  const cardRef = useRef(card);
  const live = request !== "" && strict && signedIn;
  useEffect(() => onPDWSignIn(() => setSignedIn(signedInToPDW(origin))), [origin]);
  useLayoutEffect(() => {
    if (!live) return;
    setState("loading");
    setTrouble("");
    const noted = (err: unknown): never => {
      if (err instanceof PDWError && err.trouble === "signed-out") setSignedIn(signedInToPDW(origin));
      throw err;
    };
    // What PDW answers about the request goes to this card's frame and nowhere else.
    const mounted = mountMCPAppCard({ ...cardRef.current, structuredContent: { request_id: request, status: "pending_review" }, _meta: undefined }, {
      appHTML: () => readApp(origin).then((html) => {
        setState("shown");
        return html;
      }, (err: unknown) => {
        setState("failed");
        setTrouble(err instanceof PDWError ? err.message : "PDW's review app did not load.");
        return noted(err);
      }),
      callServerTool: async (_server, name, args) => {
        if (!APP_TOOLS.has(name) || args.request_id !== request) throw new Error("tool call refused");
        return callPDW(origin, "tools/call", { name, arguments: { request_id: request } }).catch(noted);
      },
      confirmOpenLink: (url) => new URL(url).origin === origin || window.confirm(`Open external link?\n\n${url}`),
    });
    host.current?.append(mounted.element);
    return () => {
      mounted.destroy();
      mounted.element.remove();
    };
  }, [live, origin, request, tries]);
  useEffect(() => {
    if (!live || state !== "failed") return;
    const again = (): void => { if (!document.hidden) setTries((n) => n + 1); };
    const timer = setInterval(again, AGAIN_MS);
    window.addEventListener("online", again);
    return () => {
      clearInterval(timer);
      window.removeEventListener("online", again);
    };
  }, [live, state]);
  if (!request) return null;
  const signIn = (): void => {
    startPDWSignIn(origin, location.pathname + location.search + location.hash)
      .catch((err: unknown) => setTrouble(err instanceof PDWError ? err.message : "The sign-in did not start."));
  };
  const shown = live && state === "shown";
  return (
    <div className="mt-3" data-pdw-card={request} data-state={live ? state : "signed-out"}>
      {live && <div ref={host} className={state === "failed" ? "hidden" : undefined} />}
      {!shown && (
        <div role="status" className="mt-1 flex flex-wrap items-center gap-x-4 gap-y-2 text-[13.5px] text-muted">
          {trouble && <span>{trouble}</span>}
          <a href={`${origin}/mutation-review/requests/${request}`} target="_blank" rel="noopener noreferrer" className="tap underline">Open the request in PDW</a>
          {strict && !(live && state === "loading") && (canSignInToPDW()
            ? <button type="button" onClick={signIn} className="tap rounded-full border border-solid border-line-strong px-3.5 py-1 font-semibold text-fg hover:bg-raised pointer-coarse:min-h-11">Sign in to PDW to review here</button>
            : <span>Update the Intelligence app to review here.</span>)}
        </div>
      )}
    </div>
  );
}
