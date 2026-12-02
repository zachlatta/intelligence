(() => {
  // internal/web/ts/lib/hostarchive.ts
  var archiveConfirm = (host) => "Archive " + host + "? It leaves Host monitoring, the machines page and the host pickers, and gets no new work, even if it reports again. Its key and history stay, and Unarchive brings it back.";
  async function setHostArchived(host, archived, out, reload = () => location.reload()) {
    const res = await fetch("/api/hosts/" + encodeURIComponent(host) + "/archived", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ archived })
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
  function wireHostArchiveButtons(root, out, ask = (msg) => confirm(msg)) {
    for (const b of root.querySelectorAll("button[data-archive-host], button[data-unarchive-host]")) {
      b.addEventListener("click", () => {
        const archive = b.dataset.archiveHost !== undefined;
        const host = (archive ? b.dataset.archiveHost : b.dataset.unarchiveHost) ?? "";
        if (archive && !ask(archiveConfirm(host)))
          return;
        b.disabled = true;
        setHostArchived(host, archive, out).finally(() => {
          b.disabled = false;
        });
      });
    }
  }

  // internal/web/ts/hostresources.ts
  wireHostArchiveButtons(document, document.getElementById("archive-progress"));
})();
