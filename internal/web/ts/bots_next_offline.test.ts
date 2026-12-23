import { describe, expect, test } from "bun:test";
import { APIError } from "./api/client.ts";
import type { BotRosterRow, BotStreamMessage } from "./api/types.gen.ts";
import { emptyThread, type OutMessage, type ThreadState } from "./bots_next/chatstate.ts";
import type { KeyValue } from "./bots_next/memory.ts";
import { needLists } from "./bots_next/needs.ts";
import { formatOfflineUpdated, OfflineCache, sanitizeRosterRow, sanitizeThread } from "./bots_next/offline_cache.ts";
import { isRetryable, Outbox, type OutboxDeps, type OutboxFileStore, type StoredOutboxFile } from "./bots_next/outbox.ts";
import { Tab, type Locks } from "./bots_next/tabs.ts";

function memory(): KeyValue & { data: Map<string, string> } {
  const data = new Map<string, string>();
  return {
    data,
    read: <T>(k: string) => (data.has(k) ? (JSON.parse(data.get(k) ?? "") as T) : null),
    write: (k, v) => void (v === null ? data.delete(k) : data.set(k, JSON.stringify(v))),
    keys: (prefix) => [...data.keys()].filter((k) => k.startsWith(prefix)),
  };
}

function browserLocks(): Locks {
  const held = new Set<string>();
  return {
    request: async (name: string, fn: () => Promise<unknown>) => {
      held.add(name);
      try {
        return await fn();
      } finally {
        held.delete(name);
      }
    },
    query: async () => ({ held: [...held].map((name) => ({ name })), pending: [] }),
  } as unknown as Locks;
}

function memoryFiles(): OutboxFileStore & { map: Map<string, StoredOutboxFile[]> } {
  const map = new Map<string, StoredOutboxFile[]>();
  return {
    map,
    save: async (id, files) => { map.set(id, files); },
    load: async (id) => map.get(id) ?? null,
    drop: async (id) => { map.delete(id); },
    clear: async () => { map.clear(); },
  };
}

const settle = (ms = 10): Promise<void> => new Promise((r) => setTimeout(r, ms));

describe("isRetryable", () => {
  test("treats network errors, timeouts, and 408/502/503/504 as retryable", () => {
    expect(isRetryable(new TypeError("Failed to fetch"))).toBe(true);
    const timeout = new Error("timed out");
    timeout.name = "TimeoutError";
    expect(isRetryable(timeout)).toBe(true);
    const abort = new Error("aborted");
    abort.name = "AbortError";
    expect(isRetryable(abort)).toBe(true);
    for (const status of [408, 502, 503, 504]) {
      expect(isRetryable(new APIError("restarting", status, "", null))).toBe(true);
    }
  });

  test("treats 4xx refusals and 500 as non-retryable", () => {
    for (const status of [400, 401, 403, 404, 409, 413, 422, 500]) {
      expect(isRetryable(new APIError("refused", status, "", null))).toBe(false);
    }
    expect(isRetryable(new Error("something else"))).toBe(false);
  });
});

