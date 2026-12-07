// Agent transcript page: side panels (workspace agents & git diff), chat box, dictation,
// transcript search/toggles, live block polling, and agent resource refresh.

const isWorking = (st: string | undefined): boolean => st === "running" || st === "initializing";

interface DiffLine {
  type: "add" | "remove" | "context" | "header";
  content: string;
}

interface DiffHunk {
  oldStart: number;
  newStart: number;
  lines?: DiffLine[];
}

interface DiffFile {
  path: string;
  oldPath?: string;
  isNew?: boolean;
  isDeleted?: boolean;
  status?: string;
  additions: number;
  deletions: number;
  hunks?: DiffHunk[];
}

type DiffRow = [string | null, boolean, unknown, number, number, DiffFile[], string];

// The side panels: the workspace's agents (left) and its diff (right). Each opens and closes with
// its buttons or [ and ], and is remembered; on a narrow screen they lie over the page, one at a
// time, and start closed. Both read through the read-only SQL API.
(() => {
  const body = document.body;
  const names = ["side", "diff"] as const;
  type PanelName = (typeof names)[number];
  const narrow = matchMedia("(max-width: 63.99rem)");
  const isOpen = (name: string): boolean => body.classList.contains(name + "-open");

  const sql = async (query: string): Promise<unknown[][]> => {
    const res = await fetch("/api/sql", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ query }),
    });
    const out = (await res.json()) as { rows?: unknown[][]; error?: string };
    if (!res.ok) throw new Error(out.error || res.statusText);
    return out.rows ?? [];
  };

  const el = <K extends keyof HTMLElementTagNameMap>(
    tag: K,
    cls?: string,
    text?: string | number | null,
  ): HTMLElementTagNameMap[K] => {
    const e = document.createElement(tag);
    if (cls) e.className = cls;
    if (text != null) e.textContent = String(text);
    return e;
  };

  function set(name: PanelName, open: boolean, remember: boolean): void {
    if (!document.getElementById(name)) return;
    body.classList.toggle(name + "-open", open);
    document.querySelectorAll('[data-panel="' + name + '"]').forEach((b) => b.setAttribute("aria-expanded", String(open)));
    if (remember && !narrow.matches) localStorage.setItem("panel-" + name, open ? "1" : "0");
    if (open && narrow.matches) names.filter((n) => n !== name && isOpen(n)).forEach((n) => set(n, false, false));
    if (open) void (name === "diff" ? loadDiff() : loadAgents());
  }

  document.querySelectorAll<HTMLElement>("[data-panel]").forEach((b) => {
    b.addEventListener("click", () => {
      const panel = b.dataset.panel as PanelName | undefined;
      if (panel === "side" || panel === "diff") set(panel, !isOpen(panel), true);
    });
  });

  document.addEventListener("keydown", (e) => {
    if (
      e.metaKey ||
      e.ctrlKey ||
      e.altKey ||
      (e.target instanceof Element && e.target.closest("input, textarea, select, [contenteditable]"))
    ) {
      return;
    }
    if (e.key === "[") set("side", !isOpen("side"), true);
    else if (e.key === "]") set("diff", !isOpen("diff"), true);
    else if (e.key === "Escape" && narrow.matches) names.forEach((n) => set(n, false, false));
  });

  // The workspace's agents, re-read while the panel is open.
  const side = document.getElementById("side");
  const list = document.getElementById("agentlist");
  let agentsBusy = false;

  async function loadAgents(): Promise<void> {
    if (!side || !list || agentsBusy || !isOpen("side") || document.hidden) return;
    agentsBusy = true;
    try {
      const rows = (await sql(side.dataset.agentsSql ?? "")) as [string, string, string, boolean, string | null][];
      const ids = new Set(rows.map((r) => r[0]));
      list.replaceChildren(
        ...rows.map(([id, title, status, attn, parent]) => {
          const a = el("a", (parent && ids.has(parent) ? "sub " : "") + (attn ? "attn" : ""));
          a.href = "/hosts/" + (side.dataset.host ?? "") + "/agents/" + id;
          a.title = title || "(untitled)";
          if (id === side.dataset.current) a.setAttribute("aria-current", "page");
          const working = status === "running" || status === "initializing";
          const mark = el("span", working ? "spinner" : "dot " + status);
          if (working) mark.style.color = "var(--accent)";
          a.append(mark, el("span", "atitle", title || "(untitled)"), el("span", "astatus", attn ? "needs you" : status));
          return a;
        }),
      );
    } catch {
      /* keep the list as it was */
    } finally {
      agentsBusy = false;
    }
  }
  setInterval(() => void loadAgents(), 15000);

  // The diff: read when its time changes; each file's lines are drawn when it is first opened.
  const pane = document.getElementById("diff");
  const dbody = document.getElementById("diffbody");
  const totals = document.getElementById("difftotals");
  const when = document.getElementById("diffwhen");
  const stat = document.getElementById("diffstat");
  const fold = document.getElementById("difffold");
  const opened = new Map<string, boolean>(); // path -> open, as the reader left it
  let stamp: string | null | undefined;
  let diffBusy = false;
  let at: number | null = null;

  const ago = (t: number): string => {
    const s = Math.max(0, Math.round((Date.now() - t) / 1000));
    return s < 60
      ? s + "s ago"
      : s < 3600
        ? Math.floor(s / 60) + "m ago"
        : s < 86400
          ? Math.floor(s / 3600) + "h ago"
          : Math.floor(s / 86400) + "d ago";
  };

  const showWhen = (): void => {
    if (!when) return;
    when.textContent = at ? " · read " + ago(at) : "";
    when.title = at ? new Date(at).toLocaleString() : "";
  };
  if (pane) setInterval(showWhen, 10000);

  const counts = (a: number, d: number): HTMLSpanElement => {
    const s = el("span");
    s.append(el("span", "add", "+" + a), " ", el("span", "del", "−" + d));
    return s;
  };

  function lines(f: DiffFile): HTMLDivElement {
    const wrap = el("div", "dscroll");
    const table = el("table", "dtable");
    const tb = el("tbody");
    const signMap: Record<string, string> = { add: "+", remove: "-", context: " " };
    for (const h of f.hunks || []) {
      let o = h.oldStart;
      let n = h.newStart;
      for (const l of h.lines || []) {
        const tr = el("tr", l.type);
        const sign = signMap[l.type];
        const lo = l.type === "add" || l.type === "header" ? "" : o++;
        const ln = l.type === "remove" || l.type === "header" ? "" : n++;
        tr.append(el("td", "ln", lo), el("td", "ln", ln), el("td", "code", sign === undefined ? l.content : sign + l.content));
        tb.append(tr);
      }
    }
    table.append(tb);
    wrap.append(table);
    return wrap;
  }

  function file(f: DiffFile, open: boolean): HTMLDetailsElement {
    const d = el("details", "dfile");
    const s = el("summary");
    const kind: "A" | "D" | "R" | "M" = f.isNew ? "A" : f.isDeleted ? "D" : f.oldPath && f.oldPath !== f.path ? "R" : "M";
    const k = el("span", "dkind " + kind, kind);
    k.title = { A: "added", D: "deleted", R: "renamed", M: "modified" }[kind];
    const p = el("span", "dpath");
    const cut = f.path.lastIndexOf("/") + 1;
    p.title = (kind === "R" ? f.oldPath + " → " : "") + f.path;
    if (kind === "R") p.append(el("span", "ddir", f.oldPath + " → "));
    p.append(el("span", "ddir", f.path.slice(0, cut)), f.path.slice(cut));
    const c = el("span", "dcount");
    c.append(counts(f.additions, f.deletions));
    s.append(k, p, c);
    d.append(s);
    d.dataset.path = f.path;
    const draw = (): void => {
      if (d.dataset.drawn) return;
      d.dataset.drawn = "1";
      d.append(
        f.status === "binary"
          ? el("p", "dnote", "Binary file.")
          : f.status === "too_large"
            ? el("p", "dnote", "Too large to show here.")
            : lines(f),
      );
    };
    d.addEventListener("toggle", () => {
      opened.set(f.path, d.open);
      if (d.open) draw();
    });
    if (open) {
      d.open = true;
      draw();
    }
    return d;
  }

  function render(row: DiffRow | undefined): void {
    if (!dbody || !totals) return;
    const keep = dbody.scrollTop;
    if (!row) {
      at = null;
      totals.textContent = "";
      dbody.replaceChildren(el("p", "dnote", "No diff yet: the host sends it with its next read."));
      showWhen();
      return;
    }
    const [error, tooLarge, , additions, deletions, files, collected] = row;
    at = Date.parse(collected);
    showWhen();
    totals.replaceChildren(files.length + (files.length === 1 ? " file · " : " files · "), counts(additions, deletions));
    if (stat) stat.replaceChildren(counts(additions, deletions));
    if (error) {
      dbody.replaceChildren(el("p", "dnote bad", "Paseo could not read this diff: " + error));
      return;
    }
    if (tooLarge) {
      dbody.replaceChildren(el("p", "dnote", "This diff is too large for Paseo to show."));
      return;
    }
    if (!files.length) {
      dbody.replaceChildren(el("p", "dnote", "No changes against the base branch."));
      return;
    }
    const size = files.reduce((n, f) => n + (f.hunks || []).reduce((m, h) => m + (h.lines || []).length, 0), 0);
    const openAll = size <= 3000 && fold?.dataset.folded !== "1";
    dbody.replaceChildren(...files.map((f) => file(f, opened.has(f.path) ? !!opened.get(f.path) : openAll)));
    dbody.scrollTop = keep;
  }

  async function loadDiff(force?: boolean): Promise<void> {
    if (!pane || !dbody || diffBusy || !isOpen("diff") || document.hidden) return;
    diffBusy = true;
    try {
      const [s] = await sql(pane.dataset.stampSql ?? "");
      const nextStamp = s ? (s[0] as string | null) : null;
      if (!force && stamp !== undefined && nextStamp === stamp) return;
      const [row] = s ? ((await sql(pane.dataset.diffSql ?? "")) as DiffRow[]) : [];
      stamp = row ? row[6] : null;
      render(row);
    } catch (err) {
      dbody.replaceChildren(
        el("p", "dnote bad", "Could not read the diff: " + (err instanceof Error ? err.message : String(err))),
      );
    } finally {
      diffBusy = false;
    }
  }
  setInterval(() => void loadDiff(), 5000);
  document.addEventListener("visibilitychange", () => {
    void loadDiff();
    void loadAgents();
  });

  fold?.addEventListener("click", () => {
    if (!dbody) return;
    const close = (fold.textContent ?? "").startsWith("Collapse");
    fold.dataset.folded = close ? "1" : "";
    fold.textContent = close ? "Expand all" : "Collapse all";
    dbody.querySelectorAll<HTMLDetailsElement>("details.dfile").forEach((d) => {
      d.open = !close;
      if (d.dataset.path) opened.set(d.dataset.path, !close);
    });
  });

  // Each panel as it was left; at first the agents open on a wide screen, and the diff on a wider one.
  const defaults: Record<PanelName, boolean> = { side: true, diff: matchMedia("(min-width: 90rem)").matches };
  for (const name of names) {
    const kept = localStorage.getItem("panel-" + name);
    set(name, !narrow.matches && (kept === null ? defaults[name] : kept === "1"), false);
  }
})();

