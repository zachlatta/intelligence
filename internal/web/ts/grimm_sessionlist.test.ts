import { describe, expect, test } from "bun:test";
import { tick } from "./testutil/dom.ts";
import { loadGrimm } from "./testutil/grimm.ts";

// grimm.js on the start page: renaming a session from the Active sessions list.

const PAGE = `<body><ul class="g-session-list">
  <li class="g-sl-row" data-session="s1"><span class="g-sl-main"><a class="g-sl-link" href="/grimm/s1">app</a> <span class="muted">host-1 · /w/app</span></span><button type="button" class="btn sm ghost g-sl-rename" aria-label="Rename app">Rename</button></li>
  <li class="g-sl-row" data-session="s2"><span class="g-sl-main"><a class="g-sl-link" href="/grimm/s2">desk</a> <span class="muted">host-1 · /w/desk</span></span><button type="button" class="btn sm ghost g-sl-rename" aria-label="Rename desk">Rename</button></li>
</ul></body>`;

interface Put { url: string; method: string; body: unknown }

function load(status = 204) {
  const puts: Put[] = [];
  const env = loadGrimm(PAGE, {
    url: "https://intelligence.test/",
    fetch: async (url: string, opts: { method?: string; body?: string }) => {
      puts.push({ url, method: opts.method || "GET", body: JSON.parse(opts.body || "{}") });
      if (status >= 400) return { ok: false, status, headers: new Headers({ "content-type": "application/json" }), json: async () => ({ error: "the server is down" }), text: async () => JSON.stringify({ error: "the server is down" }) };
      return { ok: true, status, headers: new Headers(), json: async () => ({}), text: async () => "" };
    },
  });
  const d = env.dom.document;
  const q = <T extends Element = HTMLElement>(sel: string): T => {
    const n = d.querySelector(sel);
    if (!n) throw new Error("missing " + sel);
    return n as unknown as T;
  };
  const row = (id: string) => q(`.g-sl-row[data-session="${id}"]`);
  const submit = async (id: string) => {
    q(`.g-sl-row[data-session="${id}"] .g-sl-form`).dispatchEvent(new env.dom.window.Event("submit", { cancelable: true }) as unknown as Event);
    await tick(5);
  };
  const key = (id: string, k: string) => {
    q(`.g-sl-row[data-session="${id}"] .g-sl-input`).dispatchEvent(new env.dom.window.KeyboardEvent("keydown", { key: k, bubbles: true, cancelable: true }) as unknown as Event);
  };
  return { env, d, q, row, submit, key, puts };
}

describe("Active sessions list rename", () => {
  test("Rename opens a name box with the current name; Enter saves and the row shows the new name", async () => {
    const { env, q, row, submit, puts } = load();
    try {
      q<HTMLButtonElement>('.g-sl-row[data-session="s1"] .g-sl-rename').click();
      const input = q<HTMLInputElement>('.g-sl-row[data-session="s1"] .g-sl-input');
      expect(input.value).toBe("app");
      expect(q('.g-sl-row[data-session="s1"] .g-sl-main').hidden).toBe(true);
      input.value = "  Launch plan  ";
      await submit("s1");
      expect(puts).toEqual([{ url: "/api/grimm/sessions/s1", method: "PUT", body: { title: "Launch plan" } }]);
      expect(row("s1").querySelector(".g-sl-form")).toBeNull();
      expect(q('.g-sl-row[data-session="s1"] .g-sl-link').textContent).toBe("Launch plan");
      expect(q('.g-sl-row[data-session="s1"] .g-sl-main').hidden).toBe(false);
      expect(q('.g-sl-row[data-session="s1"] .g-sl-rename').getAttribute("aria-label")).toBe("Rename Launch plan");
      // the other row is untouched
      expect(q('.g-sl-row[data-session="s2"] .g-sl-link').textContent).toBe("desk");
    } finally {
      await env.dom.cleanup();
    }
  });

  test("a blank name is refused in place and Escape puts the row back unsaved", async () => {
    const { env, q, row, submit, key, puts } = load();
    try {
      q<HTMLButtonElement>('.g-sl-row[data-session="s2"] .g-sl-rename').click();
      const input = q<HTMLInputElement>('.g-sl-row[data-session="s2"] .g-sl-input');
      input.value = "   ";
      await submit("s2");
      expect(puts).toEqual([]);
      expect(q('.g-sl-row[data-session="s2"] .g-sl-error').textContent).toBe("Enter a name.");
      // The server counts bytes: 101 characters that are 203 bytes are refused before any PUT.
      input.value = "é".repeat(100) + "€";
      await submit("s2");
      expect(puts).toEqual([]);
      expect(q('.g-sl-row[data-session="s2"] .g-sl-error').textContent).toBe("Keep the name to 200 bytes or fewer.");
      input.value = "Something else";
      key("s2", "Escape");
      expect(row("s2").querySelector(".g-sl-form")).toBeNull();
      expect(q('.g-sl-row[data-session="s2"] .g-sl-link').textContent).toBe("desk");
      expect(puts).toEqual([]);
    } finally {
      await env.dom.cleanup();
    }
  });

  test("an API failure keeps the box open with the error and the old name", async () => {
    const { env, q, submit, puts } = load(500);
    try {
      q<HTMLButtonElement>('.g-sl-row[data-session="s1"] .g-sl-rename').click();
      q<HTMLInputElement>('.g-sl-row[data-session="s1"] .g-sl-input').value = "New name";
      await submit("s1");
      expect(puts.length).toBe(1);
      expect(q('.g-sl-row[data-session="s1"] .g-sl-error').textContent).toContain("Could not rename");
      expect(q('.g-sl-row[data-session="s1"] .g-sl-link').textContent).toBe("app");
    } finally {
      await env.dom.cleanup();
    }
  });

  test("opening a second row closes the first", async () => {
    const { env, q, row } = load();
    try {
      q<HTMLButtonElement>('.g-sl-row[data-session="s1"] .g-sl-rename').click();
      q<HTMLButtonElement>('.g-sl-row[data-session="s2"] .g-sl-rename').click();
      expect(row("s1").querySelector(".g-sl-form")).toBeNull();
      expect(row("s2").querySelector(".g-sl-form")).not.toBeNull();
    } finally {
      await env.dom.cleanup();
    }
  });
});
