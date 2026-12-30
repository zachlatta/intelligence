import { describe, expect, test } from "bun:test";
import { installDom, loadTSModule, tick } from "./testutil/dom.ts";

interface LoginsResult {
  title: string;
  notes: { role: string | null; cls: string; text: string }[];
  posts: unknown[];
  removed?: boolean;
}

async function runLogins(alerts: unknown[][], act: "" | "fix" = ""): Promise<LoginsResult> {
  const dom = installDom({
    url: "https://intelligence.test/",
    html: `<head><title>Hosts · Intelligence</title></head><body><header class="topbar"></header></body>`,
  });
  try {
    Object.defineProperty(dom.document, "readyState", { configurable: true, value: "complete" });
    const posts: unknown[] = [];

    Object.defineProperty(globalThis, "navigator", {
      configurable: true,
      value: {
        clipboard: {
          writeText: async (s: string) => {
            posts.push(["clipboard", s]);
          },
        },
      },
    });

    const g = globalThis as Record<string, unknown>;
    g.fetch = async (url: string, opts: { body: string }) => {
      const body = JSON.parse(opts.body) as { query?: string };
      if (url !== "/api/sql") {
        posts.push([url, body]);
        return { ok: true, status: 204 };
      }
      if (/login_alerts/.test(body.query ?? "")) {
        return { ok: true, status: 200, json: async () => ({ rows: alerts }) };
      }
      return { ok: true, status: 200, json: async () => ({ rows: [] }) };
    };

    loadTSModule("logins.ts");
    await tick(5);

    const notesEls = [...dom.document.querySelectorAll(".login-alert")];
    const out: LoginsResult = {
      title: dom.document.title,
      notes: notesEls.map((n) => ({
        role: n.getAttribute("role"),
        cls: n.className,
        text: n.textContent ?? "",
      })),
      posts,
    };

    const first = notesEls[0];
    if (first) {
      const copyBtn = [...first.querySelectorAll("button")].find((b) =>
        /^Copy (command|first step)$/.test(b.textContent ?? ""),
      );
      if (copyBtn) {
        copyBtn.click();
        await tick(10);
      }
    }
    if (act === "fix" && first) {
      const fixedBtn = [...first.querySelectorAll("button")].find((b) => b.textContent === "Mark fixed");
      if (fixedBtn) {
        fixedBtn.click();
        await tick(10);
      }
      out.removed = !first.isConnected;
    }

    return out;
  } finally {
    await dom.cleanup();
  }
}

