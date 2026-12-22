// Message HTML comes from the server, rendered and made safe there, and is the only HTML the app
// puts in the page. patchHTML shows a new version of it by replacing only the blocks that changed,
// so a reply that grows does not flicker, lose a selection or reload an image.

const shown = new WeakMap<HTMLElement, { source: string[]; nodes: ChildNode[] }>();

function source(n: ChildNode): string {
  return n.nodeType === 1 ? (n as Element).outerHTML : `${n.nodeType}:${n.textContent ?? ""}`;
}

/** patchHTML makes el show html (the server's), and answers the nodes it added. */
export function patchHTML(el: HTMLElement, html: string): ChildNode[] {
  const tpl = document.createElement("template");
  tpl.innerHTML = html;
  const next = [...tpl.content.childNodes];
  const sources = next.map(source);
  const was = shown.get(el) ?? { source: [], nodes: [] };
  const nodes: ChildNode[] = [];
  const added: ChildNode[] = [];
  next.forEach((n, i) => {
    const old = was.nodes[i];
    if (old && was.source[i] === sources[i]) {
      nodes.push(old);
      return;
    }
    const mine = document.importNode(n, true) as ChildNode;
    if (old) old.replaceWith(mine);
    else el.append(mine);
    nodes.push(mine);
    added.push(mine);
  });
  for (const extra of was.nodes.slice(next.length)) extra.remove();
  shown.set(el, { source: sources, nodes });
  return added;
}
