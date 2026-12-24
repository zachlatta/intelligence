// The Remove button of a host on the account page (button.remove[data-host]): a dialog
// (#remove-host) that says the saved agent chats are deleted, and how many, and offers Archive as
// the way to keep them. Archive calls POST /api/hosts/{host}/archived, Remove DELETE /api/hosts/{host}.
import { setHostArchived } from "./hostarchive";

const chats = (n: number): string => (n === 1 ? "1 saved agent chat" : n.toLocaleString("en-US") + " saved agent chats");

export const removeWarning = (host: string, saved: number, archived: boolean): string =>
  "Its key stops working and everything " +
  host +
  " reported is deleted for good" +
  (saved > 0 ? ", including " + chats(saved) : ". It has no saved agent chats") +
  ". " +
  (saved > 0 ? (archived ? "It is archived, which keeps them. " : "To keep them, archive the host instead. ") : "") +
  "A removed host can only join again with a new code.";

export function wireHostRemoveButtons(root: Document, out: HTMLElement | null, reload: () => void = () => location.reload()): void {
  const dialog = root.getElementById("remove-host") as HTMLDialogElement | null;
  if (!dialog) return;
  const part = <T extends HTMLElement>(name: string): T => dialog.querySelector<T>("[data-part=" + name + "]")!;
  const archive = part<HTMLButtonElement>("archive");
  const remove = part<HTMLButtonElement>("remove");
  const progress = part<HTMLElement>("progress");
  let host = "";

  for (const b of root.querySelectorAll<HTMLButtonElement>("button.remove[data-host]")) {
    b.addEventListener("click", () => {
      host = b.dataset.host ?? "";
      const saved = Number(b.dataset.chats ?? "0");
      const archived = b.dataset.archived === "true";
      part("title").textContent = "Remove " + host + "?";
      part("warning").textContent = removeWarning(host, saved, archived);
      remove.textContent = saved > 0 ? "Remove and delete " + chats(saved).replace(" saved agent", "") : "Remove";
      archive.hidden = archived;
      progress.textContent = "";
      dialog.showModal();
    });
  }
  part("cancel").addEventListener("click", () => dialog.close());
  archive.addEventListener("click", () => {
    archive.disabled = true;
    void setHostArchived(host, true, progress, reload).finally(() => {
      archive.disabled = false;
    });
  });
  remove.addEventListener("click", () => {
    remove.disabled = true;
    void (async () => {
      const res = await fetch("/api/hosts/" + encodeURIComponent(host), { method: "DELETE" });
      if (res.ok) {
        dialog.close();
        if (out) out.textContent = "";
        reload();
        return;
      }
      progress.className = "progress warn";
      progress.textContent = (await res.text()).trim();
    })().finally(() => {
      remove.disabled = false;
    });
  });
}
