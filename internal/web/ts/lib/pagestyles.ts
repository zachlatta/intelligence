// A style sheet whose connection is lost while the page loads, as when a phone changes networks, does
// not come by itself: the page would stay unstyled until it is loaded again. It is asked for again.

/** A style sheet that was lost is asked for again after each of these (ms). */
const AGAIN_MS = [500, 1000, 2000];

/** wasLost says whether link's style sheet never came. Its rules cannot be read then: Chromium has a sheet that refuses, others none. */
function wasLost(link: HTMLLinkElement): boolean {
  try {
    return !link.sheet?.cssRules;
  } catch {
    return true;
  }
}

function askAgain(link: HTMLLinkElement, [ms, ...rest]: number[]): void {
  if (ms === undefined) return;
  setTimeout(() => {
    const next = link.cloneNode() as HTMLLinkElement;
    next.addEventListener("error", () => {
      if (wasLost(next)) askAgain(next, rest);
    }, { once: true });
    link.replaceWith(next); // in its place: the sheets' order decides which rule wins
  }, ms);
}

/** restoreStyles asks for the page's lost style sheets again. It is for once the page's load event was: until then they may still come. */
export function restoreStyles(again = AGAIN_MS): void {
  for (const link of document.querySelectorAll<HTMLLinkElement>("link[rel=stylesheet]")) if (wasLost(link)) askAgain(link, again);
}
