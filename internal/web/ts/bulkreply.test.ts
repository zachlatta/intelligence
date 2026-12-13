import { afterEach, describe, expect, test } from "bun:test";
import { installDom, tick, type DomEnv } from "./testutil/dom.ts";
import { bulkReplyOpen, wireBulkReply } from "./lib/bulkreply";

let dom: DomEnv | undefined;

afterEach(async () => {
  if (dom) {
    await dom.cleanup();
    dom = undefined;
  }
});

const item = (id: string, prefill: string): string => `
  <li class="bulk-item" data-bulk-run="${id}"${prefill ? " data-prefilled" : ""}>
    <label class="bulk-pick"><input type="checkbox" data-bulk-check${prefill ? " checked" : ""}><span>${id}</span></label>
    <textarea data-bulk-text>${prefill}</textarea>
    <p class="bulk-result" data-bulk-result></p>
  </li>`;

function setup(): { doc: Document; reloads: () => number } {
  dom = installDom({
    html: `<body>
      <button data-bulk-reply="prefilled">Review 2 prefilled replies</button>
      <button data-bulk-reply="choose">Reply to several</button>
      <section id="bulk-reply" hidden><h3 tabindex="-1">Send several replies</h3>
        <textarea id="bulk-shared-text"></textarea>
        <button data-bulk-apply>Use for checked runs</button><button data-bulk-all>Check all</button><button data-bulk-none>Uncheck all</button>
        <ul>${item("run-a", "OK to deploy by hand.")}${item("run-b", "OK to deploy by hand.")}${item("run-c", "")}</ul>
        <button data-bulk-send>Send selected</button><button data-bulk-close>Close</button><span data-bulk-status></span>
      </section></body>`,
  });
  const doc = dom.document as unknown as Document;
  let n = 0;
  wireBulkReply(doc, () => n++);
  return { doc, reloads: () => n };
}

const click = (doc: Document, sel: string): void => (doc.querySelector(sel) as HTMLElement).click();
const row = (doc: Document, id: string): HTMLElement => doc.querySelector(`[data-bulk-run="${id}"]`) as HTMLElement;
const checked = (doc: Document, id: string): boolean => (row(doc, id).querySelector("[data-bulk-check]") as HTMLInputElement).checked;
const setChecked = (doc: Document, id: string, on: boolean): void => {
  (row(doc, id).querySelector("[data-bulk-check]") as HTMLInputElement).checked = on;
};
const result = (doc: Document, id: string): string => row(doc, id).querySelector("[data-bulk-result]")?.textContent ?? "";

describe("bulk reply panel", () => {
  test("Review prefilled replies opens with the prefilled runs checked, and sends each reply with its own result", async () => {
    const { doc, reloads } = setup();
    expect(bulkReplyOpen(doc)).toBe(false);
    click(doc, '[data-bulk-reply="prefilled"]');
    expect(bulkReplyOpen(doc)).toBe(true);
    expect([checked(doc, "run-a"), checked(doc, "run-b"), checked(doc, "run-c")]).toEqual([true, true, false]);

    (row(doc, "run-b").querySelector("[data-bulk-text]") as HTMLTextAreaElement).value = "OK, then check health.";
    const sent: unknown[] = [];
    (globalThis as Record<string, unknown>).fetch = async (url: string, init: RequestInit) => {
      expect(url).toBe("/api/workflow-runs/replies");
      sent.push(JSON.parse(String(init.body)));
      return {
        ok: true,
        json: async () => ({
          results: [
            { runId: "run-a", status: "sent" },
            { runId: "run-b", status: "conflict", message: "this run is not waiting for a reply (running)" },
          ],
        }),
      };
    };
    click(doc, "[data-bulk-send]");
    await tick(5);
    expect(sent).toEqual([
      { replies: [{ runId: "run-a", text: "OK to deploy by hand." }, { runId: "run-b", text: "OK, then check health." }] },
    ]);
    expect(result(doc, "run-a")).toBe("Sent ✓");
    expect(row(doc, "run-a").classList.contains("sent")).toBe(true);
    expect(result(doc, "run-b")).toContain("not waiting");
    expect(doc.querySelector("[data-bulk-status]")?.textContent).toBe("Sent 1; 1 not sent (see each run).");

    // A sent run is not sent again.
    sent.length = 0;
    click(doc, "[data-bulk-all]");
    expect(checked(doc, "run-a")).toBe(false);

    click(doc, "[data-bulk-close]");
    expect(bulkReplyOpen(doc)).toBe(false);
    expect(reloads()).toBe(1);
  });

  test("Reply to several sends one shared reply to the runs checked, and asks for text before sending", async () => {
    const { doc } = setup();
    click(doc, '[data-bulk-reply="choose"]');
    expect([checked(doc, "run-a"), checked(doc, "run-b"), checked(doc, "run-c")]).toEqual([false, false, false]);
    let posts = 0;
    let body: unknown;
    (globalThis as Record<string, unknown>).fetch = async (_url: string, init: RequestInit) => {
      posts++;
      body = JSON.parse(String(init.body));
      return { ok: true, json: async () => ({ results: [{ runId: "run-c", status: "sent" }] }) };
    };
    click(doc, "[data-bulk-send]");
    await tick(2);
    expect(posts).toBe(0);
    expect(doc.querySelector("[data-bulk-status]")?.textContent).toBe("Check at least one run.");

    setChecked(doc, "run-c", true);
    click(doc, "[data-bulk-send]");
    await tick(2);
    expect(posts).toBe(0);
    expect(result(doc, "run-c")).toBe("Type a reply, or uncheck this run.");

    (doc.getElementById("bulk-shared-text") as HTMLTextAreaElement).value = "Manual deploy is fine.";
    click(doc, "[data-bulk-apply]");
    expect((row(doc, "run-c").querySelector("[data-bulk-text]") as HTMLTextAreaElement).value).toBe("Manual deploy is fine.");
    expect((row(doc, "run-a").querySelector("[data-bulk-text]") as HTMLTextAreaElement).value).toBe("OK to deploy by hand.");
    click(doc, "[data-bulk-send]");
    await tick(5);
    expect(body).toEqual({ replies: [{ runId: "run-c", text: "Manual deploy is fine." }] });
    expect(result(doc, "run-c")).toBe("Sent ✓");
  });

  test("a refused request sends nothing and says why", async () => {
    const { doc } = setup();
    click(doc, '[data-bulk-reply="prefilled"]');
    (globalThis as Record<string, unknown>).fetch = async () => ({ ok: false, text: async () => "sign in first" });
    click(doc, "[data-bulk-send]");
    await tick(5);
    expect(doc.querySelector("[data-bulk-status]")?.textContent).toBe("Nothing sent: sign in first");
    expect(result(doc, "run-a")).toBe("");
    expect((doc.querySelector("[data-bulk-send]") as HTMLButtonElement).disabled).toBe(false);
  });
});