describe("outbox auto-retry, ordering, refusals, 12h expiry, and attachments", () => {
  const make = (opts: {
    post: OutboxDeps["post"];
    storage?: KeyValue;
    session?: KeyValue;
    now?: () => Date;
    fileStore?: OutboxFileStore;
    uploadFile?: OutboxDeps["uploadFile"];
    retryWaitsMs?: number[];
  }) => {
    let n = 0;
    const storage = opts.storage ?? memory();
    const session = opts.session ?? storage;
    const tab = new Tab(storage, session, browserLocks());
    const box = new Outbox({
      stored: tab.entries<OutMessage>("out"),
      changed: () => {},
      post: opts.post,
      newId: () => `id-${++n}`,
      now: opts.now,
      fileStore: opts.fileStore,
      uploadFile: opts.uploadFile,
      retryWaitsMs: opts.retryWaitsMs ?? [20, 40],
    });
    return { box, storage, session, tab };
  };

  test("retryable error marks message waiting, excludes it from Needs you, and auto-retries in order once back", async () => {
    let online = false;
    const sent: string[] = [];
    const { box } = make({
      post: async (_bot, body) => {
        if (!online) throw new TypeError("Failed to fetch");
        sent.push(`${body.clientMessageId}:${body.text}`);
        return { id: sent.length };
      },
      retryWaitsMs: [25, 25],
    });

    await box.send("b1", "th-1", "First").catch(() => {});
    await box.send("b1", "th-1", "Second").catch(() => {});
    expect(box.all().map((m) => [m.text, m.status])).toEqual([["First", "waiting"], ["Second", "waiting"]]);

    // Waiting messages do not appear in Needs you.
    const needs = needLists({ items: [], total: 0, recent: 0 }, box.all(), {}, () => "Helper", Date.now());
    expect(needs.recent).toEqual([]);

    online = true;
    await settle(80);
    expect(sent).toEqual(["id-1:First", "id-2:Second"]);
    expect(box.all().map((m) => m.status)).toEqual(["sent", "sent"]);
    box.close();
  });

  test("strict ordering: second message does not overtake first when first fails again", async () => {
    let calls = 0;
    const delivered: string[] = [];
    const { box } = make({
      post: async (_bot, body) => {
        calls++;
        // First two calls (initial send of m1, m2) fail; third call (retry of m1) fails too;
        // fourth call (if m2 tried to overtake) would succeed if not guarded!
        if (calls <= 3) throw new APIError("server restarting", 503, "Service Unavailable", null);
        delivered.push(body.text);
        return { id: delivered.length };
      },
      retryWaitsMs: [5000],
    });

    await box.send("b1", "th-1", "One").catch(() => {});
    await box.send("b1", "th-1", "Two").catch(() => {});
    expect(calls).toBe(1); // Two saw One waiting and did not even attempt!

    // Flush once: One fails again (call 2), Two must NOT attempt.
    box.flush();
    await settle(20);
    expect(delivered).toEqual([]);
    expect(calls).toBe(2);

    // Flush again: One fails (call 3), Two still must NOT attempt.
    box.flush();
    await settle(20);
    expect(delivered).toEqual([]);
    expect(calls).toBe(3);

    // Now server is up: flush delivers One then Two in exact order.
    box.flush();
    await settle(30);
    expect(delivered).toEqual(["One", "Two"]);
    box.close();
  });

  test("refused errors (400/401/404) are not auto-retried and appear in Needs you", async () => {
    let attempts = 0;
    const { box } = make({
      post: async () => {
        attempts++;
        throw new APIError("message is too long", 400, "Bad Request", null);
      },
      retryWaitsMs: [15, 15],
    });

    await box.send("b1", "th-1", "Way too long").catch(() => {});
    expect(box.all().map((m) => [m.status, m.error])).toEqual([["failed", "message is too long"]]);

    box.flush();
    await settle(60);
    expect(attempts).toBe(1);

    const needs = needLists({ items: [], total: 0, recent: 0 }, box.all(), {}, () => "Helper", Date.now());
    expect(needs.recent).toHaveLength(1);
    expect(needs.recent[0]?.kind).toBe("unsent");
    box.close();
  });

  test("message older than 12 hours is not auto-sent, asks first, and appears in Needs you", async () => {
    let nowMs = Date.parse("2026-12-22T08:00:00Z");
    const sent: string[] = [];
    let online = false;
    const { box, storage, tab } = make({
      now: () => new Date(nowMs),
      post: async (_bot, body) => {
        if (!online) throw new TypeError("Failed to fetch");
        sent.push(body.text);
        return { id: sent.length };
      },
      retryWaitsMs: [5000],
    });

    await box.send("b1", "th-1", "Morning update").catch(() => {});
    expect(box.all()[0]?.status).toBe("waiting");
    box.close();
    tab.hidden();

    // 13 hours later, app reopens online.
    nowMs += 13 * 60 * 60 * 1000;
    online = true;
    const reopened = make({
      storage,
      now: () => new Date(nowMs),
      post: async (_bot, body) => {
        sent.push(body.text);
        return { id: sent.length };
      },
      retryWaitsMs: [20],
    });
    await settle(60);
    expect(sent).toEqual([]);
    expect(reopened.box.all()[0]?.status).toBe("failed");
    expect(reopened.box.all()[0]?.expired).toBe(true);

    const needs = needLists({ items: [], total: 0, recent: 0 }, reopened.box.all(), {}, () => "Helper", nowMs);
    expect(needs.recent).toHaveLength(1);

    // Explicit manual Retry sends it.
    reopened.box.retry("id-1");
    await settle(30);
    expect(sent).toEqual(["Morning update"]);
    expect(reopened.box.all()[0]?.status).toBe("sent");
    reopened.box.close();
  });

  test("attachments persist across reload when browser still has them, and fail safely when lost", async () => {
    const fileStore = memoryFiles();
    const storage = memory();
    const session = memory();
    let online = false;
    const posted: string[] = [];
    const blob = new Blob(["hello"], { type: "text/plain" });

    const first = make({
      storage,
      session,
      fileStore,
      post: async (_bot, body) => {
        if (!online) throw new TypeError("Failed to fetch");
        posted.push(body.text);
        return { id: posted.length };
      },
      retryWaitsMs: [5000],
    });

    await first.box.send("b1", "th-1", "See file", [{
      name: "notes.txt",
      isImage: false,
      reference: "",
      blob,
      upload: async () => {
        if (!online) throw new TypeError("Failed to fetch");
        return "[attachment:file-1]";
      },
    }]).catch(() => {});
    expect(first.box.all()[0]?.status).toBe("waiting");
    expect(fileStore.map.has("id-1")).toBe(true);
    first.box.close();
    first.tab.hidden();

    // Reload while online: files are loaded from fileStore and uploaded with the message!
    online = true;
    const second = make({
      storage,
      session,
      fileStore,
      uploadFile: async (f) => `[attachment:reloaded-${f.name}]`,
      post: async (_bot, body) => {
        posted.push(body.text);
        return { id: posted.length };
      },
      retryWaitsMs: [20],
    });
    await settle(60);
    expect(posted).toEqual(["See file\n\nAttached files:\n[attachment:reloaded-notes.txt]"]);
    expect(second.box.all()[0]?.status).toBe("sent");
    expect(fileStore.map.has("id-1")).toBe(false);
    second.box.close();

    // Now simulate lost files after reload: must NOT send words alone!
    const storage2 = memory();
    const session2 = memory();
    const emptyStore = memoryFiles();
    online = false;
    const third = make({
      storage: storage2,
      session: session2,
      fileStore: emptyStore,
      post: async (_bot, body) => {
        posted.push(body.text);
        return { id: posted.length };
      },
      retryWaitsMs: [5000],
    });
    await third.box.send("b1", "th-1", "Do not send alone", [{
      name: "photo.png",
      isImage: true,
      reference: "",
      upload: async () => { throw new TypeError("Failed to fetch"); },
    }]).catch(() => {});
    third.box.close();
    third.tab.hidden();
    await emptyStore.clear(); // browser lost the files

    const fourth = make({
      storage: storage2,
      session: session2,
      fileStore: emptyStore,
      post: async (_bot, body) => {
        posted.push(body.text);
        return { id: posted.length };
      },
      retryWaitsMs: [20],
    });
    await settle(60);
    expect(posted).toHaveLength(1); // still only the previous message!
    expect(fourth.box.all()[0]?.status).toBe("failed");
    expect(fourth.box.all()[0]?.lostFiles).toBe(true);
    fourth.box.close();
  });
});

