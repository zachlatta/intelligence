import { describe, expect, test } from "bun:test";
import { installDom } from "../testutil/dom";
import { openGrimmSessionStream, openGrimmWorkerStream } from "./grimm";
import type { GrimmSessionSSEEvent, GrimmWorkerSSEEvent } from "./types.gen";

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
  test("openGrimmSessionStream encodes lastEventId and dispatches typed discriminated events", async () => {
    const dom = installDom();
    FakeEventSource.instances = [];
    const origES = (globalThis as Record<string, unknown>).EventSource;
    (globalThis as Record<string, unknown>).EventSource = FakeEventSource;
    try {
      const events: GrimmSessionSSEEvent[] = [];
      let hostSeen = "";
      let nowState = "";
      let opened = false;
      let errored = false;

      const stream = openGrimmSessionStream("sess-1", {
        lastEventId: "1:2:3:4:5",
        onOpen: () => { opened = true; },
        onError: () => { errored = true; },
        onEvent: (ev) => { events.push(ev); },
        on: {
          host_resources: (d) => { hostSeen = d.host; },
          now: (d) => { nowState = d.connection.state; },
        },
      });

      expect(FakeEventSource.instances).toHaveLength(1);
      const fake = FakeEventSource.instances[0]!;
      expect(fake.url).toBe("/api/grimm/sessions/sess-1/stream?lastEventId=1%3A2%3A3%3A4%3A5");

      fake.onopen?.();
      expect(opened).toBe(true);

      fake.emit("thread", { items: [{ item_id: "m1", body: "hi" }], reset: true, more: false }, "1:0:0:0:0");
      fake.emit("host_resources", { host: "h-alpha" }, "1:0:0:0:1");
      fake.emit("now", { items: [], connection: { state: "paseo_down", host: "h-alpha", host_availability: "available", paseo_error: "", queued_messages: 1 } }, "1:0:0:0:2");
      fake.onerror?.(new Event("error"));

      expect(errored).toBe(true);
      expect(hostSeen).toBe("h-alpha");
      expect(nowState).toBe("paseo_down");
      expect(events).toHaveLength(3);
      expect(events[0]?.type).toBe("thread");
      expect(events[0]?.lastEventId).toBe("1:0:0:0:0");
      if (events[0]?.type === "thread") {
        expect(events[0].data.reset).toBe(true);
      }

      stream.close();
      expect(fake.closed).toBe(true);
      expect(stream.readyState).toBe(2);
    } finally {
      (globalThis as Record<string, unknown>).EventSource = origES;
      await dom.cleanup();
    }
  });

  test("openGrimmWorkerStream encodes worker name and dispatches worker and entries events", async () => {
    const dom = installDom();
    FakeEventSource.instances = [];
    const origES = (globalThis as Record<string, unknown>).EventSource;
    (globalThis as Record<string, unknown>).EventSource = FakeEventSource;
    try {
      const seen: GrimmWorkerSSEEvent[] = [];
      const stream = openGrimmWorkerStream("sess-1", "w/1", {
        onEvent: (ev) => { seen.push(ev); },
      });

      const fake = FakeEventSource.instances[0]!;
      expect(fake.url).toBe("/api/grimm/sessions/sess-1/workers/w%2F1/stream");

      fake.emit("worker", { name: "w/1", role: "builder", status: "working", provider: "claude", model: "opus" });
      fake.emit("entries", { items: [{ seq_start: 1, kind: "assistant_message", text: "ok" }], reset: true });

      expect(seen).toHaveLength(2);
      expect(seen[0]?.type).toBe("worker");
      expect(seen[1]?.type).toBe("entries");
      stream.close();
    } finally {
      (globalThis as Record<string, unknown>).EventSource = origES;
      await dom.cleanup();
    }
  });
});
