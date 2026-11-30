(() => {
  // internal/web/ts/pwa.ts
  if (!/IntelligenceAndroid\//i.test(navigator.userAgent || "") && "serviceWorker" in navigator) {
    navigator.serviceWorker.register("/sw.js", { scope: "/" }).catch(() => {});
  }
})();
