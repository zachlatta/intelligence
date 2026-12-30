// The page PDW's sign-in returns to (/app-signin/pdw). It runs in the head: the code leaves the address
// before anything else is loaded, or could read or report it.

import { finishPDWSignIn, PDWError } from "./lib/pdw_session";

const query = location.search;
history.replaceState(null, "", location.pathname);

const origin = document.querySelector<HTMLMetaElement>('meta[name="pdw-origin"]')?.content ?? "";
finishPDWSignIn(origin, query).then(
  ({ next, back }) => {
    // Back to the page that was left, so that PDW's form is not one step behind it.
    if (back) history.go(-back);
    setTimeout(() => location.replace(next), back ? 2000 : 0);
  },
  (err: unknown) => {
    const say = (): void => {
      const out = document.getElementById("pdw-signin");
      if (out) out.textContent = `The PDW sign-in did not finish. ${err instanceof PDWError ? err.message : ""} Go back and try again.`;
    };
    if (document.readyState === "loading") addEventListener("DOMContentLoaded", say);
    else say();
  },
);
