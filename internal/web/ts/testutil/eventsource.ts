// A stand-in for EventSource in tests of pages that follow a server stream.

type StreamListener = (e: { data: string; lastEventId: string }) => void;

/** Stands in for EventSource: records each stream the page opens so a test can push events. */
export class FakeEventSource {
  static sources: FakeEventSource[] = [];
  readonly listeners = new Map<string, StreamListener[]>();
  readyState = 1;
  closed = false;
  onopen: (() => void) | null = null;
  onerror: (() => void) | null = null;
  constructor(readonly url: string) {
    FakeEventSource.sources.push(this);
  }
  addEventListener(ev: string, fn: StreamListener): void {
    const list = this.listeners.get(ev) ?? [];
    list.push(fn);
    this.listeners.set(ev, list);
  }
  /** Delivers an event; data is JSON-encoded unless it is already a string. */
  emit(ev: string, data: unknown, lastEventId = ""): void {
    const raw = typeof data === "string" ? data : JSON.stringify(data);
    for (const fn of this.listeners.get(ev) ?? []) fn({ data: raw, lastEventId });
  }
  close(): void {
    this.closed = true;
    this.readyState = 2;
  }
}
