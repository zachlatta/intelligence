import { describe, expect, test } from "bun:test";
import { installDom, loadTSModule, tick } from "./testutil/dom.ts";

interface HostAlertResult {
  title: string;
  queries: string[];
  notes: { role: string | null; cls: string; text: string }[];
}

async function runHostAlerts(rows: unknown[][]): Promise<HostAlertResult> {
  const dom = installDom({
    html: `<head><title>Hosts · Intelligence</title></head><body><header class="topbar"></header></body>`,
  });
  try {
    Object.defineProperty(dom.document, "readyState", { configurable: true, value: "complete" });
    Date.now = () => Date.parse("2026-11-19T12:40:00Z");

    const queries: string[] = [];
    const g = globalThis as Record<string, unknown>;
    g.fetch = async (url: string, opts: { body: string }) => {
      const body = JSON.parse(opts.body) as { query: string };
      queries.push(url);
      if (url === "/api/sql" && /host_silence_current/.test(body.query)) {
        return { ok: true, status: 200, json: async () => ({ rows }) };
      }
      return { ok: false, status: 404 };
    };

    loadTSModule("hostalerts.ts");
    await tick(5);

    const notes = [...dom.document.querySelectorAll(".host-silent")].map((n) => ({
      role: n.getAttribute("role"),
      cls: n.className,
      text: n.textContent ?? "",
    }));
    return { title: dom.document.title, queries, notes };
  } finally {
    await dom.cleanup();
  }
}

describe("hostalerts.ts", () => {
  test("shows a red alert banner with OOM details and phone notification status per silent host", async () => {
    const got = await runHostAlerts([
      [
        "box-1",
        "2026-11-19T12:07:00Z",
        "2026-11-19T12:17:30Z",
        4,
        3,
        "2026-11-19T12:05:00Z",
        "ffmpeg, python3",
        true,
        "2026-11-19T12:17:31Z",
        "",
      ],
    ]);

    expect(got.title).toBe("⚠ Host silent · Hosts · Intelligence");
    expect(got.notes).toHaveLength(1);
    expect(got.notes[0]?.role).toBe("alert");
    expect(got.notes[0]?.cls).toBe("login-alert broken host-silent");
    const text = got.notes[0]?.text ?? "";
    expect(text).toContain("box-1 stopped reporting");
    expect(text).toContain("33 min");
    expect(text).toContain("4 runs are waiting on it");
    expect(text).toContain("Last recorded: 3 OOM kills up to");
    expect(text).toContain("(ffmpeg, python3)");
    expect(text).toContain("You were sent a phone notification");
  });

  test("shows singular run count, no-OOM text, and failed notification error", async () => {
    const failed = await runHostAlerts([
      [
        "box-2",
        "2026-11-19T12:07:00Z",
        "2026-11-19T12:17:30Z",
        1,
        0,
        null,
        "",
        true,
        null,
        "PDW notify HTTP 502",
      ],
    ]);

    expect(failed.notes).toHaveLength(1);
    const text = failed.notes[0]?.text ?? "";
    expect(text).toContain("1 run is waiting on it");
    expect(text).toContain("No OOM kills recorded.");
    expect(text).toContain("The phone notification failed: PDW notify HTTP 502");
  });

  test("says no runs wait on an idle host", async () => {
    const idle = await runHostAlerts([
      ["box-3", "2026-11-19T12:07:00Z", "2026-11-19T12:17:30Z", 0, 0, null, "", true, null, ""],
    ]);

    expect(idle.notes).toHaveLength(1);
    expect(idle.notes[0]?.text ?? "").toContain("No runs are waiting on it.");
  });

  test("leaves title untouched and renders no banners when no hosts are silent", async () => {
    const empty = await runHostAlerts([]);
    expect(empty).toEqual({
      title: "Hosts · Intelligence",
      queries: ["/api/sql"],
      notes: [],
    });
  });
});
