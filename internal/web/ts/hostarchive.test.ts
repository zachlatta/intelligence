import { describe, expect, test } from "bun:test";
import { installDom, tick } from "./testutil/dom.ts";
import { archiveConfirm, wireHostArchiveButtons } from "./lib/hostarchive";

interface Call {
  url: string;
  body: unknown;
}

async function click(
  html: string,
  selector: string,
  answer: { ok: boolean; status: number; text: string },
  confirmed = true,
): Promise<{ calls: Call[]; asked: string[]; out: string; outClass: string }> {
  const dom = installDom({ html: `<body>${html}<p id="out" class="progress"></p></body>` });
  try {
    const calls: Call[] = [];
    (globalThis as Record<string, unknown>).fetch = async (url: string, opts: { body: string }) => {
      calls.push({ url, body: JSON.parse(opts.body) });
      return { ok: answer.ok, status: answer.status, text: async () => answer.text };
    };
    const asked: string[] = [];
    const out = dom.document.getElementById("out");
    wireHostArchiveButtons(dom.document as unknown as ParentNode, out as HTMLElement | null, (msg) => {
      asked.push(msg);
      return confirmed;
    });
    (dom.document.querySelector(selector) as HTMLButtonElement | null)?.click();
    await tick(5);
    return { calls, asked, out: out?.textContent ?? "", outClass: out?.className ?? "" };
  } finally {
    await dom.cleanup();
  }
}

describe("host archive buttons", () => {
  test("Archive asks, then posts archived: true for its host", async () => {
    const r = await click(`<button data-archive-host="old box">Archive</button>`, "button", { ok: false, status: 409, text: "old box has 1 active run" });
    expect(r.asked).toEqual([archiveConfirm("old box")]);
    expect(r.calls).toEqual([{ url: "/api/hosts/old%20box/archived", body: { archived: true } }]);
    // a refusal shows its reason
    expect(r.out).toBe("old box has 1 active run");
    expect(r.outClass).toBe("progress warn");
  });

  test("Archive does nothing when not confirmed", async () => {
    const r = await click(`<button data-archive-host="host-1">Archive</button>`, "button", { ok: true, status: 204, text: "" }, false);
    expect(r.calls).toEqual([]);
  });

  test("Unarchive posts archived: false without asking", async () => {
    const r = await click(`<button data-unarchive-host="host-1">Unarchive</button>`, "button", { ok: false, status: 404, text: "no such host in this account\n" });
    expect(r.asked).toEqual([]);
    expect(r.calls).toEqual([{ url: "/api/hosts/host-1/archived", body: { archived: false } }]);
    expect(r.out).toBe("no such host in this account");
  });

  test("the confirmation says what archiving keeps and how to undo it", () => {
    const msg = archiveConfirm("host-1");
    expect(msg).toContain("Archive host-1?");
    expect(msg).toContain("history stay");
    expect(msg).toContain("Unarchive");
  });
});
