import { describe, expect, test } from "bun:test";
import { installDom, tick } from "./testutil/dom.ts";
import { removeWarning, wireHostRemoveButtons } from "./lib/hostremove";

const page = (button: string): string => `<body>${button}<dialog id="remove-host">
  <h2 data-part="title"></h2><p data-part="warning"></p><p data-part="progress"></p>
  <button data-part="cancel"></button><button data-part="archive"></button><button data-part="remove"></button></dialog></body>`;

interface Outcome {
  title: string;
  warning: string;
  removeLabel: string;
  archiveHidden: boolean;
  calls: string[];
  reloads: number;
  progress: string;
}

async function open(button: string, press: string | null, status = 204, text = ""): Promise<Outcome> {
  const dom = installDom({ html: page(button) });
  try {
    HTMLDialogElement.prototype.showModal ??= function () {};
    HTMLDialogElement.prototype.close ??= function () {};
    const calls: string[] = [];
    let reloads = 0;
    (globalThis as Record<string, unknown>).fetch = async (url: string, opts: { method: string; body?: string }) => {
      calls.push(opts.method + " " + url + (opts.body ? " " + opts.body : ""));
      return { ok: status < 400, status, text: async () => text };
    };
    const doc = dom.document as unknown as Document;
    wireHostRemoveButtons(doc, null, () => {
      reloads++;
    });
    doc.querySelector<HTMLButtonElement>("button.remove")!.click();
    const part = (name: string): HTMLElement => doc.querySelector<HTMLElement>("[data-part=" + name + "]")!;
    if (press) part(press).click();
    await tick(5);
    return {
      title: part("title").textContent ?? "",
      warning: part("warning").textContent ?? "",
      removeLabel: part("remove").textContent ?? "",
      archiveHidden: Boolean(part("archive").hidden),
      calls,
      reloads,
      progress: part("progress").textContent ?? "",
    };
  } finally {
    await dom.cleanup();
  }
}

const button = `<button class="remove" data-host="old box" data-chats="1250" data-archived="false">Remove</button>`;

describe("removing a host", () => {
  test("warns that saved chats are deleted, how many, and offers Archive; nothing is sent yet", async () => {
    const r = await open(button, null);
    expect(r.title).toBe("Remove old box?");
    expect(r.warning).toContain("deleted for good, including 1,250 saved agent chats.");
    expect(r.warning).toContain("To keep them, archive the host instead.");
    expect(r.removeLabel).toBe("Remove and delete 1,250 chats");
    expect(r.archiveHidden).toBe(false);
    expect(r.calls).toEqual([]);
  });

  test("Cancel sends nothing", async () => {
    expect((await open(button, "cancel")).calls).toEqual([]);
  });

  test("Archive keeps the chats", async () => {
    const r = await open(button, "archive");
    expect(r.calls).toEqual([`POST /api/hosts/old%20box/archived {"archived":true}`]);
    expect(r.reloads).toBe(1);
  });

  test("Remove deletes the host", async () => {
    const r = await open(button, "remove");
    expect(r.calls).toEqual(["DELETE /api/hosts/old%20box"]);
    expect(r.reloads).toBe(1);
  });

  test("a refusal is shown in the dialog", async () => {
    const r = await open(button, "remove", 404, "no such host in this account\n");
    expect(r.progress).toBe("no such host in this account");
    expect(r.reloads).toBe(0);
  });

  test("the words follow the count and whether it is archived already", async () => {
    expect(removeWarning("h", 1, false)).toContain("including 1 saved agent chat.");
    expect(removeWarning("h", 0, false)).toContain("It has no saved agent chats.");
    expect(removeWarning("h", 0, false)).not.toContain("archive");
    expect(removeWarning("h", 2, true)).toContain("It is archived, which keeps them.");
    const r = await open(`<button class="remove" data-host="h" data-chats="2" data-archived="true">Remove</button>`, null);
    expect(r.archiveHidden).toBe(true);
  });
});
