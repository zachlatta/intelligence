// The smallest store React can read: one immutable value, replaced to change it.

import { useRef, useSyncExternalStore } from "react";

export class Store<T extends object> {
  private value: T;
  private readonly listeners = new Set<() => void>();
  constructor(initial: T) {
    this.value = initial;
  }
  readonly get = (): T => this.value;
  readonly subscribe = (fn: () => void): (() => void) => {
    this.listeners.add(fn);
    return () => this.listeners.delete(fn);
  };
  set(change: Partial<T>): void {
    this.value = { ...this.value, ...change };
    for (const fn of [...this.listeners]) fn();
  }
}

/** useStore reads pick(value), rendering again only when that changes (by identity, or shallowly for an array). */
export function useStore<T extends object, R>(store: Store<T>, pick: (v: T) => R): R {
  const last = useRef<{ v: R } | null>(null);
  return useSyncExternalStore(store.subscribe, () => {
    const v = pick(store.get());
    if (last.current && same(last.current.v, v)) return last.current.v;
    last.current = { v };
    return v;
  });
}

function same(a: unknown, b: unknown): boolean {
  if (Object.is(a, b)) return true;
  return Array.isArray(a) && Array.isArray(b) && a.length === b.length && a.every((x, i) => Object.is(x, b[i]));
}
