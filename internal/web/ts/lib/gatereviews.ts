// The Gate verdicts card on the Settings page: one button turns the rule for V1 gates on or off.

import { saveGateReviews } from "../api/gatereviews";

/** Makes the card's button work; saved runs once the server has the new setting. */
export function mountGateReviews(card: HTMLElement, saved: () => void): void {
  const button = card.querySelector<HTMLButtonElement>("[data-gate-reviews]");
  const progress = card.querySelector<HTMLElement>(".progress");
  if (!button || !progress) return;
  button.addEventListener("click", async () => {
    button.disabled = true;
    progress.className = "progress meta";
    progress.textContent = "Saving…";
    try {
      await saveGateReviews(button.dataset.gateReviews === "on");
      saved();
    } catch (err) {
      progress.className = "progress warn";
      progress.textContent = `Not saved: ${err instanceof Error ? err.message : String(err)}`;
      button.disabled = false;
    }
  });
}
