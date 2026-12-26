import { afterEach, describe, expect, test } from "bun:test";
import { installDom, loadTSModule, tick, type DomEnv } from "./testutil/dom.ts";

// The Android app's WebView says so at the end of its user agent (WebViewConfigurator.kt).
const CHROME = "Mozilla/5.0 (Linux; Android 15) AppleWebKit/537.36 Chrome/140.0.0.0 Mobile Safari/537.36";
const APP = `${CHROME} IntelligenceAndroid/1.0`;

describe("service worker registration and Web Push", () => {
  let dom: DomEnv;
  let done: string[];

  /** Give even the app a working Push API so a stray prompt or subscription is visible. */
  function page(userAgent: string, html = "<body></body>"): void {
    dom = installDom({ url: "https://intelligence.test/account", html });
    done = [];
    const pushManager = {
      getSubscription: () => { done.push("looks for a subscription"); return Promise.resolve(null); },
      subscribe: () => { done.push("subscribes"); return Promise.reject(new Error("no")); },
    };
    const registration = { pushManager, scope: "/" };
    const g = globalThis as unknown as { navigator: unknown; Notification: unknown; fetch: unknown };
    g.navigator = {
      userAgent,
      serviceWorker: {
        register: (url: string, opts: { scope: string }) => { done.push(`registers ${url} for ${opts.scope}`); return Promise.resolve(registration); },
        ready: Promise.resolve(registration),
        getRegistration: () => Promise.resolve(registration),
      },
    };
    g.fetch = () => Promise.resolve(new Response("{}"));
    const window = dom.window as unknown as Record<string, unknown>;
    window.PushManager = class {};
    g.Notification = window.Notification = { permission: "default", requestPermission: () => { done.push("asks for permission"); return Promise.resolve("denied"); } };
  }
  afterEach(async () => {
    delete (globalThis as { Notification?: unknown }).Notification;
    await dom.cleanup();
  });

  for (const [who, userAgent] of [["a browser", CHROME], ["the Android app", APP], ["the Android Bots app", `${APP} IntelligenceBotsAndroid/1.0`]] as const) {
    test(`${who} registers the worker without requesting push`, async () => {
      page(userAgent);
      loadTSModule("pwa.ts");
      await tick(5);
      expect(done).toEqual(["registers /sw.js for /"]);
    });
  }

  test("Account leaves notifications to Android even with a registered worker", async () => {
    page(APP, `<body><button id="mcp-create"></button><p id="mcp-secret"></p><input id="mcp-token-value"><p id="mcp-progress"></p><p id="mcp-tokens"></p><input id="mcp-url">
      <div id="push-panel" data-vapid="key"><button id="push-toggle" disabled>Checking device…</button><button id="push-test" hidden></button><p id="push-progress"></p></div>
      <table><tbody id="push-subs"></tbody></table></body>`);
    loadTSModule("pwa.ts");
    loadTSModule("account.ts");
    const toggle = document.getElementById("push-toggle") as HTMLButtonElement;
    expect(toggle.disabled).toBe(true);
    toggle.disabled = false; // even so, it does nothing
    toggle.click();
    await tick(5);
    expect(toggle.textContent).toBe("Handled by Android app");
    expect(done).toEqual(["registers /sw.js for /"]);
  });
});
