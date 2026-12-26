// The Android WebView also needs the worker to open saved chats. Only account.ts
// offers Web Push, and it skips the app, which gets native notifications.
if ("serviceWorker" in navigator) {
  navigator.serviceWorker.register("/sw.js", { scope: "/" }).catch(() => {});
}
