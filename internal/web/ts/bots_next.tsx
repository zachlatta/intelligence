// The Bots app (/bots): React in the browser, everything else as the rest of Intelligence
// has it. engine.ts holds what it knows and does; app.tsx is where the page starts.

import { createRoot } from "react-dom/client";
import type { BotsNextBoot } from "./api/types.gen";
import { App } from "./bots_next/app";
import { completeBoot } from "./bots_next/boot";
import { Engine } from "./bots_next/engine";
import { Failed, Guard } from "./bots_next/guard";
import { browserStore } from "./bots_next/memory";
import { OfflineCache, setOfflineCopyMarker } from "./bots_next/offline_cache";
import { followTop, followViewport } from "./bots_next/viewport";

const root = document.getElementById("bots-next");

/** pageData is the page's own data, or nothing when it cannot be read. */
function pageData(): unknown {
  try {
    return JSON.parse(document.getElementById("bots-next-data")?.textContent ?? "null");
  } catch {
    return null;
  }
}

function mount(at: HTMLElement, make: () => Engine): void {
  let engine: Engine | undefined;
  let app;
  try {
    engine = make();
    followViewport();
    followTop(at);
    engine.start();
    app = <App engine={engine} />;
  } catch (error) {
    app = <Failed error={error} />;
  }
  createRoot(at).render(<Guard version={() => engine?.boot.version ?? ""}>{app}</Guard>);
}

if (root && !root.dataset.offlineShell) {
  const { boot, complete } = completeBoot(pageData());
  mount(root, () => new Engine({ boot, stale: !complete }));
} else if (root) {
  const snap = new OfflineCache(browserStore(() => localStorage)).load();
  if (!snap) {
    // No saved copy on this device: clear any stale copy marker and auto-reload as soon as /bots answers.
    setOfflineCopyMarker(false);
    root.textContent = "Offline — Intelligence could not reach the server.";
    root.style.padding = "1.5rem";
    let checking = false;
    const probe = (): void => {
      if (checking) return;
      checking = true;
      fetch("/bots", { credentials: "same-origin", cache: "no-store" })
        .then((res) => {
          if (res.headers.get("X-Intelligence-App") || new URL(res.url, location.origin).pathname === "/login") {
            location.reload();
          }
        })
        .catch(() => {})
        .finally(() => { checking = false; });
    };
    window.addEventListener("online", probe);
    window.addEventListener("focus", probe);
    document.addEventListener("visibilitychange", () => { if (document.visibilityState === "visible") probe(); });
    setInterval(probe, 2000);
    probe();
  } else {
    const boot: BotsNextBoot = {
      version: "",
      account: snap.accountId,
      roster: { bots: snap.roster },
      needs: { items: [], total: 0, recent: 0 },
      presets: [],
      dictation: "",
      pingMs: 30_000,
    };
    mount(root, () => new Engine({ boot, offlineSnapshot: snap }));
  }
}
