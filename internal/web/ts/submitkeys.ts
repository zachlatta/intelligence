// ⌘ Enter (macOS) or Ctrl Enter sends from any text box, on every page (the layout loads this).
// What it presses is the box's nearest form or [data-submit] ancestor:
//   form           its default (first) submit button, through form.requestSubmit, so the form's own
//                  submit handler and validation run as they would for a click
//   [data-submit]  for a box outside a form: a click on the button its selector names
// A disabled button sends nothing. Plain Enter is left alone (a textarea keeps its newline), as is
// Shift, ⌥ or a held key, and a box with its own Enter handling (the agent chat, the bot chat) that
// prevents the default.
document.addEventListener("keydown", (e: KeyboardEvent) => {
  if (e.key !== "Enter" || !(e.metaKey || e.ctrlKey) || e.shiftKey || e.altKey || e.isComposing || e.repeat || e.defaultPrevented) return;
  const target = e.target as Element | null;
  const box = target && target.closest && target.closest("textarea, input, select, [contenteditable]");
  const host = (box && box.closest("form, [data-submit]")) as HTMLElement | null;
  if (!host) return;
  e.preventDefault();
  if (host.tagName !== "FORM") {
    const b = document.querySelector(host.dataset.submit as string) as HTMLButtonElement | null;
    if (b && !b.disabled) b.click();
    return;
  }
  const form = host as HTMLFormElement;
  const b = [...form.elements].find((el) => (el as HTMLButtonElement).type === "submit") as HTMLButtonElement | undefined;
  if (b && b.disabled) return;
  form.requestSubmit(b);
});
