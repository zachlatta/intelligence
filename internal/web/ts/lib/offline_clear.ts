// Clears all device-cached Bots chats, outbox data, queued attachment blobs, and the static
// offline shell cache on sign-out so no account data remains on the device.

const SHELL_CACHE = "intelligence-shell-v1";
const OUTBOX_FILES_DB = "intelligence-outbox";
const CLEAR_PREFIXES = ["bots-next:cache:", "bots-next:out:", "bots-next:draft:"];

export async function clearOfflineData(): Promise<void> {
  try {
    const keys = Object.keys(localStorage).filter((k) => CLEAR_PREFIXES.some((p) => k.startsWith(p)));
    for (const k of keys) localStorage.removeItem(k);
  } catch {
    // storage disabled
  }
  const tasks: Promise<unknown>[] = [];
  if (typeof indexedDB !== "undefined") {
    tasks.push(
      new Promise<void>((resolve) => {
        try {
          const req = indexedDB.deleteDatabase(OUTBOX_FILES_DB);
          req.onsuccess = () => resolve();
          req.onerror = () => resolve();
          req.onblocked = () => resolve();
        } catch {
          resolve();
        }
      }),
    );
  }
  if (typeof caches !== "undefined") {
    tasks.push(caches.delete(SHELL_CACHE).catch(() => {}));
  }
  await Promise.all(tasks);
}
