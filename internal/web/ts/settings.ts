// The Settings page (/settings): the account's devbox limits and its Gate verdicts setting. A saved
// choice reloads the page, so what it shows in force, the spend beside it and the history are the server's.

import { mountGateReviews } from "./lib/gatereviews";
import { mountLimit } from "./lib/spendlimits";

for (const form of document.querySelectorAll<HTMLFormElement>("form[data-limit]")) {
  mountLimit(form, () => location.reload());
}

const gateReviews = document.querySelector<HTMLElement>("#gate-reviews");
if (gateReviews) mountGateReviews(gateReviews, () => location.reload());
