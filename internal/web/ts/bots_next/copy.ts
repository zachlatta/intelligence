// Copy: of a whole message, of a table and of code. Each says for a moment whether it worked.

/** For this long a button says what came of a tap. */
export const SAID_MS = 1500;
const TICK = '<svg viewBox="0 0 24 24" width="13" height="13" fill="none" stroke="currentColor" stroke-width="2.4" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="m5 12.5 4.5 4.5L19 7.5"/></svg>';

/** copyText puts text on the clipboard, and answers whether it is there. */
export async function copyText(text: string): Promise<boolean> {
  try {
    await navigator.clipboard.writeText(text);
    return true;
  } catch {
    return false;
  }
}

/** copyButton is the Copy of a block in a message; label says of what. */
export function copyButton(label: string, text: () => string): HTMLButtonElement {
  const b = document.createElement("button");
  let said = 0;
  b.type = "button";
  b.className = "code-copy";
  b.textContent = "Copy";
  b.setAttribute("aria-label", label);
  b.addEventListener("click", () => {
    void copyText(text()).then((ok) => {
      if (ok) b.innerHTML = `${TICK}Copied`;
      else b.textContent = "Copy failed";
      b.classList.add("done");
      clearTimeout(said);
      said = window.setTimeout(() => {
        b.textContent = "Copy";
        b.classList.remove("done");
      }, SAID_MS);
    });
  });
  return b;
}

/** tableText is a table as a spreadsheet takes it: a line for each row, a tab between cells. */
export function tableText(table: HTMLTableElement): string {
  return [...table.querySelectorAll("tr")]
    .map((row) => [...row.querySelectorAll("th, td")].map((cell) => (cell.textContent ?? "").trim().replace(/\s+/g, " ")).join("\t"))
    .join("\n");
}

/** messageText is a message as it was written, each file by its name. A copy of a chat that an older version saved has only the HTML. */
export function messageText(m: { body: string; html: string }): string {
  const tpl = document.createElement("template");
  tpl.innerHTML = m.html;
  if (!m.body) return (tpl.content.textContent ?? "").trim();
  const names = new Map([...tpl.content.querySelectorAll<HTMLElement>("[data-attachment-id]")].map((e) => [e.dataset.attachmentId, e.dataset.name]));
  return m.body.replace(/\[attachment:([0-9a-f-]{36})\]/g, (_, id: string) => names.get(id) ?? "(a file that is not available)").trim();
}
