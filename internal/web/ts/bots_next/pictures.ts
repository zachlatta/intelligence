// A picture in a message: its place says that it loads, or that it did not and what to do, and a tap on it
// opens it over the chat (lightbox.ts).

import { openLightbox } from "./lightbox";

export interface Picture {
  name: string;
  /** retry loads it again. */
  retry: () => void;
  /** raw opens the file itself: its address, or a function that downloads it. */
  raw: string | (() => void);
}

function button(text: string, run: () => void): HTMLButtonElement {
  const b = document.createElement("button");
  b.type = "button";
  b.textContent = text;
  b.addEventListener("click", run);
  return b;
}

/** loading makes at say that the picture is on its way. */
export function loading(at: HTMLElement, name: string): void {
  at.dataset.picture = "loading";
  at.replaceChildren(place(`Loading ${name}…`));
}

function place(text: string): HTMLElement {
  const box = document.createElement("span");
  box.className = "picture-place";
  const words = document.createElement("span");
  words.textContent = text;
  box.setAttribute("role", "status");
  box.append(words);
  return box;
}

/** failed makes at say that the picture did not load, with a way to try again and the file itself. */
export function failed(at: HTMLElement, { name, retry, raw }: Picture): void {
  at.dataset.picture = "failed";
  const box = place(`${name} did not load.`);
  const ways = document.createElement("span");
  ways.className = "picture-ways";
  let file: HTMLElement;
  if (typeof raw === "string") {
    const a = document.createElement("a");
    a.href = raw;
    a.target = "_blank";
    a.rel = "noreferrer noopener";
    a.textContent = "Open the file";
    file = a;
  } else file = button("Download", raw);
  ways.append(button("Retry", retry), file);
  box.append(ways);
  at.replaceChildren(box);
}

/** show puts img in at, as a button that opens it; until it has loaded at says so. ready: its bytes are here, so nothing blinks. */
export function show(at: HTMLElement, img: HTMLImageElement, pic: Picture, ready: boolean, caption = false): void {
  const { name } = pic;
  loading(at, name);
  const b = button("", () => openLightbox(b, img, pic.raw));
  b.className = "picture-open";
  b.setAttribute("aria-label", `Open ${name}`);
  b.title = `Open ${name}`;
  img.alt = name;
  b.append(img);
  const shown = (): void => {
    if (at.dataset.picture === "shown") return;
    at.dataset.picture = "shown";
    const under = document.createElement("span");
    under.textContent = name;
    at.replaceChildren(b, ...(caption ? [under] : []));
  };
  img.addEventListener("load", shown);
  img.addEventListener("error", () => failed(at, pic));
  if (ready || (img.complete && img.naturalWidth)) shown();
  else at.append(b); // under its place: one that waits to be near the screen loads only when it is laid out
}

/** sharedPictures makes the pictures that root's message links to (transcriptview.go) open over the chat too. */
export function sharedPictures(root: HTMLElement): void {
  for (const img of root.querySelectorAll<HTMLImageElement>("a > img.shared-image")) {
    const at = document.createElement("span");
    at.className = "shared-picture";
    const name = img.alt || "image";
    const pic: Picture = {
      name,
      raw: img.src,
      retry: () => {
        const again = img.cloneNode() as HTMLImageElement;
        again.loading = "eager";
        show(at, again, pic, false);
      },
    };
    img.parentElement?.replaceWith(at);
    show(at, img, pic, false);
  }
}
