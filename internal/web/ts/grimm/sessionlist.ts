// The start page's Active sessions list: each row's Rename button turns the row into a name box
// (Enter or Save saves through PUT /api/grimm/sessions/{id} {"title"}, Escape or Cancel puts the
// row back unchanged). A saved name replaces the row's link text in place; the server keeps it.

import { updateGrimmSession } from "../api/grimm";
import { $, $$, el, errMsg } from "./dom";
import { renameMaxBytes, renameProblem } from "./rename";

function closeRow(row: HTMLElement, refocus: boolean): void {
  row.querySelector(".g-sl-form")?.remove();
  const main = row.querySelector<HTMLElement>(".g-sl-main");
  const btn = row.querySelector<HTMLButtonElement>(".g-sl-rename");
  if (main) main.hidden = false;
  if (btn) {
    btn.hidden = false;
    if (refocus) btn.focus();
  }
}

function openRow(row: HTMLElement): void {
  const id = row.dataset.session || "";
  const link = row.querySelector<HTMLAnchorElement>(".g-sl-link");
  const main = row.querySelector<HTMLElement>(".g-sl-main");
  const btn = row.querySelector<HTMLButtonElement>(".g-sl-rename");
  if (!id || !link || !main || !btn || row.querySelector(".g-sl-form")) return;
  // One row at a time: close any other open box.
  for (const other of $$(".g-sl-row")) if (other !== row && other.querySelector(".g-sl-form")) closeRow(other as HTMLElement, false);

  const current = (link.textContent || "").trim();
  const form = el("form", "g-sl-form") as HTMLFormElement;
  form.setAttribute("autocomplete", "off");
  const input = el("input", "g-sl-input") as HTMLInputElement;
  input.type = "text";
  input.maxLength = renameMaxBytes;
  input.value = current;
  input.spellcheck = false;
  input.setAttribute("aria-label", `New name for ${current}`);
  const save = el("button", "btn sm primary g-sl-save", "Save") as HTMLButtonElement;
  save.type = "submit";
  const cancel = el("button", "btn sm ghost g-sl-cancel", "Cancel") as HTMLButtonElement;
  cancel.type = "button";
  const err = el("p", "g-sl-error");
  err.setAttribute("role", "alert");
  form.append(input, save, cancel, err);
  main.hidden = true;
  btn.hidden = true;
  row.append(form);
  input.focus();
  input.select();

  let saving = false;
  cancel.addEventListener("click", () => closeRow(row, true));
  input.addEventListener("keydown", (e) => {
    if (e.key === "Escape") { e.preventDefault(); e.stopPropagation(); closeRow(row, true); }
  });
  input.addEventListener("input", () => { err.textContent = ""; });
  form.addEventListener("submit", async (e) => {
    e.preventDefault();
    if (saving) return;
    const problem = renameProblem(input.value);
    if (problem) { err.textContent = problem; input.focus(); return; }
    const title = input.value.trim();
    if (title === current) { closeRow(row, true); return; }
    saving = true;
    save.disabled = true;
    input.readOnly = true;
    try {
      await updateGrimmSession(id, { title });
      link.textContent = title;
      btn.setAttribute("aria-label", `Rename ${title}`);
      closeRow(row, true);
    } catch (ex) {
      err.textContent = `Could not rename: ${errMsg(ex)}`;
      input.focus();
    } finally {
      saving = false;
      save.disabled = false;
      input.readOnly = false;
    }
  });
}

export function bindSessionList(): void {
  for (const row of $$(".g-sl-row")) {
    const btn = $<HTMLButtonElement>(".g-sl-rename", row);
    btn?.addEventListener("click", () => openRow(row as HTMLElement));
  }
}
