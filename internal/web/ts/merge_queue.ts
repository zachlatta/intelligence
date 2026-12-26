// The Merge queue page (/queue): its buttons and settings. The server draws the page, so each change
// that is saved reloads it.

import { mountMergeQueue } from "./lib/mergequeue";

mountMergeQueue(document, () => location.reload());
