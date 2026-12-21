// Every page reads its pending proposal count and its bots with unread messages through the same
// account-scoped SQL API (lib/navbadges.ts).

import { showNavBadges } from "./lib/navbadges";

void showNavBadges();
