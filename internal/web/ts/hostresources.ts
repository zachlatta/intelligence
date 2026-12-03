// Host monitoring (/resources): each host's Archive button and each archived host's Unarchive.

import { wireHostArchiveButtons } from "./lib/hostarchive";

wireHostArchiveButtons(document, document.getElementById("archive-progress"));