// The chat box writes through the commands API (send_message with a behavior) and reads back the
// messages not yet delivered through the read-only SQL API.
(() => {
  const form = document.getElementById("chat") as HTMLFormElement | null;
  if (!form) return;
  const text = form.elements.namedItem("text") as HTMLTextAreaElement;
  const images = globalThis.imageAttachments ? globalThis.imageAttachments(text, form) : null;
  let sending = false;
  const hint = document.getElementById("chat-hint")!;
  const pendingList = document.getElementById("pending")!;
  const { commands = "", agent = "", pendingSql = "", queueTtl = "" } = form.dataset;
  const steerButton = form.querySelector<HTMLButtonElement>("[data-behavior=steer]")!;
  const draftKey = "chat-draft:" + agent;
  const defaultHint = hint.textContent ?? "";
  const sent = new Map<string, string>(); // command id -> text, until it is delivered or fails
  const label: Record<string, string> = { steer: "steering", interrupt: "interrupting", queue: "queued" };

  text.value = sessionStorage.getItem(draftKey) || "";
  text.addEventListener("input", () => sessionStorage.setItem(draftKey, text.value));

  const say = (msg?: string, warn?: boolean): void => {
    hint.textContent = msg || defaultHint;
    hint.className = "hint" + (warn ? " warn" : "");
  };
  const setStatus = (st: string | undefined): void => {
    if (st !== undefined) form.dataset.status = st;
    // on an agent between turns every message starts one; "Steer" only means something mid-turn
    steerButton.textContent = isWorking(st) ? "Steer" : "Send";
  };
  setStatus(form.dataset.status);
  document.addEventListener("agentstatus", (e) => setStatus((e as CustomEvent<string>).detail));

  // The working indicator and the tab title follow the agent's status; the indicator counts the turn's time.
  const indicator = document.getElementById("working")!;
  const since = document.getElementById("working-for")!;
  const baseTitle = document.title.replace(/^● /, "");
  const elapsed = (s: number): string =>
    s < 60
      ? s + "s"
      : s < 3600
        ? Math.floor(s / 60) + "m " + (s % 60) + "s"
        : Math.floor(s / 3600) + "h " + Math.floor((s % 3600) / 60) + "m";
  const tick = (): void => {
    const t = Date.parse(since.dataset.since || "");
    since.textContent =
      indicator.hidden || Number.isNaN(t) ? "" : "· " + elapsed(Math.max(0, Math.floor((Date.now() - t) / 1000)));
  };
  const showWorking = (st: string | undefined): void => {
    const on = isWorking(st);
    if (on && indicator.hidden) since.dataset.since ||= new Date().toISOString();
    if (!on) delete since.dataset.since;
    indicator.hidden = !on;
    document.title = (on ? "● " : "") + baseTitle;
    tick();
  };
  showWorking(form.dataset.status);
  document.addEventListener("agentstatus", (e) => showWorking((e as CustomEvent<string>).detail));
  setInterval(tick, 1000);

  async function sql(query: string): Promise<unknown[][]> {
    const res = await fetch("/api/sql", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ query }),
    });
    const body = (await res.json()) as { rows?: unknown[][]; error?: string };
    if (!res.ok) throw new Error(body.error || "SQL query failed");
    return body.rows ?? [];
  }

  let refreshing = false;
  let timer: ReturnType<typeof setTimeout> | undefined;
  async function refresh(): Promise<void> {
    if (refreshing) return;
    refreshing = true;
    try {
      const rows = (await sql(pendingSql)) as [string, string, string, string][];
      pendingList.replaceChildren(
        ...rows.map(([, msg, behavior, status]) => {
          const li = document.createElement("li");
          const t = document.createElement("span");
          const s = document.createElement("span");
          t.className = "ptext";
          t.textContent = msg;
          t.title = msg;
          s.className = "pstate";
          s.textContent =
            behavior === "queue" && status === "running"
              ? "queued, waiting for the turn to end"
              : status === "queued"
                ? (label[behavior] ?? behavior) + ", waiting for the host"
                : (label[behavior] ?? behavior) + "…";
          li.append(t, s);
          return li;
        }),
      );
      pendingList.hidden = rows.length === 0;
      const still = new Set(rows.map((r) => r[0]));
      for (const [id, msg] of sent) {
        if (still.has(id)) continue;
        sent.delete(id);
        const [row] = (await sql("SELECT status, error FROM commands WHERE id = '" + id + "'")) as [string, string][];
        if (row && row[0] !== "succeeded") {
          say("Not sent: " + (row[1] || "the command " + row[0]), true);
          if (!text.value.trim()) {
            text.value = msg;
            sessionStorage.setItem(draftKey, msg);
          }
        } else {
          document.dispatchEvent(new Event("chatdelivered"));
        }
      }
      if (timer !== undefined) clearTimeout(timer);
      if (rows.length || sent.size) timer = setTimeout(() => void refresh(), 2000);
    } catch (err) {
      say(err instanceof Error ? err.message : String(err), true);
    } finally {
      refreshing = false;
    }
  }
  void refresh();

  // One send at a time: while one is in flight (its buttons disabled) a key or a click sends nothing,
  // nor does a behaviour whose button is disabled.
  async function send(behavior: string): Promise<void> {
    if (sending || form!.querySelector<HTMLButtonElement>("[data-behavior=" + behavior + "]")?.disabled) return;
    const msg = text.value;
    if (!msg.trim() && !images?.hasImages()) {
      text.focus();
      return;
    }
    sending = true;
    images?.setDisabled(true);
    const buttons = form!.querySelectorAll<HTMLButtonElement>("button");
    buttons.forEach((b) => {
      b.disabled = true;
    });
    say("Sending…");
    try {
      const message = images?.hasImages() ? await images.prompt(msg) : msg;
      const body: Record<string, unknown> = { kind: "send_message", args: { agentId: agent, text: message, behavior } };
      if (behavior === "queue") body.ttl = queueTtl;
      const res = await fetch(commands, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(body),
      });
      if (res.status === 401) {
        location.href = "/login?next=" + encodeURIComponent(location.pathname);
        return;
      }
      if (!res.ok) throw new Error((await res.text()).trim() || res.statusText);
      const { id } = (await res.json()) as { id: string };
      if (!/^[0-9a-f-]{36}$/.test(id)) throw new Error("the server returned a bad command id");
      sent.set(id, message);
      images?.clear();
      text.value = "";
      sessionStorage.removeItem(draftKey);
      say();
      void refresh();
    } catch (err) {
      say("Not sent: " + (err instanceof Error ? err.message : String(err)), true);
    } finally {
      sending = false;
      images?.setDisabled(false);
      buttons.forEach((b) => {
        b.disabled = false;
      });
      text.focus();
    }
  }

  form.addEventListener("submit", (e) => {
    e.preventDefault();
    const submitter = e.submitter as HTMLElement | null;
    void send(submitter?.dataset.behavior || "steer");
  });
  text.addEventListener("keydown", (e) => {
    if (e.key !== "Enter" || e.shiftKey || e.isComposing) return;
    e.preventDefault();
    if (e.repeat) return; // a held key sends once
    void send(e.altKey ? "queue" : e.metaKey || e.ctrlKey ? "interrupt" : "steer");
  });

  if (typeof window.dictation === "function" && form.dataset.dictation) {
    window.dictation({
      text,
      tokenPath: form.dataset.dictation,
      mic: document.getElementById("dictate"),
      row: form.querySelector(".chatbar"),
      label: () => steerButton.textContent ?? "",
      send: () => form.requestSubmit(steerButton),
      warn: (msg: string) => {
        hint.textContent = msg;
        hint.className = "hint warn";
      },
    });
  }
})();

