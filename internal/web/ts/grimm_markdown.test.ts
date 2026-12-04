import { describe, expect, test } from "bun:test";
import { grimmPageHTML, loadGrimm, sessionStream } from "./testutil/grimm.ts";

// grimm.js's markdown file links and its handling of a new session's first thread event.

describe("grimm.js markdown and thread", () => {
  test("file:// links render as safe clickable file links", async () => {
    const { dom, L } = loadGrimm();
    try {
      const md = L.md as (src: string, names?: string[]) => string;
      const parseFileURL = L.parseFileURL as (u: string) => { path: string; hash: string } | null;
      const safeRawBlobType = L.safeRawBlobType as (t: string) => string;

      // 1. A markdown file:// link renders as a formatted clickable link, not raw text.
      const p = "/workspace/worktrees/demo/grimm-1/work/2026-11-27-launch/brief.md";
      const out1 = md("See [brief.md](file://" + p + ") for details.", ["brief"]);
      expect(out1).toContain('class="g-file-link"');
      expect(out1).toContain('data-file-path="' + p + '"');
      expect(out1).toContain('href="#file-' + encodeURIComponent(p) + '"'); // a hash href: no GET write endpoint
      expect(out1).not.toContain("[brief.md](file://");
      expect(out1).not.toContain("g-wchip"); // a worker name in a file link label is not a worker chip

      // 2. A line anchor, a localhost host and a percent-encoded space.
      const out2 = md("[my doc.md](file://localhost/workspace/my%20doc.md#L10-L25)");
      expect(out2).toContain('data-file-path="/workspace/my doc.md"');
      expect(out2).toContain('data-file-hash="#L10-L25"');
      expect(out2).toContain("my doc.md</a>");

      // 3. Inline code inside a file link label.
      expect(md("[`main.go`](file:///workspace/main.go)")).toContain("<code>main.go</code></a>");

      // 4. A bare file:/// URL.
      const out4 = md("Wrote file:///workspace/report.md now.");
      expect(out4).toContain('data-file-path="/workspace/report.md"');
      expect(out4).toContain("report.md</a>");

      // 5. Unsafe links stay unlinked.
      expect(md("[x](javascript:alert(1)) [y](data:text/html,hi) [z](file://evil.example/etc/passwd)")).not.toContain("<a ");

      // 6. parseFileURL handles special characters and rejects non-local hosts.
      expect(parseFileURL("file:///workspace/a&amp;b.md#L5")).toEqual({ path: "/workspace/a&b.md", hash: "#L5" });
      expect(parseFileURL("file://remote-host/etc/passwd")).toBeNull();
      expect(parseFileURL("file:///")).toBeNull();

      // 7. safeRawBlobType turns active content (HTML, SVG, JS, XML) into text/plain.
      expect(safeRawBlobType("text/html; charset=utf-8")).toBe("text/plain; charset=utf-8");
      expect(safeRawBlobType("image/svg+xml")).toBe("text/plain; charset=utf-8");
      expect(safeRawBlobType("application/javascript")).toBe("text/plain; charset=utf-8");
      expect(safeRawBlobType("image/png")).toBe("image/png");
      expect(safeRawBlobType("application/pdf")).toBe("application/pdf");
    } finally {
      await dom.cleanup();
    }
  });

  test("markdown tables render inside a horizontal scroll wrapper", async () => {
    const { dom, L } = loadGrimm();
    try {
      const md = L.md as (src: string, names?: string[]) => string;
      const out = md("Before\n\n| Host | Status | Note |\n| --- | --- | --- |\n| host-a | ok | warm |\n\nAfter");
      // The table sits alone inside a .g-table-wrap scroller, so a wide table scrolls by itself
      // and never widens the chat message.
      expect(out).toMatch(/<div class="g-table-wrap" role="region" aria-label="Table" tabindex="0"><table>[\s\S]*<\/table><\/div>/);
      expect(out.match(/g-table-wrap/g)?.length).toBe(1);
      expect(out).toContain("<th>Host</th>");
      expect(out).toContain("<td>host-a</td>");
    } finally {
      await dom.cleanup();
    }
  });

  test("an empty first thread event does not throw", async () => {
    // Regression: a new session's first SSE thread event has items: null (or omits them).
    const { dom } = loadGrimm(grimmPageHTML({ dataset: { session: "sess-1", capLimit: "100" } }));
    try {
      const es = sessionStream();
      expect(es.listeners.get("thread")?.length ?? 0).toBeGreaterThan(0);
      for (const payload of ['{"items":null,"reset":true,"more":false}', '{"reset":true,"more":false}']) {
        es.emit("thread", payload);
      }
    } finally {
      await dom.cleanup();
    }
  });
});
