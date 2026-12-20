// The SSH targets page (/ssh-targets): mounts lib/sshtargets_page.ts with the real requests.
// Every change goes through /api/ssh-targets (same-origin JSON), every read through /api/sql.
// Leaving the page (or coming back to it from the back-forward cache) clears the draft.

import { APIError, fetchJSON, querySQLRows } from "./api/client";
import { impactOf, impactSQL } from "./lib/sshtargets";
import { mountSSHTargets, type RegisterRequest, type ReviewAnswer } from "./lib/sshtargets_page";

const page = mountSSHTargets(document, {
  review: (draft, signal) =>
    fetchJSON<ReviewAnswer>("POST", "/api/ssh-targets/review", draft, { redirectOnUnauthorized: true, signal }),
  register: (req: RegisterRequest) => fetchJSON<{ id: string }>("POST", "/api/ssh-targets", req, { redirectOnUnauthorized: true }),
  impact: async (id) => impactOf(await querySQLRows(impactSQL(id), { redirectOnUnauthorized: true })),
  remove: (id) => fetchJSON("DELETE", "/api/ssh-targets/" + encodeURIComponent(id), undefined, { redirectOnUnauthorized: true }),
  errorOf: (err) => {
    if (err instanceof DOMException && err.name === "AbortError") return null;
    if (err instanceof APIError) return { status: err.status, text: err.message };
    return { status: 0, text: "" };
  },
  go: (url) => {
    if (url) location.replace(url);
    location.reload();
  },
  later: (fn, ms) => void setTimeout(fn, ms),
});

window.addEventListener("pagehide", () => page?.clear());
window.addEventListener("pageshow", (e) => {
  if (e.persisted) page?.clear();
});
