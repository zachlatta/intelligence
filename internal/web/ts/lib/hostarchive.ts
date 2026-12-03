// Archive and Unarchive buttons for hosts (button[data-archive-host], button[data-unarchive-host]),
// on Host monitoring and the account page. Each calls POST /api/hosts/{host}/archived and reloads
// the page; Archive asks first. A refusal (a host with active runs answers 409) shows its reason in
// out, or in an alert when the page has no out.

export const archiveConfirm = (host: string): string =>
  "Archive " +
  host +
  "? It leaves Host monitoring, the machines page and the host pickers, and gets no new work, even if it reports again. Its key and history stay, and Unarchive brings it back.";

export async function setHostArchived(
  host: string,
  archived: boolean,
  out: HTMLElement | null,
  reload: () => void = () => location.reload(),
): Promise<boolean> {
  const res = await fetch("/api/hosts/" + encodeURIComponent(host) + "/archived", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ archived }),
  });
  if (res.ok) {
    reload();
    return true;
  }
  const text = (await res.text()).trim();
  if (out) {
    out.className = "progress warn";
    out.textContent = text;
  } else {
    alert(text);
  }
  return false;
}

// wireHostArchiveButtons makes every Archive and Unarchive button in root work.
export function wireHostArchiveButtons(
  root: ParentNode,
  out: HTMLElement | null,
  ask: (msg: string) => boolean = (msg) => confirm(msg),
): void {
  for (const b of root.querySelectorAll<HTMLButtonElement>("button[data-archive-host], button[data-unarchive-host]")) {
    b.addEventListener("click", () => {
      const archive = b.dataset.archiveHost !== undefined;
      const host = (archive ? b.dataset.archiveHost : b.dataset.unarchiveHost) ?? "";
      if (archive && !ask(archiveConfirm(host))) return;
      b.disabled = true;
      void setHostArchived(host, archive, out).finally(() => {
        b.disabled = false;
      });
    });
  }
}