describe("logins.ts", () => {
  const cmd = `T=$(mktemp -d) && mkdir -p "$T/cfg" "$T/data" && CLAUDE_CONFIG_DIR="$T/cfg" claude auth login --claudeai --email 'ada@example.com' && cswap import "$T/export.json" --force`;
  const broken = [
    "broken",
    7,
    "host-1",
    "claude",
    "ada@example.com",
    "ada@example.com",
    "login_expired",
    "Failed to authenticate: this login reached its time limit",
    "Paste Copy command into a terminal on the host.",
    cmd,
    false,
    "transcript",
    "2026-11-19T04:38:05Z",
    null,
    4,
    1,
    3,
    0,
  ];
  const expiring = [
    "expiring",
    null,
    "host-1",
    "claude",
    "grace@example.com",
    "grace@example.com",
    "login_expiring",
    "The sign-in ends 2026-11-20 21:26 UTC",
    "Renew it before then. Paste Copy command into a terminal on the host.",
    cmd.replaceAll("ada@", "grace@"),
    false,
    "meter",
    "2026-11-19T04:00:00Z",
    "2026-11-20T21:26:50Z",
    0,
    0,
    0,
    0,
  ];
  const unknown = [
    "broken",
    8,
    "host-2",
    "claude",
    "",
    "claude",
    "login_expired",
    "Failed to authenticate",
    "First step: run claude auth login --claudeai on the host.",
    "claude auth login --claudeai",
    true,
    "transcript",
    "2026-11-19T04:38:05Z",
    null,
    1,
    1,
    0,
    0,
  ];

  test("renders broken and expiring banners, copies fix command, and resolves on Mark fixed", async () => {
    const got = await runLogins([broken, expiring], "fix");
    expect(got.title).toBe("⚠ Login broken · Hosts · Intelligence");
    expect(got.notes).toHaveLength(2);
    expect(got.notes[0]?.role).toBe("alert");
    expect(got.notes[0]?.cls).toBe("login-alert broken");
    expect(got.notes[0]?.text).toContain("Claude login ada@example.com on host-1 stopped working");
    expect(got.notes[0]?.text).toContain(
      "4 agent turns failed on it: 3 resumed on a working login, 1 waiting for a working login.",
    );

    expect(got.notes[1]?.role).toBe("status");
    expect(got.notes[1]?.cls).toBe("login-alert expiring");
    expect(got.notes[1]?.text).toContain("Claude login grace@example.com on host-1 ends");
    expect(got.notes[1]?.text).toContain("Renew it before then, or every agent using it stops.How to fix");

    expect(got.posts).toContainEqual(["clipboard", cmd]);
    expect(got.posts).toContainEqual(["/api/login-incidents/7/resolve", { note: "marked fixed from /" }]);
    expect(got.removed).toBe(true);
  });

  test("uses Copy first step when cswap is not known to manage the login", async () => {
    const got = await runLogins([unknown]);
    expect(got.notes[0]?.text).toContain("Copy first step");
    expect(got.posts).toContainEqual(["clipboard", "claude auth login --claudeai"]);
  });

  test("names the subscription broker when host is 'broker'", async () => {
    const brokerAlert = [
      "expiring",
      null,
      "broker",
      "claude",
      "ada@example.com",
      "ada@example.com",
      "login_expiring",
      "The sign-in ends 2026-11-20 21:26 UTC",
      "Renew it before then.",
      "intelligence broker enroll claude --login 'ada@example.com'",
      false,
      "broker",
      "2026-11-19T04:00:00Z",
      "2026-11-20T21:26:50Z",
      0,
      0,
      0,
      0,
    ];
    const got = await runLogins([brokerAlert]);
    expect(got.notes[0]?.text).toContain("Claude login ada@example.com held by the subscription broker ends");
  });

  // One browser over several page loads: each load runs logins.ts afresh over what it kept.
  async function browser(run: (b: {
    load: (alerts: unknown[][] | null) => Promise<string[]>;
    shown: () => string[];
    press: (note: number, button: string) => Promise<void>;
    posts: unknown[];
  }) => Promise<void>, cards = ""): Promise<void> {
    const dom = installDom({ url: "https://intelligence.test/" });
    try {
      Object.defineProperty(dom.document, "readyState", { configurable: true, value: "complete" });
      const posts: unknown[] = [];
      Object.defineProperty(globalThis, "navigator", {
        configurable: true,
        value: { clipboard: { writeText: async (s: string) => void posts.push(["clipboard", s]) } },
      });
      let alerts: unknown[][] | null = [];
      (globalThis as Record<string, unknown>).fetch = async (url: string) => {
        if (url !== "/api/sql") {
          posts.push(url);
          return { ok: true, status: 204 };
        }
        return { ok: alerts !== null, status: alerts ? 200 : 500, json: async () => ({ rows: alerts ?? [] }) };
      };
      const notes = (): HTMLElement[] => [...document.querySelectorAll<HTMLElement>(".login-alert")];
      const shown = (): string[] => notes().map((n) => n.querySelector("b")?.textContent?.split(" ")[2] ?? "");
      await run({
        posts,
        shown,
        load: async (rows) => {
          alerts = rows;
          document.title = "Hosts · Intelligence";
          document.body.innerHTML = `<header class="topbar"></header>${cards}`;
          loadTSModule("logins.ts");
          await tick(5);
          return shown();
        },
        press: async (note, button) => {
          const b = [...(notes()[note]?.querySelectorAll("button") ?? [])].find((x) => x.textContent === button);
          if (!b) throw new Error(`note ${note} has no ${button}`);
          b.click();
          await tick(5);
        },
      });
    } finally {
      await dom.cleanup();
    }
  }
  const change = (row: unknown[], at: Record<number, unknown>): unknown[] => row.map((v, i) => (i in at ? at[i] : v));
  const ID = 1, HOST = 2, LOGIN = 4, SINCE = 12, EXPIRES = 13, INTERRUPTED = 14;
  const ada = "ada@example.com", grace = "grace@example.com";

  test("Plans matches an unnamed incident only by ID, independently of banner dismissal", async () => {
    const card = (login: string, id = "") => `<section class="plan-card" data-provider="claude" data-account="${login}">
      <span class="badge"${id ? ` data-incident-id="${id}"` : ""}></span><div class="repairs"></div></section>`;
    const repairs = (login: string) => document.querySelector(`[data-account="${login}"] .repairs`)?.textContent;
    const local = "host-only@example.com";
    const alerts = [change(unknown, { [ID]: "9007199254740993" }), broken, expiring];
    await browser(async (b) => {
      await b.load(alerts);
      expect(repairs(local)).toContain("How to fix the login on host-2");
      expect(repairs(local)).toContain("First step");
      expect(repairs("other@example.com")).toBe("");
      expect(repairs("standby@example.com")).toBe("");
      expect(repairs(ada)).toContain(cmd);
      expect(repairs(ada)).not.toContain("host-2");
      expect(repairs(grace)).toContain("How to fix the login on host-1");
      await b.press(0, "Dismiss");
      expect(await b.load(alerts)).toEqual([ada, grace]);
      expect(repairs(local)).toContain("First step");
      await b.load([broken]);
      expect(repairs(local)).toBe("");
      expect(repairs(ada)).toContain(cmd);
    }, card(local, "9007199254740993") + card("other@example.com", "9007199254740992") +
      card("standby@example.com") + card(ada, "7") + card(grace));
  });

  test("Dismiss hides that alert at once and on later pages, and nothing else", async () => {
    await browser(async (b) => {
      expect(await b.load([broken, expiring])).toEqual([ada, grace]);
      expect(document.title).toBe("⚠ Login broken · Hosts · Intelligence");
      await b.press(0, "Dismiss");
      expect(b.shown()).toEqual([grace]);
      expect(document.title).toBe("Hosts · Intelligence");
      expect(await b.load([broken, expiring])).toEqual([grace]);
      expect(document.title).toBe("Hosts · Intelligence");
      await b.press(0, "Dismiss");
      expect(document.querySelector(".login-alerts")).toBeNull();
      expect(await b.load([broken, expiring])).toEqual([]);
      expect(b.posts).toEqual([]); // the incident stays open: nothing is told to the server
    });
  });

  test("a dismissed alert stays hidden as its host and the broker read it again", async () => {
    // a meter read moves an expiring login's since; a failed refresh moves a broken broker login's
    const broker = change(broken, { [ID]: null, [HOST]: "broker", [LOGIN]: "broker@example.com", 5: "broker@example.com", 11: "broker" });
    await browser(async (b) => {
      await b.load([broken, expiring, broker]);
      for (let i = 0; i < 3; i++) await b.press(0, "Dismiss");
      const later = "2026-11-19T09:00:00Z";
      expect(await b.load([
        change(broken, { [INTERRUPTED]: 9 }),
        change(expiring, { [SINCE]: later, [EXPIRES]: "2026-11-20T21:26:53Z" }),
        change(broker, { [SINCE]: later }),
      ])).toEqual([]);
    });
  });

  test("a new incident, expiry, kind, host or login still shows", async () => {
    await browser(async (b) => {
      await b.load([broken, expiring]);
      await b.press(0, "Dismiss");
      await b.press(0, "Dismiss");
      expect(await b.load([broken, expiring, change(broken, { [ID]: 9 })])).toEqual([ada]);
      expect(await b.load([broken, expiring, change(expiring, { [EXPIRES]: "2026-12-20T21:26:50Z" })])).toEqual([grace]);
      expect(await b.load([broken, expiring, change(expiring, { [HOST]: "host-2" })])).toEqual([grace]);
      expect(await b.load([broken, expiring, change(expiring, { 0: "broken", [ID]: 10 })])).toEqual([grace]);
      expect(await b.load([broken, expiring, change(expiring, { [LOGIN]: "mary@example.com", 5: "mary@example.com" })])).toEqual(["mary@example.com"]);
    });
  });

  test("an alert that ended is forgotten, so the same one coming back shows; a failed read forgets nothing", async () => {
    await browser(async (b) => {
      await b.load([expiring]);
      await b.press(0, "Dismiss");
      expect(await b.load(null)).toEqual([]);
      expect(await b.load([expiring])).toEqual([]);
      expect(await b.load([])).toEqual([]);
      expect(await b.load([expiring])).toEqual([grace]);
    });
  });

  test("Dismiss works where the browser keeps nothing, or keeps nonsense", async () => {
    await browser(async (b) => {
      for (const bad of ["{", "7", "null", '{"a":1}']) {
        localStorage.setItem("login-alerts-dismissed", bad);
        expect(await b.load([expiring])).toEqual([grace]);
      }
      const refuse = (): never => {
        throw new Error("QuotaExceededError");
      };
      Object.defineProperty(globalThis, "localStorage", { configurable: true, value: { getItem: refuse, setItem: refuse } });
      expect(await b.load([broken, expiring])).toEqual([ada, grace]);
      await b.press(1, "Dismiss");
      expect(b.shown()).toEqual([ada]);
      Object.defineProperty(globalThis, "localStorage", { configurable: true, get: refuse });
      expect(await b.load([broken, expiring])).toEqual([ada, grace]);
      await b.press(0, "Dismiss");
      expect(b.shown()).toEqual([grace]);
    });
  });

  test("Copy command and Mark fixed work beside Dismiss", async () => {
    await browser(async (b) => {
      await b.load([broken, expiring]);
      const buttons = [...document.querySelectorAll(".login-alert")].map((n) => [...n.querySelectorAll("button")].map((x) => x.textContent));
      expect(buttons).toEqual([["Copy command", "Mark fixed", "Dismiss"], ["Copy command", "Dismiss"]]);
      await b.press(0, "Copy command");
      await b.press(0, "Mark fixed");
      expect(b.posts).toEqual([["clipboard", cmd], "/api/login-incidents/7/resolve"]);
      expect(b.shown()).toEqual([grace]);
      expect(await b.load([broken])).toEqual([ada]); // Mark fixed is the server's to say, not remembered here
    });
  });

  test("does nothing when there are no login alerts", async () => {
    const got = await runLogins([]);
    expect(got).toEqual({ title: "Hosts · Intelligence", notes: [], posts: [] });
  });
});

test("Plans distinguishes unreadable alert and history queries from empty results", async () => {
  const dom = installDom({
    url: "https://intelligence.test/usage",
    html: '<body><main><section hidden><table id="login-history"><tbody></tbody></table></section></main></body>',
  });
  try {
    Object.defineProperty(dom.document, "readyState", { configurable: true, value: "complete" });
    const g = globalThis as Record<string, unknown>;
    g.fetch = async () => ({ ok: false, status: 503, text: async () => "private diagnostic" });
    loadTSModule("logins.ts");
    await tick(10);
    const page = dom.document.body.textContent;
    expect(page).toContain("Login alerts unavailable");
    expect(page).toContain("Agent history unavailable");
    expect(page).not.toContain("private diagnostic");
  } finally {
    await dom.cleanup();
  }
});
