// The Shells page (/shells): what the account's `intelligence shell` sessions wait on, and which are open.

import { mountShells } from "./lib/shells";

const root = document.getElementById("shells-body");
if (root) {
  const page = mountShells(root);
  setInterval(() => {
    if (!document.hidden) void page.reload();
  }, 5000);
  document.addEventListener("visibilitychange", () => {
    if (!document.hidden) void page.reload();
  });
}
