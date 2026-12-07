// Small text helpers shared by the browser scripts.

const escMap: Record<string, string> = {
  "&": "&amp;",
  "<": "&lt;",
  ">": "&gt;",
  '"': "&quot;",
  "'": "&#39;",
};

/** HTML-escapes s for use in markup or an attribute. */
export function esc(s: unknown): string {
  return String(s ?? "").replace(/[&<>"']/g, (c) => escMap[c] ?? c);
}

/** Bytes as the host pages show them: 64.0 GB, 512 MB. */
export function gb(bytes: number | null | undefined): string {
  const b = typeof bytes === "number" && Number.isFinite(bytes) ? bytes : null;
  if (b === null || b < 0) return "–";
  if (b >= 1024 ** 4) return `${(b / 1024 ** 4).toFixed(2)} TB`;
  if (b >= 1024 ** 3) return `${(b / 1024 ** 3).toFixed(1)} GB`;
  if (b >= 1024 ** 2) return `${Math.round(b / 1024 ** 2)} MB`;
  return `${Math.round(b / 1024)} KB`;
}
