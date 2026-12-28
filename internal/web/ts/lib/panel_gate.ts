// The one rule for replacing a review panel, for the card (mcp_app.ts) and the panel itself
// (mcp_embed.ts): a panel in which the reader changed something is never replaced without them seeing
// it. Its choices go on to the same version, or it stays in its place with nothing left to send, says
// why, and is replaced only when the reader asks.

/** Reason is why a panel would be replaced. refused: the server recorded nothing of the reader's press, and its answer took the panel's place. */
export type Reason = "address" | "revision" | "members" | "lead" | "renewal" | "lookup" | "gone" | "refused";

/** Dirty is what the reader changed in a panel: nothing, only choices that a renewal carries, or more. */
export type Dirty = "none" | "choices" | "draft";

/** changesRequest: what the panel would show next is not what the reader was looking at. */
export function changesRequest(reason: Reason): boolean {
  return reason === "revision" || reason === "members" || reason === "lead";
}

/**
 * panelGate is what happens to a panel for a reason: keep leaves it as it is (busy: until the reader is
 * done), replace takes it away, carry loads the same version with the choices, and hold is holdWords.
 */
export function panelGate(reason: Reason, dirty: Dirty, busy = false): "keep" | "replace" | "carry" | "hold" {
  if (reason === "lookup") return "keep"; // a read that failed says nothing about the request
  const same = reason === "address" || reason === "renewal";
  if (same && busy && dirty !== "draft") return "keep";
  if (dirty === "none") return "replace";
  return same && dirty === "choices" ? "carry" : "hold";
}

const CLEARED = "Passwords and secrets were cleared. Copy any text you want to keep";

const REFUSED = "Nothing was recorded. What you typed or chose was not kept.";

/** holdWords is what a held panel says, and the button that replaces it ("" for none). After a refused press nothing of
 *  the reader's is left to copy, whatever is then found out about the request. */
export function holdWords(reason: Reason, refused = false): { message: string; reload: string } {
  if (refused || reason === "refused") {
    const why = reason === "gone" ? " This request no longer waits for you." : reason === "revision" ? " This request changed."
      : changesRequest(reason) ? " The bots in this group changed." : "";
    return { message: REFUSED + why, reload: reason === "gone" ? "" : "Review again" };
  }
  switch (reason) {
    case "gone": return { message: `This request is gone: it no longer waits for you. ${CLEARED}.`, reload: "" };
    case "revision": return { message: `This request changed. ${CLEARED}, then review the updated request.`, reload: "Review updated request" };
    case "members":
    case "lead": return { message: `The bots in this group changed, so your choices start again. ${CLEARED}, then review the updated group.`, reload: "Review updated request" };
    default: return { message: `This form expired. ${CLEARED}, then reload the form to review again.`, reload: "Reload form" };
  }
}
