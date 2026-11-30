import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { installDom, type DomEnv } from "../testutil/dom.ts";
import { KeyedPool } from "./keyed.ts";

interface Item { id: string; label: string }

let dom: DomEnv;
beforeEach(() => { dom = installDom({ html: "<body><div id=box></div><div id=other></div></body>" }); });
afterEach(async () => { await dom.cleanup(); });

function pool(): { p: KeyedPool<Item>; creates: string[]; updates: string[] } {
  const creates: string[] = [];
  const updates: string[] = [];
  const p = new KeyedPool<Item>({
    key: (it) => it.id,
    sig: (it) => it.label,
    create: (it) => { creates.push(it.id); const n = document.createElement("div"); return n as unknown as HTMLElement; },
    update: (node, it) => { updates.push(it.id); node.textContent = it.label; },
  });
  return { p, creates, updates };
}

const items = (n: number, label = "x"): Item[] => Array.from({ length: n }, (_, i) => ({ id: "k" + i, label }));

describe("KeyedPool", () => {
  test("creates each node once and keeps it across passes", () => {
    const box = document.getElementById("box") as unknown as HTMLElement;
    const { p, creates, updates } = pool();
    p.begin(); p.place(box, items(3)); p.end();
    const first = [...box.children];
    expect(creates).toEqual(["k0", "k1", "k2"]);
    expect(updates).toEqual(["k0", "k1", "k2"]);
    expect(first.map((n) => n.textContent)).toEqual(["x", "x", "x"]);

    p.begin();
    const st = p.place(box, items(3));
    p.end();
    expect([...box.children]).toEqual(first);
    expect(st).toEqual({ created: 0, updated: 0, moved: 0, removed: 0 });
    expect(updates.length).toBe(3);
  });

  test("updates only the node whose signature changed", () => {
    const box = document.getElementById("box") as unknown as HTMLElement;
    const { p, updates } = pool();
    p.begin(); p.place(box, items(100)); p.end();
    const before = [...box.children];
    updates.length = 0;
    const next = items(100);
    next[42] = { id: "k42", label: "changed" };
    p.begin();
    const st = p.place(box, next);
    p.end();
    expect(updates).toEqual(["k42"]);
    expect(st.updated).toBe(1);
    expect(st.created + st.moved + st.removed).toBe(0);
    const after = [...box.children];
    expect(after.every((n, i) => n === before[i])).toBe(true);
    expect(after[42]?.textContent).toBe("changed");
  });

  test("reorders, removes and moves nodes between containers without recreating them", () => {
    const box = document.getElementById("box") as unknown as HTMLElement;
    const other = document.getElementById("other") as unknown as HTMLElement;
    const { p, creates } = pool();
    p.begin(); p.place(box, items(4)); p.end();
    const [n0, n1, n2, n3] = [...box.children];
    creates.length = 0;

    p.begin();
    p.place(box, [{ id: "k3", label: "x" }, { id: "k0", label: "x" }]);
    p.place(other, [{ id: "k1", label: "x" }]);
    p.end();
    expect(creates).toEqual([]);
    expect([...box.children]).toEqual([n3!, n0!]);
    expect([...other.children]).toEqual([n1!]);
    expect(n2!.isConnected).toBe(false);
    expect(p.size).toBe(3);
  });

  test("clears foreign children such as a server-rendered placeholder", () => {
    const box = document.getElementById("box") as unknown as HTMLElement;
    box.innerHTML = "<p>No workers yet.</p>";
    const { p } = pool();
    p.begin(); p.place(box, items(2)); p.end();
    expect(box.querySelector("p")).toBeNull();
    expect(box.children.length).toBe(2);
  });
});
