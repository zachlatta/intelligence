// The Settings page (/settings): the account's devbox spend limits. A saved limit reloads the page,
// so what it shows in force, the spend beside it and the history are the server's.

import { mountLimit } from "./lib/spendlimits";

for (const form of document.querySelectorAll<HTMLFormElement>("form[data-limit]")) {
  mountLimit(form, () => location.reload());
}
