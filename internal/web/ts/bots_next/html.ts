// Message HTML comes from the server, rendered and made safe there, and is the only HTML the app
// puts in the page. patchHTML shows a new version of it by replacing only the blocks that changed,
// so a reply that grows does not flicker, lose a selection or reload an image.

/** A new block of a reply fades in for this long (.arriving in bots_next.css). */
export const ARRIVE_MS = 600;

interface Shown {
  source: string[];
  nodes: ChildNode[];
  since: number[]; // when each block came, to go on with its fade; AT_START: with the rest
}
const AT_START = -Infinity;
const shown = new WeakMap<HTMLElement, Shown>();

export interface PatchOptions {
  /** dress makes a block ready before it is put in the page, and answers what to put there. */
  dress?: (n: ChildNode) => ChildNode;
  /** soft: blocks that are new at the end fade in; with "all", also those that el shows first. */
  soft?: "new" | "all";
}

function source(n: ChildNode): string {
  return n.nodeType === 1 ? (n as Element).outerHTML : `${n.nodeType}:${n.textContent ?? ""}`;
}

/** patchHTML makes el show html (the server's), and answers the nodes it added. */
export function patchHTML(el: HTMLElement, html: string, { dress = (n) => n, soft }: PatchOptions = {}): ChildNode[] {
  const tpl = document.createElement("template");
  tpl.innerHTML = html;
  const next = [...tpl.content.childNodes];
  const sources = next.map(source);
  const was = shown.get(el);
  const now = performance.now();
  const fresh = soft === "all" || (soft === "new" && was) ? now : AT_START;
  const nodes: ChildNode[] = [];
  const since: number[] = [];
  const added: ChildNode[] = [];
  next.forEach((n, i) => {
    const old = was?.nodes[i];
    since.push(old ? (was?.since[i] ?? AT_START) : fresh);
    if (old && was?.source[i] === sources[i]) {
      nodes.push(old);
      return;
    }
    const mine = dress(document.importNode(n, true) as ChildNode);
    arrive(mine, now - (since[i] ?? AT_START));
    if (old) old.replaceWith(mine);
    else el.append(mine);
    nodes.push(mine);
    added.push(mine);
  });
  for (const extra of was?.nodes.slice(next.length) ?? []) extra.remove();
  shown.set(el, { source: sources, nodes, since });
  return added;
}

/** arrive fades in a block that came age ms ago: one drawn again because it grew goes on where it was. */
function arrive(n: ChildNode, age: number): void {
  if (age >= ARRIVE_MS || !(n instanceof HTMLElement)) return;
  n.classList.add("arriving");
  if (age > 0) n.style.animationDelay = `${-Math.round(age)}ms`;
  setTimeout(() => {
    n.classList.remove("arriving"); // or it would fade again when it is hidden and shown
    n.style.animationDelay = "";
  }, ARRIVE_MS - age + 50);
}
