// Typed EventSource wrapper with discriminated union dispatch for Intelligence's SSE streams.

export type SSEEventUnion<TMap extends object> = {
  [K in keyof TMap & string]: {
    type: K;
    data: TMap[K];
    lastEventId: string;
  };
}[keyof TMap & string];

export type SSEEventHandlers<TMap extends object> = {
  [K in keyof TMap & string]?: (data: TMap[K], lastEventId: string) => void;
};

export interface OpenSSEOptions<TMap extends object> {
  events: readonly (keyof TMap & string)[];
  onEvent?: (event: SSEEventUnion<TMap>) => void;
  on?: SSEEventHandlers<TMap>;
  onOpen?: () => void;
  onError?: (ev: Event) => void;
}

export interface SSEStream<TMap extends object> {
  readonly raw: EventSource;
  readonly readyState: number;
  close: () => void;
  // Phantom property so TMap is preserved on stream handles for type checking.
  readonly _eventMap?: TMap;
}

export function openSSEStream<TMap extends object>(
  url: string,
  opts: OpenSSEOptions<TMap>,
): SSEStream<TMap> {
  const es = new EventSource(url);
  if (opts.onOpen) {
    es.onopen = () => {
      opts.onOpen?.();
    };
  }
  if (opts.onError) {
    es.onerror = (ev) => {
      opts.onError?.(ev);
    };
  }

  for (const eventName of opts.events) {
    es.addEventListener(eventName, (ev) => {
      const me = ev as MessageEvent<string>;
      const lastEventId = me?.lastEventId || "";
      const handler = opts.on?.[eventName];
      if (!opts.onEvent && !handler) return;
      const data = JSON.parse(me.data) as TMap[typeof eventName];
      if (opts.onEvent) {
        opts.onEvent({ type: eventName, data, lastEventId } as SSEEventUnion<TMap>);
      }
      if (handler) {
        handler(data, lastEventId);
      }
    });
  }

  return {
    get raw(): EventSource {
      return es;
    },
    get readyState(): number {
      return es.readyState;
    },
    close(): void {
      es.close();
    },
  };
}
