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

  test("does nothing when there are no login alerts", async () => {
    const got = await runLogins([]);
    expect(got).toEqual({ title: "Hosts · Intelligence", notes: [], posts: [] });
  });
});
