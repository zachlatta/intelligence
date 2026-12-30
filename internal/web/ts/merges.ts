// The Merging page (/queue): its switch and buttons. The server draws the page, so each change that is saved reloads it.

import { mountMerges } from "./lib/merges";

mountMerges(document, () => location.reload());
