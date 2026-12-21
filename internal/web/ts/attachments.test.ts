import { describe, expect, test } from "bun:test";
import { installDom, loadTSModule } from "./testutil/dom.ts";

function fakeFile(name = "Screenshot with a very long filename.png", size = 10, type = "image/png"): File {
  const bytes = new Uint8Array(size > 1024 ? 1 : size);
  const f = new File([bytes], name, { type });
  if (size !== bytes.length) {
    Object.defineProperty(f, "size", { configurable: true, value: size });
  }
  return f;
}

describe("attachments.ts", () => {
  test("compact: one round + button that names the limits, and no File limits toggle", async () => {
    const dom = installDom({
      html: `<body><form id="zone"><div id="panel"></div><span id="slot"></span><textarea id="text"></textarea></form></body>`,
    });
    try {
      loadTSModule("attachments.ts");
      const text = dom.document.getElementById("text") as unknown as HTMLTextAreaElement;
      const zone = dom.document.getElementById("zone") as unknown as HTMLElement;
      const panel = dom.document.getElementById("panel") as unknown as HTMLElement;
      const slot = dom.document.getElementById("slot") as unknown as HTMLElement;
      globalThis.imageAttachments!(text, zone, { panel, action: slot, compact: true });
      const pick = slot.querySelector("button") as unknown as HTMLButtonElement;
      expect(pick.className).toBe("attach-btn");
      expect(pick.getAttribute("aria-label")).toBe("Attach images or files (up to 8 files, 4 MiB each, 8 MiB total)");
      expect(pick.title).toContain("4 MiB each");
      expect(pick.querySelector("svg")).not.toBeNull();
      expect(dom.document.querySelector(".attachment-help")).toBeNull();
      expect(dom.document.body.textContent).not.toContain("File limits");
      expect(dom.document.body.textContent).not.toContain("Attach");
    } finally {
      await dom.cleanup();
    }
  });

  test("manages previews, limits, paste/drop, locking, and upload retries", async () => {
    const dom = installDom({
      html: `<body>
        <section id="zone">
          <textarea id="text"></textarea>
          <div id="panel"></div>
          <span id="action"></span>
        </section>
        <section id="other-zone">
          <textarea id="other-text"></textarea>
        </section>
      </body>`,
    });

    try {
      let revoked = 0;
      URL.createObjectURL = () => "blob:preview";
      URL.revokeObjectURL = () => {
        revoked++;
      };

      const g = globalThis as Record<string, unknown>;
      g.FileReader = class {
        result = "";
        onload: (() => void) | null = null;
        readAsDataURL(): void {
          this.result = "data:image/png;base64,aW1n";
          this.onload?.();
        }
      };

      let uploads = 0;
      const okFetch = async () => ({
        ok: true,
        json: async () => ({ reference: `attachment:${++uploads}` }),
      });
      g.fetch = okFetch;

      loadTSModule("attachments.ts");

      const text = dom.document.getElementById("text") as unknown as HTMLTextAreaElement;
      const zone = dom.document.getElementById("zone") as unknown as HTMLElement;
      const panel = dom.document.getElementById("panel") as unknown as HTMLElement;
      const action = dom.document.getElementById("action") as unknown as HTMLElement;
      const otherText = dom.document.getElementById("other-text") as unknown as HTMLTextAreaElement;
      const otherZone = dom.document.getElementById("other-zone") as unknown as HTMLElement;

      const picker = globalThis.imageAttachments!(text, zone, { panel, action });
      globalThis.imageAttachments!(otherText, otherZone);
      expect(otherText.nextElementSibling?.firstElementChild?.className).toBe("attachment-actions");

      const actions = action.children[0] as HTMLElement;
      const pick = actions.children[0] as HTMLButtonElement;
      const input = actions.children[1] as HTMLInputElement;
      const previews = panel.children[0] as HTMLElement;
      const error = panel.children[1] as HTMLElement;

      let inputClicked = false;
      input.click = () => {
        inputClicked = true;
      };
      pick.click();
      expect(inputClicked).toBe(true);

      const setInputFiles = (files: File[]) => {
        Object.defineProperty(input, "files", { configurable: true, value: files });
        input.onchange?.(new Event("change"));
      };

      setInputFiles([fakeFile()]);
      expect(picker.hasImages()).toBe(true);

      const card0 = previews.children[0] as HTMLElement;
      const img = card0.children[0] as HTMLImageElement;
      const name = card0.children[1] as HTMLElement;
      const remove = card0.children[2] as HTMLButtonElement;
      expect(remove.textContent).toBe("×");
      expect(remove.getAttribute("aria-label")).toBe("Remove " + name.textContent);
      expect(name.title).toBe(name.textContent ?? "");
      expect(img.alt).toBe(name.textContent ?? "");

      picker.setDisabled(true);
      expect(remove.disabled).toBe(true);
      expect(pick.disabled).toBe(true);
      remove.click();
      expect(previews.children.length).toBe(1);

      let pickFocused = false;
      pick.focus = () => {
        pickFocused = true;
      };
      picker.setDisabled(false);
      remove.click();
      expect(revoked).toBe(1);
      expect(picker.hasImages()).toBe(false);
      expect(pickFocused).toBe(true);

      // Paste an SVG (non-raster file -> badge preview, no blob URL revoke on remove).
      const svgPaste = new Event("paste", { cancelable: true }) as Event & { clipboardData?: unknown };
      svgPaste.clipboardData = { files: [fakeFile("diagram.svg", 10, "image/svg+xml")] };
      text.dispatchEvent(svgPaste);
      expect(svgPaste.defaultPrevented).toBe(true);
      expect(error.textContent).toBe("");
      expect(picker.hasImages()).toBe(true);
      expect(picker.hasFiles()).toBe(true);

      const svgCard = previews.children[0] as HTMLElement;
      const badge = svgCard.children[0] as HTMLElement;
      const svgName = svgCard.children[1] as HTMLElement;
      const svgRemove = svgCard.children[2] as HTMLButtonElement;
      expect(badge.tagName).toBe("SPAN");
      expect(badge.textContent).toBe("SVG");
      expect(svgName.textContent).toBe("diagram.svg");
      svgRemove.click();
      expect(picker.hasImages()).toBe(false);
      expect(revoked).toBe(1);

      // Paste unnamed image from clipboardData.items.
      const itemPaste = new Event("paste", { cancelable: true }) as Event & { clipboardData?: unknown };
      itemPaste.clipboardData = {
        files: [],
        items: [{ kind: "file", getAsFile: () => fakeFile("", 20, "image/png") }],
      };
      text.dispatchEvent(itemPaste);
      expect(picker.hasImages()).toBe(true);
      expect((previews.children[0] as HTMLElement).children[1]?.textContent).toBe("pasted-image.png");
      picker.clear();

      // Drop empty and oversized files.
      const dropFiles = (files: File[]) => {
        const ev = new Event("drop", { cancelable: true }) as Event & { dataTransfer?: unknown };
        ev.dataTransfer = { files };
        zone.dispatchEvent(ev);
      };
      dropFiles([fakeFile("empty.txt", 0, "text/plain")]);
      expect(picker.hasImages()).toBe(false);
      expect(error.textContent).toContain("4 MiB");

      dropFiles([fakeFile("big.png", 4 * 1024 * 1024 + 1)]);
      expect(picker.hasImages()).toBe(false);
      expect(error.textContent).toContain("4 MiB");

      // Count limit (max 8).
      dropFiles(Array.from({ length: 9 }, () => fakeFile()));
      expect(previews.children.length).toBe(8);
      picker.clear();
      expect(picker.hasImages()).toBe(false);

      // Total size limit (8 MiB).
      const totalPaste = new Event("paste", { cancelable: true }) as Event & { clipboardData?: unknown };
      totalPaste.clipboardData = {
        files: [
          fakeFile("a.png", 4 * 1024 * 1024),
          fakeFile("b.pdf", 4 * 1024 * 1024, "application/pdf"),
          fakeFile("c.png", 1),
        ],
      };
      text.dispatchEvent(totalPaste);
      expect(previews.children.length).toBe(2);

      const prompt = await picker.prompt("task");
      expect(uploads).toBe(2);
      expect(prompt).toContain("Attached files:\nattachment:1\nattachment:2");

      const only = await picker.prompt("");
      expect(only).toBe("Attached files:\nattachment:1\nattachment:2");

      await picker.prompt("retry");
      expect(uploads).toBe(2);

      picker.clear();
      expect(picker.hasImages()).toBe(false);

      // Upload failure keeps draft, unlocks picker, and succeeds on retry.
      setInputFiles([fakeFile("retry.png")]);
      g.fetch = async () => ({ ok: false, text: async () => "Upload unavailable" });
      await expect(picker.prompt("task")).rejects.toThrow(/Upload unavailable/);
      expect(error.textContent).toBe("");
      expect(picker.hasImages()).toBe(true);
      expect(pick.disabled).toBe(false);

      g.fetch = okFetch;
      expect(await picker.prompt("task")).toContain("Attached images:\nattachment:3");
    } finally {
      await dom.cleanup();
    }
  });
});
