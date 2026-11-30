// Keyed, incremental list rendering for Grimm's roster and Fleet. A KeyedPool owns one DOM node per
// key across render passes: a pass places each list's items into its container in order, creating
// a node only for a new key, updating one only when its signature changed, and moving nodes (even
// between containers) instead of rebuilding them. Keys left unplaced at the end of a pass are
// removed. Nodes keep their identity, so open <details>, focus and listeners survive updates.

export interface KeyedOptions<T> {
  key: (item: T) => string;
  // A string that changes whenever the node's rendering would; equal signatures skip update.
  sig: (item: T) => string;
  create: (item: T) => HTMLElement;
  update: (node: HTMLElement, item: T) => void;
}

export interface KeyedStats {
  created: number;
  updated: number;
  moved: number;
  removed: number;
}

interface KeyedEntry {
  node: HTMLElement;
  sig: string | null;
}

export class KeyedPool<T> {
  private readonly opts: KeyedOptions<T>;
  private readonly entries = new Map<string, KeyedEntry>();
  private used = new Set<string>();
  // Totals for the current pass, for tests and the console.
  stats: KeyedStats = { created: 0, updated: 0, moved: 0, removed: 0 };

  constructor(opts: KeyedOptions<T>) {
    this.opts = opts;
  }

  get size(): number {
    return this.entries.size;
  }

  node(key: string): HTMLElement | undefined {
    return this.entries.get(key)?.node;
  }

  begin(): void {
    this.used = new Set();
    this.stats = { created: 0, updated: 0, moved: 0, removed: 0 };
  }

  // place renders items into container, in order, and removes the container's other children.
  // It uses only element-level DOM calls (children, insertBefore, remove), with an append fallback,
  // so it also runs against the minimal DOMs of the page's script tests.
  place(container: Element, items: readonly T[]): KeyedStats {
    const st: KeyedStats = { created: 0, updated: 0, moved: 0, removed: 0 };
    const want = new Set<Element>();
    const canInsert = typeof container.insertBefore === "function";
    let prev: Element | null = null;
    for (const item of items) {
      const k = this.opts.key(item);
      this.used.add(k);
      let entry = this.entries.get(k);
      if (!entry) {
        entry = { node: this.opts.create(item), sig: null };
        entry.node.dataset.key = k;
        this.entries.set(k, entry);
        st.created++;
      }
      const sig = this.opts.sig(item);
      if (entry.sig !== sig) {
        this.opts.update(entry.node, item);
        if (entry.sig !== null) st.updated++;
        entry.sig = sig;
      }
      const node = entry.node;
      want.add(node);
      const expected: Element | null = prev ? keyedNext(prev) : keyedFirst(container);
      if (expected !== node) {
        const wasPlaced = !!node.parentNode;
        if (canInsert) container.insertBefore(node, expected);
        else if (node.parentNode !== container) container.append(node);
        if (wasPlaced) st.moved++;
      }
      prev = node;
    }
    for (const child of Array.from(container.children || [])) {
      if (want.has(child)) continue;
      child.remove();
      if ((child as HTMLElement).dataset?.key) st.removed++;
    }
    this.stats.created += st.created;
    this.stats.updated += st.updated;
    this.stats.moved += st.moved;
    this.stats.removed += st.removed;
    return st;
  }

  // end drops the nodes of keys no list placed during this pass.
  end(): void {
    for (const [k, entry] of this.entries) {
      if (this.used.has(k)) continue;
      if (entry.node.parentNode) {
        entry.node.remove();
        this.stats.removed++;
      }
      this.entries.delete(k);
    }
  }

  // forget drops a key's node so the next pass renders it afresh.
  forget(key: string): void {
    const entry = this.entries.get(key);
    if (entry) entry.sig = null;
  }
}

function keyedFirst(container: Element): Element | null {
  return container.firstElementChild !== undefined ? container.firstElementChild : (container.firstChild as Element | null);
}

function keyedNext(node: Element): Element | null {
  return node.nextElementSibling !== undefined ? node.nextElementSibling : (node.nextSibling as Element | null);
}
