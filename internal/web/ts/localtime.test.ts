import { describe, expect, test } from "bun:test";
import { installDom, loadTSModule } from "./testutil/dom.ts";

async function runInZone(zone: string): Promise<[string, string][]> {
  // The zone in use, not the variable: bun test runs on UTC with TZ unset, and unsetting TZ again
  // would leave every later test on the machine's own zone.
  const prevZone = Intl.DateTimeFormat().resolvedOptions().timeZone;
  const prevLang = process.env.LANG;
  const prevLC = process.env.LC_ALL;
  process.env.TZ = zone;
  process.env.LANG = "en_US.UTF-8";
  process.env.LC_ALL = "en_US.UTF-8";

  const dom = installDom({
    html: `<body>
      <time id="t0" datetime="2026-11-11T18:57:05Z" data-format="time">18:57 UTC</time>
      <time id="t1" datetime="2026-11-11T18:57:05Z" data-format="short">Nov 11 18:57 UTC</time>
      <time id="t2" datetime="2026-11-11T18:57:05Z">5m ago</time>
      <svg><text id="t3" data-datetime="2026-11-11T18:57:05Z" data-format="day">Nov 11</text></svg>
      <time id="t4" datetime="2026-11-10">November 10, 2026</time>
      <time id="t5" datetime="2026-11-11T18:57:05Z" data-format="clock">18:57</time>
      <time id="t6" datetime="2026-11-11T18:57:05Z" data-format="date">November 11, 2026</time>
    </body>`,
  });

  try {
    Object.defineProperty(dom.document, "readyState", { configurable: true, value: "complete" });
    loadTSModule("localtime.ts");

    const ids = ["t0", "t1", "t2", "t3", "t4", "t5", "t6"];
    return ids.map((id) => {
      const el = dom.document.getElementById(id) as unknown as HTMLElement;
      return [el.textContent ?? "", el.title ?? ""];
    });
  } finally {
    await dom.cleanup();
    process.env.TZ = prevZone;
    if (prevLang === undefined) delete process.env.LANG;
    else process.env.LANG = prevLang;
    if (prevLC === undefined) delete process.env.LC_ALL;
    else process.env.LC_ALL = prevLC;
  }
}

describe("localtime.ts", () => {
  test("formats times in the browser time zone, keeps relative text, and skips date-only values", async () => {
    const ny = await runInZone("America/New_York");
    const tokyo = await runInZone("Asia/Tokyo");

    expect(ny.map(([text]) => text)).toEqual([
      "1:57 PM",
      "Nov 11, 1:57 PM",
      "5m ago",
      "Nov 11",
      "November 10, 2026",
      "13:57",
      "November 11, 2026",
    ]);
    expect(tokyo.map(([text]) => text)).toEqual([
      "3:57 AM",
      "Nov 12, 3:57 AM",
      "5m ago",
      "Nov 12",
      "November 10, 2026",
      "03:57",
      "November 12, 2026",
    ]);

    // The title is the full local instant, with its zone.
    expect(ny[2]?.[1]).toContain("1:57:05 PM");
    expect(ny[2]?.[1]).toContain("EST");
    expect(tokyo[2]?.[1]).toContain("GMT+9");
    expect(ny[4]?.[1]).toBe("");
  });
});
