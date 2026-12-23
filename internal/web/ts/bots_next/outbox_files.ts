// Persists attached file blobs for queued outbox messages in IndexedDB so they survive a reload
// while offline. Everything here is best-effort: if IndexedDB is unavailable or cleared, the
// outbox falls back to marking the message's files as lost instead of sending text alone.

import type { OutboxFileStore, StoredOutboxFile } from "./outbox";

export const OUTBOX_FILES_DB = "intelligence-outbox";
const STORE = "files";

function openDB(): Promise<IDBDatabase | null> {
  if (typeof indexedDB === "undefined") return Promise.resolve(null);
  return new Promise((resolve) => {
    try {
      const req = indexedDB.open(OUTBOX_FILES_DB, 1);
      req.onupgradeneeded = () => {
        if (!req.result.objectStoreNames.contains(STORE)) req.result.createObjectStore(STORE);
      };
      req.onsuccess = () => resolve(req.result);
      req.onerror = () => resolve(null);
    } catch {
      resolve(null);
    }
  });
}

function run<T>(mode: IDBTransactionMode, fn: (store: IDBObjectStore) => IDBRequest<T>): Promise<T | null> {
  return openDB().then((db) => {
    if (!db) return null;
    return new Promise<T | null>((resolve) => {
      try {
        const tx = db.transaction(STORE, mode);
        const req = fn(tx.objectStore(STORE));
        req.onsuccess = () => resolve(req.result ?? null);
        req.onerror = () => resolve(null);
        tx.oncomplete = () => db.close();
        tx.onabort = () => { db.close(); resolve(null); };
      } catch {
        db.close();
        resolve(null);
      }
    });
  });
}

export function indexedDBFileStore(): OutboxFileStore {
  return {
    async save(clientId: string, files: StoredOutboxFile[]): Promise<void> {
      if (!files.length) return;
      await run("readwrite", (s) => s.put(files, clientId));
    },
    async load(clientId: string): Promise<StoredOutboxFile[] | null> {
      const got = await run<StoredOutboxFile[]>("readonly", (s) => s.get(clientId));
      return Array.isArray(got) && got.length > 0 ? got : null;
    },
    async drop(clientId: string): Promise<void> {
      await run("readwrite", (s) => s.delete(clientId));
    },
    async clear(): Promise<void> {
      await run("readwrite", (s) => s.clear());
    },
  };
}

export function clearOutboxFilesDB(): Promise<void> {
  if (typeof indexedDB === "undefined") return Promise.resolve();
  return new Promise((resolve) => {
    try {
      const req = indexedDB.deleteDatabase(OUTBOX_FILES_DB);
      req.onsuccess = () => resolve();
      req.onerror = () => resolve();
      req.onblocked = () => resolve();
    } catch {
      resolve();
    }
  });
}
