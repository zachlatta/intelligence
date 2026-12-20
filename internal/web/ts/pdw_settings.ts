// The PDW settings page (/settings/pdw): standing read-only PDW for the account's V2 workflows.

import { mountStanding } from "./lib/pdwstanding";

const root = document.getElementById("pdw-standing");
if (root) mountStanding(root, document.getElementById("pdw-audit"), document.getElementById("pdw-standing-progress"));
