// Phone push notifications and the presence heartbeat that keeps a push from going to a phone
// that is looking at the session.

import { $, el, errMsg } from "./dom";
import { S, root, toast } from "./state";

// ---------- phone push notifications, presence heartbeat, and scroll-to-reply ----------
export const pushState: {
  subId: string;
  timer: ReturnType<typeof setInterval> | null;
  bound: boolean;
} = {
  subId: (() => { try { return localStorage.getItem("intelligence.pushSubId") || ""; } catch { return ""; } })(),
  timer: null,
  bound: false,
};

export function getDeviceID(): string {
  try {
    let id = localStorage.getItem("intelligence.deviceId");
    if (!id) {
      id = (crypto?.randomUUID ? crypto.randomUUID() : ("dev-" + Math.random().toString(36).slice(2) + Date.now().toString(36)));
      localStorage.setItem("intelligence.deviceId", id);
    }
    return id;
  } catch {
    return "";
  }
}

export function isIOSPhone(): boolean {
  const ua = (typeof navigator !== "undefined" && navigator.userAgent) || "";
  return /iPhone|iPod/i.test(ua);
}

export function isStandalonePWA(): boolean {
  try {
    return (typeof window !== "undefined" && !!window.matchMedia && window.matchMedia("(display-mode: standalone)").matches)
      || (typeof navigator !== "undefined" && (navigator as Navigator & { standalone?: boolean }).standalone === true);
  } catch {
    return false;
  }
}

export function isPhoneClient(): boolean {
  const ua = (typeof navigator !== "undefined" && navigator.userAgent) || "";
  if (/iPad/i.test(ua)) return false;
  if (/iPhone|iPod/i.test(ua)) return true;
  if (/Android/i.test(ua) && /Mobile/i.test(ua)) return true;
  if (isStandalonePWA() && typeof window !== "undefined" && window.innerWidth <= 640) return true;
  return false;
}

export function b64ToBytes(str: string): Uint8Array<ArrayBuffer> {
  const pad = "=".repeat((4 - (str.length % 4)) % 4);
  const bin = atob((str + pad).replace(/-/g, "+").replace(/_/g, "/"));
  const bytes = new Uint8Array(new ArrayBuffer(bin.length));
  for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i);
  return bytes;
}


export function sendPresence(visible: boolean, focused: boolean, keepalive: boolean): void {
  if (!S.id || !pushState.subId) return;
  const body = JSON.stringify({ subscriptionId: pushState.subId, visible: !!visible, focused: !!focused });
  fetch(`/api/grimm/sessions/${S.id}/presence`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body,
    keepalive: !!keepalive,
  }).catch(() => {});
}

export function startPresenceHeartbeat(): void {
  if (!S.id || !pushState.subId) return;
  if (pushState.timer) clearInterval(pushState.timer);
  const report = (keepalive: boolean): void => {
    const vis = document.visibilityState === "visible";
    sendPresence(vis, vis && document.hasFocus(), keepalive);
  };
  report(false);
  pushState.timer = setInterval(() => {
    if (document.visibilityState === "visible") report(false);
  }, 15000);
  if (!pushState.bound) {
    pushState.bound = true;
    document.addEventListener("visibilitychange", () => report(document.visibilityState !== "visible"));
    window.addEventListener("focus", () => report(false));
    window.addEventListener("blur", () => report(false));
    window.addEventListener("pagehide", () => sendPresence(false, false, true));
  }
}

export async function syncPushSubscription(sub: PushSubscription | null): Promise<string> {
  if (!sub) return "";
  const payload = sub.toJSON();
  if (!payload || !payload.endpoint || !payload.keys) return "";
  const res = await fetch("/api/push-subscriptions", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ endpoint: payload.endpoint, keys: payload.keys }),
  });
  if (!res.ok) return "";
  const data = (await res.json()) as { id?: string };
  if (data && data.id) {
    pushState.subId = data.id;
    try { localStorage.setItem("intelligence.pushSubId", data.id); } catch {}
    startPresenceHeartbeat();
    return data.id;
  }
  return "";
}

