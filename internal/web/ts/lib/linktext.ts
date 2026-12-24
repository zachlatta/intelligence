// Text a server answered, shown as text with its github.com links made clickable: a run refused
// because the GitHub App lacks a repository names the page that adds it.

const LINK = /https:\/\/github\.com\/[^\s<>"']*[^\s<>"'.,;:)]/g;

/** Shows msg in el as text, each https://github.com/ address in it a link. */
export function setLinkedText(el: Element, msg: string): void {
  const parts: (string | Node)[] = [];
  let at = 0;
  for (const m of msg.matchAll(LINK)) {
    parts.push(msg.slice(at, m.index));
    const a = document.createElement("a");
    a.href = m[0];
    a.target = "_blank";
    a.rel = "noopener noreferrer";
    a.textContent = m[0];
    parts.push(a);
    at = m.index + m[0].length;
  }
  parts.push(msg.slice(at));
  el.replaceChildren(...parts);
}
