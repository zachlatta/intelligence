// The new Bots app (/bots-next): React in the browser, everything else as the rest of Intelligence
// has it. engine.ts holds what it knows and does; app.tsx is where the page starts.

import { createRoot } from "react-dom/client";
import type { BotsNextBoot } from "./api/types.gen";
import { App } from "./bots_next/app";
import { Engine } from "./bots_next/engine";
import { followTop, followViewport } from "./bots_next/viewport";

const root = document.getElementById("bots-next");
const data = document.getElementById("bots-next-data")?.textContent;
if (root && data) {
  const engine = new Engine({ boot: JSON.parse(data) as BotsNextBoot });
  followViewport();
  followTop(root);
  engine.start();
  createRoot(root).render(<App engine={engine} />);
}
