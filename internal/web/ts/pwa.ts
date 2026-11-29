// Register the root-scoped service worker for PWA installability and Web Push notifications.
if (!/IntelligenceAndroid\//i.test(navigator.userAgent || "") && "serviceWorker" in navigator) {
  navigator.serviceWorker.register("/sw.js", { scope: "/" }).catch(() => {});
}
