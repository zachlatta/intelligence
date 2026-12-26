// Typed JSON API call for the Gate verdicts setting (/settings).

import { fetchJSON } from "./client";
import type { GateReviewsSetting } from "./types.gen";

export function saveGateReviews(enforced: boolean): Promise<GateReviewsSetting> {
  return fetchJSON<GateReviewsSetting, GateReviewsSetting>("PUT", "/api/gate-reviews", { enforced }, { redirectOnUnauthorized: true });
}
