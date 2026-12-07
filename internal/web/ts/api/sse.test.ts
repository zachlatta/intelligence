import { describe, expect, test } from "bun:test";
import { installDom } from "../testutil/dom";
import { openSSEStream } from "./sse";
import type { DevboxesSSEEvent, DevboxesSSEEventMap } from "./types.gen";

class FakeEventSource {
  static instances: FakeEventSource[] = [];
  url: string;
  readyState = 0;
  closed = false;
  onopen: (() => void) | null = null;
  onerror: ((ev: Event) => void) | null = null;
  listeners = new Map<string, Array<(ev: MessageEvent<string>) => void>>();

  constructor(url: string) {
    this.url = url;
    FakeEventSource.instances.push(this);
  }

  addEventListener(type: string, fn: (ev: MessageEvent<string>) => void): void {
    const list = this.listeners.get(type) ?? [];
    list.push(fn);
    this.listeners.set(type, list);
  }

  emit(type: string, data: unknown, lastEventId = ""): void {
    const list = this.listeners.get(type) ?? [];
    const ev = { data: JSON.stringify(data), lastEventId } as MessageEvent<string>;
    for (const fn of list) fn(ev);
  }

  close(): void {
    this.closed = true;
    this.readyState = 2;
  }
}

describe("typed SSE stream client", () => {
  test("openSSEStream opens the URL and dispatches typed discriminated events", async () => {
    const dom = installDom();
    FakeEventSource.instances = [];
    const origES = (globalThis as Record<string, unknown>).EventSource;
    (globalThis as Record<string, unknown>).EventSource = FakeEventSource;
    try {
      const events: DevboxesSSEEvent[] = [];
      let handled = -1;
      let opened = false;
      let errored = false;

      const stream = openSSEStream<DevboxesSSEEventMap>("/api/devboxes/stream", {
        events: ["devboxes"],
        onOpen: () => { opened = true; },
        onError: () => { errored = true; },
        onEvent: (ev) => { events.push(ev); },
        on: {
          devboxes: (d) => { handled = d.boxes.length; },
        },
      });

      expect(FakeEventSource.instances).toHaveLength(1);
      const fake = FakeEventSource.instances[0]!;
      expect(fake.url).toBe("/api/devboxes/stream");

      fake.onopen?.();
      expect(opened).toBe(true);

      fake.emit("devboxes", { configured: true, month_spent_usd: 0, month_budget_usd: 50, boxes: [] }, "e1");
      fake.emit("ignored", { anything: true }, "e2");
      fake.onerror?.(new Event("error"));

      expect(errored).toBe(true);
      expect(handled).toBe(0);
      expect(events).toHaveLength(1);
      expect(events[0]?.type).toBe("devboxes");
      expect(events[0]?.lastEventId).toBe("e1");

      stream.close();
      expect(fake.closed).toBe(true);
      expect(stream.readyState).toBe(2);
    } finally {
      (globalThis as Record<string, unknown>).EventSource = origES;
      await dom.cleanup();
    }
  });
});
