(() => {
  // internal/web/ts/submitkeys.ts
  document.addEventListener("keydown", (e) => {
    if (e.key !== "Enter" || !(e.metaKey || e.ctrlKey) || e.shiftKey || e.altKey || e.isComposing || e.repeat || e.defaultPrevented)
      return;
    const target = e.target;
    const box = target && target.closest && target.closest("textarea, input, select, [contenteditable]");
    const host = box && box.closest("form, [data-submit]");
    if (!host)
      return;
    e.preventDefault();
    if (host.tagName !== "FORM") {
      const b = document.querySelector(host.dataset.submit);
      if (b && !b.disabled)
        b.click();
      return;
    }
    const form = host;
    const b = [...form.elements].find((el) => el.type === "submit");
    if (b && b.disabled)
      return;
    form.requestSubmit(b);
  });
})();