describe("OfflineCache", () => {
  const bot = (id: string, over: Partial<BotRosterRow> = {}): BotRosterRow => ({
    id, slug: id, name: id, avatar: "H", tone: 0, role: "Helper", status: "active", archived: false,
    primary: false, label: "Running", unread: 2, preview: "Latest note", lastMessageRole: "bot",
    lastMessageAt: "2026-12-22T10:10:00Z", fromOwner: false, sender: id, goalTitle: "Active goal",
    goalStatus: "active", openGoals: 1, waiting: null, waitingGoals: 0, model: "claude/example",
    modelIsGroup: false, host: "host-1", defaultThreadId: `th-${id}`, ...over,
  });

  const threadWith = (count: number, size = 20): ThreadState => ({
    ...emptyThread(),
    ready: true,
    messages: Array.from({ length: count }, (_, i) => ({
      id: i + 1, threadId: "th-1", role: "bot", originClass: "bot",
      html: `<p>${"x".repeat(size)} ${i + 1}</p>`, turnId: "t1", createdAt: "2026-12-22T10:00:00Z",
    }) as BotStreamMessage),
    turns: [{ id: "t1", status: "running", agentId: "a1", agentUrl: "", error: "" }] as ThreadState["turns"],
    live: { t1: { turnId: "t1", agentId: "a1", text: "streaming", html: "<p>streaming</p>", doing: "Thinking", steps: [] } },
  });

  test("sanitizes live indicators out of cached roster and threads", () => {
    const cleanRow = sanitizeRosterRow(bot("helper"));
    expect(cleanRow.label).toBe("Idle");
    expect(cleanRow.goalStatus).toBe("");

    const cleanThread = sanitizeThread(threadWith(2));
    expect(cleanThread.turns).toEqual([]);
    expect(cleanThread.live).toEqual({});
    expect(cleanThread.messages).toHaveLength(2);
  });

  test("scopes cache to account, evicts LRU beyond size limit, and clears on sign-out", () => {
    const kv = memory();
    let t = 1000;
    const cache = new OfflineCache(kv, { maxBytes: 900, maxThreads: 5, now: () => t++ });
    cache.saveRoster("acct-1", [bot("helper")]);
    cache.saveThread("acct-1", "helper", "th-1", threadWith(3, 80));
    cache.saveThread("acct-1", "helper", "th-2", threadWith(3, 80));
    cache.saveThread("acct-1", "helper", "th-3", threadWith(3, 80));

    const snap = cache.load();
    expect(snap?.accountId).toBe("acct-1");
    expect(snap?.roster).toHaveLength(1);
    // Size limit evicted oldest thread(s), keeping newest!
    expect(snap?.threads["th-3"]?.messages).toHaveLength(3);
    expect(snap?.threads["th-1"]).toBeUndefined();

    // Switching to another account wipes acct-1's cached threads.
    cache.saveRoster("acct-2", [bot("other")]);
    const snap2 = cache.load();
    expect(snap2?.accountId).toBe("acct-2");
    expect(snap2?.threads["th-3"]).toBeUndefined();

    // Sign-out clears everything.
    cache.clear();
    expect(cache.load()).toBeNull();
    expect(kv.keys("cache:")).toEqual([]);
  });

  test("formats Offline. Last updated timestamp cleanly", () => {
    const iso = "2026-12-22T10:12:00";
    const text = formatOfflineUpdated(iso, new Date("2026-12-22T10:30:00"));
    expect(text).toContain("Offline. Last updated ");
    expect(text).toContain("10:12");
  });
});