// Transcript toggles, search, scroll-to-latest, live polling, and resource refresh.
(() => {
  const body = document.body;
  const main = document.getElementById("transcript");
  if (!main) return;
  const nearBottom = (): boolean => window.innerHeight + window.scrollY > document.body.scrollHeight - 200;
  const toBottom = (): void => window.scrollTo({ top: document.body.scrollHeight });

  // Times in the reader's zone (localtime.js, which also catches what is added later).
  const localize = (root: Node): void => globalThis.localTime?.scan(root);

  // Thinking and tool toggles, remembered.
  document.querySelectorAll<HTMLElement>("[data-toggle]").forEach((b) => {
    const k = "hide-" + (b.dataset.toggle ?? "");
    const set = (on: boolean): void => {
      body.classList.toggle(k, !on);
      b.setAttribute("aria-pressed", String(on));
    };
    set(localStorage.getItem(k) !== "1");
    b.onclick = () => {
      const on = b.getAttribute("aria-pressed") !== "true";
      set(on);
      localStorage.setItem(k, on ? "0" : "1");
    };
  });

  const expand = document.getElementById("expand");
  if (expand) {
    expand.onclick = () => {
      const open = (expand.textContent ?? "").startsWith("Expand");
      main.querySelectorAll<HTMLDetailsElement>("details").forEach((d) => {
        d.open = open;
      });
      if (expand.firstChild) expand.firstChild.textContent = open ? "Collapse" : "Expand";
    };
  }

  // Search: blocks without the text hide; matches are marked, and folded ones holding a match open.
  const search = document.getElementById("search") as HTMLInputElement | null;
  const hits = document.getElementById("hits");
  const unmark = (): void => {
    main.querySelectorAll("mark").forEach((m) => {
      const p = m.parentNode;
      m.replaceWith(m.textContent ?? "");
      p?.normalize();
    });
  };
  const mark = (root: Node, q: string): number => {
    const w = document.createTreeWalker(root, NodeFilter.SHOW_TEXT);
    const found: Text[] = [];
    for (let t = w.nextNode(); t && found.length < 400; t = w.nextNode()) {
      if ((t as Text).data.toLowerCase().includes(q)) found.push(t as Text);
    }
    let n = 0;
    found.forEach((t) => {
      const lower = t.data.toLowerCase();
      const frag = document.createDocumentFragment();
      let i = 0;
      let j: number;
      while ((j = lower.indexOf(q, i)) >= 0) {
        frag.append(t.data.slice(i, j));
        const m = document.createElement("mark");
        m.textContent = t.data.slice(j, j + q.length);
        frag.append(m);
        i = j + q.length;
        n++;
      }
      frag.append(t.data.slice(i));
      t.replaceWith(frag);
    });
    return n;
  };
  // The page renders the latest entries; a button above them loads the page before, which brings
  // its own button when more remain. The reader stays where they were.
  let loading: Promise<boolean> | undefined;
  const loadEarlier = (): Promise<boolean> => {
    loading ??= (async (): Promise<boolean> => {
      const btn = main.querySelector<HTMLButtonElement>(":scope > button.earlier");
      if (!btn) return false;
      btn.disabled = true;
      try {
        const r = await fetch((main.dataset.base ?? "") + "/blocks?before=" + (btn.dataset.before ?? ""), { cache: "no-store" });
        if (!r.ok) return false;
        if (r.headers.get("X-Epoch") !== main.dataset.epoch) {
          location.reload();
          return false;
        }
        const tpl = document.createElement("template");
        tpl.innerHTML = await r.text();
        localize(tpl.content);
        const below = document.body.scrollHeight - window.scrollY;
        btn.replaceWith(tpl.content);
        window.scrollTo({ top: document.body.scrollHeight - below });
        return true;
      } finally {
        btn.disabled = false;
        loading = undefined;
      }
    })();
    return loading;
  };
  main.addEventListener("click", (ev) => {
    if (ev.target instanceof Element && ev.target.closest("button.earlier")?.parentElement === main) {
      void loadEarlier().then((more) => {
        if (more) filter();
      });
    }
  });
  // A search looks through the whole transcript: it loads every earlier page first, then searches
  // again (once: a page that fails to load waits for the next keystroke).
  let loadingAll = false;
  const loadAll = async (): Promise<void> => {
    if (loadingAll) return;
    loadingAll = true;
    try {
      while (await loadEarlier()) {
        /* the next page */
      }
      filter();
    } finally {
      loadingAll = false;
    }
  };

  let timer: ReturnType<typeof setTimeout> | undefined;
  const filter = (): void => {
    const q = (search?.value || "").trim().toLowerCase();
    if (q && !loadingAll && main.querySelector(":scope > button.earlier")) void loadAll();
    unmark();
    let blocks = 0;
    let marks = 0;
    main.querySelectorAll<HTMLElement>(".blk").forEach((b) => {
      const hit = !q || (b.textContent ?? "").toLowerCase().includes(q);
      b.classList.toggle("miss", !hit);
      if (hit && q) {
        blocks++;
        b.querySelectorAll<HTMLDetailsElement>("details").forEach((d) => {
          if ((d.textContent ?? "").toLowerCase().includes(q)) d.open = true;
        });
        if (marks < 2000) marks += mark(b, q);
      }
    });
    if (hits) hits.textContent = q ? blocks + (blocks === 1 ? " match" : " matches") : "";
  };
  if (search) {
    search.oninput = () => {
      if (timer !== undefined) clearTimeout(timer);
      timer = setTimeout(filter, 150);
    };
  }

  // Jump to the latest entry.
  const latest = document.getElementById("latest");
  const showLatest = (): void => {
    if (latest) latest.style.display = nearBottom() ? "none" : "block";
  };
  if (latest) latest.onclick = toBottom;
  window.addEventListener("scroll", showLatest, { passive: true });
  if (!location.hash) toBottom();
  showLatest();

  // Live: re-fetch from the last block's start (it may still be growing) and replace from there.
  // A delivered message on a page that is not live (a closed agent, which it opens again) reloads it.
  if (!main.dataset.live) {
    document.addEventListener("chatdelivered", () => setTimeout(() => location.reload(), 1500));
    return;
  }
  document.addEventListener("chatdelivered", () => setTimeout(() => void poll(), 300));
  const status = document.getElementById("status");
  let busy = false;
  const poll = async (): Promise<void> => {
    if (busy || document.hidden) return;
    busy = true;
    try {
      const blocks = main.querySelectorAll<HTMLElement>(":scope > .blk");
      const lastBlock = blocks[blocks.length - 1];
      const from = lastBlock ? lastBlock.dataset.seq ?? "0" : "0";
      const r = await fetch((main.dataset.base ?? "") + "/blocks?from=" + from, { cache: "no-store" });
      if (!r.ok) return;
      if (r.headers.get("X-Epoch") !== main.dataset.epoch) {
        location.reload();
        return;
      }
      const st = r.headers.get("X-Agent-Status");
      if (st && status) {
        status.className = "pill " + st;
        status.innerHTML = (isWorking(st) ? '<span class="spinner"></span>' : '<span class="dot ' + st + '"></span>') + st;
      }
      if (st) document.dispatchEvent(new CustomEvent("agentstatus", { detail: st }));
      const html = await r.text();
      const stick = nearBottom();
      const tpl = document.createElement("template");
      tpl.innerHTML = html;
      const open = new Set(
        [...main.querySelectorAll<HTMLDetailsElement>("details[open]")].map(
          (d) => d.closest<HTMLElement>("[data-seq]")?.dataset.seq + ":" + d.className,
        ),
      );
      blocks.forEach((b) => {
        if (Number(b.dataset.seq) >= Number(from)) b.remove();
      });
      main.querySelector(".empty")?.remove();
      tpl.content.querySelectorAll<HTMLDetailsElement>("details").forEach((d) => {
        if (open.has(d.closest<HTMLElement>("[data-seq]")?.dataset.seq + ":" + d.className)) d.open = true;
      });
      localize(tpl.content);
      main.append(tpl.content);
      filter();
      if (stick) toBottom();
      showLatest();
    } finally {
      busy = false;
    }
  };
  setInterval(() => void poll(), 4000);
  document.addEventListener("visibilitychange", () => void poll());

  // The agent's resources: the host reports each minute, so re-read them once a minute.
  setInterval(async () => {
    const cur = document.getElementById("resources");
    if (!(cur instanceof HTMLDetailsElement) || document.hidden) return;
    const r = await fetch((main.dataset.base ?? "") + "/resources", { cache: "no-store" });
    if (!r.ok) return;
    const tpl = document.createElement("template");
    tpl.innerHTML = await r.text();
    const next = tpl.content.firstElementChild;
    if (next instanceof HTMLDetailsElement) {
      next.open = cur.open;
      cur.replaceWith(next);
    }
  }, 60000);
})();
