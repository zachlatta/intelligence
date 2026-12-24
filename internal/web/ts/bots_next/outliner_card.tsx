// The Outliner's proposal card under a bot's message: the Outliner's own page in a frame
// (mountOutlinerCard), with a link that opens it there, whatever becomes of the frame.

import { createContext, useCallback, useContext, useLayoutEffect, useMemo, useRef, useState, type ReactNode } from "react";
import type { BotStreamCard } from "../api/types.gen";
import { isOutlinerCardURL, mountOutlinerCard, type OutlinerCardState, type OutlinerFrame } from "../bots/mcp_host";
import { useApp, useEngine } from "./ui";

export const isOutlinerCard = (c: BotStreamCard): boolean => c.server === "outliner";

type WithCards = { cards?: BotStreamCard[] };

/**
 * placesOf is where each proposal's card is (at) and where it was shown last (newest), as card ids by
 * address: it is one card in a thread, at its newest place, but one the reader has used (used) stays
 * where it is, as a frame that moves loads again and loses what was typed in it.
 */
export function placesOf(messages: readonly WithCards[], used: ReadonlyMap<string, string>): { at: Map<string, string>; newest: Map<string, string> } {
  const newest = new Map<string, string>();
  const held = new Map<string, string>();
  for (const m of messages) {
    for (const c of m.cards ?? []) {
      if (!isOutlinerCard(c)) continue;
      newest.set(c.appUrl, c.id);
      if (used.get(c.appUrl) === c.id) held.set(c.appUrl, c.id);
    }
  }
  return { at: new Map([...newest, ...held]), newest };
}

const Places = createContext<ReturnType<typeof placesOf> & { use: (url: string, id: string) => void } | null>(null);

/** OutlinerPlaces gives the cards of a thread's messages, drawn in it, their places. */
export function OutlinerPlaces({ messages, children }: { messages: readonly WithCards[]; children: ReactNode }): ReactNode {
  const [used, setUsed] = useState<ReadonlyMap<string, string>>(new Map());
  const use = useCallback((url: string, id: string) => setUsed((was) => new Map(was).set(url, id)), []);
  const places = useMemo(() => ({ ...placesOf(messages, used), use }), [messages, used, use]);
  return <Places value={places}>{children}</Places>;
}

/**
 * OutlinerCard shows one card at its place. Unlike an MCP App's it can also be used in a saved copy of
 * the chat: what it shows and takes comes from the Outliner, not from the copy. So the live chat that
 * replaces the copy leaves its frame alone.
 */
export function OutlinerCard({ card }: { card: BotStreamCard }): ReactNode {
  const engine = useEngine();
  useApp((s) => s.bootRev); // the page may be older than this script, and learn the address later
  const origin = engine.boot.outliner ?? "";
  const places = useContext(Places);
  if (!isOutlinerCardURL(card.appUrl, origin) || origin === location.origin) return null;
  const at = places?.at.get(card.appUrl) ?? card.id;
  if (at === card.id) return <Framed url={card.appUrl} origin={origin} id={card.id} onUsed={() => places?.use(card.appUrl, card.id)} />;
  if (places?.newest.get(card.appUrl) !== card.id) return null;
  const go = (e: { currentTarget: HTMLElement }): void =>
    e.currentTarget.closest("[data-chat], [data-thread]")?.querySelector(`[data-outliner-card="${at}"]`)?.scrollIntoView({ block: "nearest" });
  return (
    <p className="mt-3 text-[13px] text-muted" data-outliner-above>
      {card.appUrl.endsWith("/proposals/card") ? "These proposals are" : "This proposal is"} open further up, where you used {card.appUrl.endsWith("/proposals/card") ? "them" : "it"}.{" "}
      <button type="button" onClick={go} className="tap font-medium text-fg underline underline-offset-2">Go to the card</button>
    </p>
  );
}

function Framed({ url, origin, id, onUsed }: { url: string; origin: string; id: string; onUsed: () => void }): ReactNode {
  const host = useRef<HTMLDivElement>(null);
  const frame = useRef<OutlinerFrame | null>(null);
  const usedRef = useRef(onUsed);
  usedRef.current = onUsed;
  const [state, setState] = useState<OutlinerCardState>("loading");
  // Only for another address: whatever else changes in the chat, the frame stays as it is.
  useLayoutEffect(() => {
    const f = mountOutlinerCard(url, origin, { onState: setState, onUsed: () => usedRef.current() });
    if (!f) return;
    frame.current = f;
    host.current?.append(f.iframe);
    return () => {
      frame.current = null;
      f.destroy();
      f.iframe.remove();
      setState("loading");
    };
  }, [url, origin]);
  const list = url === `${origin}/proposals/card`;
  return (
    <div className="mt-3" data-outliner-card={id} data-state={state}>
      <div className="relative">
        <div ref={host} />
        {state !== "shown" && (
          <div role="status" className="flex min-h-20 flex-wrap items-center gap-x-3 gap-y-1 rounded-[14px] border border-solid border-line bg-panel px-4 py-3 text-[13.5px] text-muted">
            <span>{state === "loading" ? `Loading ${list ? "the proposals" : "the proposal"} from the Outliner…` : `The Outliner's card did not load here.`}</span>
            {state === "failed" && <button type="button" onClick={() => frame.current?.retry()} className="tap font-medium text-fg underline underline-offset-2">Try again</button>}
          </div>
        )}
      </div>
      <a href={list ? url : url.slice(0, -"/card".length)} target="_blank" rel="noopener noreferrer" data-outliner-open
        className="tap mt-1 inline-flex items-center text-[13px] text-muted hover:text-fg hover:underline">Open in Outliner</a>
    </div>
  );
}