export function renderPhonePushPrompt(mode: string, vapidKey: string): void {
  const center = $("#g-center");
  if (!center) return;
  let banner = $("#g-push-prompt");
  if (!banner) {
    banner = el("div", "g-push-prompt");
    banner.id = "g-push-prompt";
    center.prepend(banner);
  }
  banner.hidden = false;
  if (mode === "ios-a2hs") {
    banner.innerHTML = `<div class="g-push-prompt-text"><strong>Get notified when Grimm replies</strong><span>On iPhone, tap Share → <b>Add to Home Screen</b> first, then open Intelligence from your Home Screen to enable notifications.</span></div><div class="g-push-prompt-actions"><button type="button" class="btn sm ghost" id="g-push-dismiss">Dismiss</button></div>`;
  } else {
    banner.innerHTML = `<div class="g-push-prompt-text"><strong>Get notified when Grimm replies</strong><span>Notify this phone when Grimm finishes a reply or needs your approval for chats you start here.</span></div><div class="g-push-prompt-actions"><button type="button" class="btn sm primary" id="g-push-enable">Enable notifications</button><button type="button" class="btn sm ghost" id="g-push-dismiss">Dismiss</button></div>`;
  }
  $("#g-push-dismiss", banner)?.addEventListener("click", () => {
    if (banner) banner.hidden = true;
    try { sessionStorage.setItem("intelligence.pushPromptDismissed", "1"); } catch {}
  });
  const enableBtn = $<HTMLButtonElement>("#g-push-enable", banner);
  if (enableBtn) {
    enableBtn.addEventListener("click", async () => {
      enableBtn.disabled = true;
      enableBtn.textContent = "Enabling…";
      try {
        const perm = await Notification.requestPermission();
        if (perm !== "granted") {
          enableBtn.disabled = false;
          enableBtn.textContent = "Enable notifications";
          toast("Notification permission was not granted.", true);
          return;
        }
        const reg = await navigator.serviceWorker.register("/sw.js", { scope: "/" });
        await navigator.serviceWorker.ready;
        const sub = await reg.pushManager.subscribe({ userVisibleOnly: true, applicationServerKey: b64ToBytes(vapidKey) });
        const id = await syncPushSubscription(sub);
        if (!id) throw new Error("Could not save push subscription.");
        if (banner) banner.hidden = true;
        toast("Notifications enabled for this phone.");
      } catch (err) {
        enableBtn.disabled = false;
        enableBtn.textContent = "Enable notifications";
        toast("Could not enable notifications: " + errMsg(err), true);
      }
    });
  }
}

export function isAndroidNativeApp(): boolean {
  const ua = (typeof navigator !== "undefined" && navigator.userAgent) || "";
  return /IntelligenceAndroid\//i.test(ua);
}

export async function initGrimmPush(): Promise<void> {
  if (!root || !S.id || typeof navigator === "undefined" || typeof window === "undefined") return;
  if (isAndroidNativeApp()) return;
  const vapidKey = root.dataset?.vapid || "";
  const phoneNotifyOn = root.dataset?.phoneNotify !== "false";
  const dismissed = (() => { try { return sessionStorage.getItem("intelligence.pushPromptDismissed") === "1"; } catch { return false; } })();

  if ("serviceWorker" in navigator && "PushManager" in window && vapidKey) {
    try {
      const reg = await navigator.serviceWorker.register("/sw.js", { scope: "/" });
      await navigator.serviceWorker.ready;
      const existing = await reg.pushManager.getSubscription();
      if (existing) {
        await syncPushSubscription(existing);
        return;
      }
      if (isPhoneClient() && phoneNotifyOn && !dismissed && "Notification" in window && Notification.permission !== "denied") {
        renderPhonePushPrompt("enable", vapidKey);
      }
      return;
    } catch {
      // Fall through to iOS hint if applicable.
    }
  }
  if (isPhoneClient() && isIOSPhone() && !isStandalonePWA() && vapidKey && phoneNotifyOn && !dismissed) {
    renderPhonePushPrompt("ios-a2hs", vapidKey);
  }
}
