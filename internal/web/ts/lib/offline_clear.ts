// Clears the device-cached offline copy (cache:*) and offline shell cache on sign-out, 401, or
// /login open, and notifies all open tabs so they cancel pending writes and stop caching.
// Intentionally preserves unsent messages (out:*), drafts (draft:*), and queued attachment blobs
// so an ended session does not destroy words the user wrote; another account signing in drops
// other accounts' bots via keepBots.

/** SHELL_CACHE holds the offline Bots shell; sw.js, which cannot import, names it too. */
export const SHELL_CACHE = "intelligence-shell-v1";
const CACHE_PREFIX = "bots-next:cache:";
const SIGNOUT_SENTINEL = "bots-next:signout-signal";
const CHANNEL_NAME = "intelligence-offline";
const LOCAL_EVENT = "intelligence:offline-cleared";

function notifyCleared(): void {
  try {
    window.dispatchEvent(new CustomEvent(LOCAL_EVENT));
  } catch {
    // non-window environment
  }
  try {
    if (typeof BroadcastChannel !== "undefined") {
      const ch = new BroadcastChannel(CHANNEL_NAME);
      ch.postMessage({ type: "cleared" });
      ch.close();
    }
  } catch {
    // BroadcastChannel unavailable
  }
  try {
    localStorage.setItem(SIGNOUT_SENTINEL, String(Date.now()));
    localStorage.removeItem(SIGNOUT_SENTINEL);
  } catch {
    // storage disabled
  }
}

/** subscribeOfflineClear runs fn when this tab or any other tab clears the offline cache (sign-out / 401). */
export function subscribeOfflineClear(fn: () => void): () => void {
  const cleanups: (() => void)[] = [];
  if (typeof window !== "undefined") {
    const onLocal = (): void => fn();
    const onStorage = (e: StorageEvent): void => {
      if (e.key === SIGNOUT_SENTINEL || e.key === null) fn();
    };
    window.addEventListener(LOCAL_EVENT, onLocal);
    window.addEventListener("storage", onStorage);
    cleanups.push(() => {
      window.removeEventListener(LOCAL_EVENT, onLocal);
      window.removeEventListener("storage", onStorage);
    });
  }
  try {
    if (typeof BroadcastChannel !== "undefined") {
      const ch = new BroadcastChannel(CHANNEL_NAME);
      ch.onmessage = (e) => {
        if ((e.data as { type?: string } | null)?.type === "cleared") fn();
      };
      cleanups.push(() => ch.close());
    }
  } catch {
    // BroadcastChannel unavailable
  }
  return () => {
    for (const c of cleanups) c();
  };
}

export async function clearOfflineData(): Promise<void> {
  notifyCleared();
  try {
    const keys = Object.keys(localStorage).filter((k) => k.startsWith(CACHE_PREFIX));
    for (const k of keys) localStorage.removeItem(k);
  } catch {
    // storage disabled
  }
  if (typeof caches !== "undefined") {
    await caches.delete(SHELL_CACHE).catch(() => {});
  }
}
