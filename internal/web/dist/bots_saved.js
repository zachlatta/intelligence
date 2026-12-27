(() => {
  // internal/web/ts/bots_next/details.ts
  var START = "<div data-details><p>Details</p>";
  var END = "</div>";
  function splitDetails(html) {
    const at = html.indexOf(START);
    if (at < 0 || !html.endsWith(END))
      return { view: html, details: "" };
    return { view: html.slice(0, at), details: html.slice(at + START.length, -END.length) };
  }

  // internal/web/ts/bots_next/html.ts
  var ARRIVE_MS = 600;
  var AT_START = -Infinity;
  var shown = new WeakMap;
  function source(n) {
    return n.nodeType === 1 ? n.outerHTML : `${n.nodeType}:${n.textContent ?? ""}`;
  }
  function patchHTML(el, html, { dress = (n) => n, soft } = {}) {
    const tpl = document.createElement("template");
    tpl.innerHTML = html;
    const next = [...tpl.content.childNodes];
    const sources = next.map(source);
    const was = shown.get(el);
    const now = performance.now();
    const fresh = soft === "all" || soft === "new" && was ? now : AT_START;
    const nodes = [];
    const since = [];
    const added = [];
    next.forEach((n, i) => {
      const old = was?.nodes[i];
      since.push(old ? was?.since[i] ?? AT_START : fresh);
      if (old && was?.source[i] === sources[i]) {
        nodes.push(old);
        return;
      }
      const mine = dress(document.importNode(n, true));
      arrive(mine, now - (since[i] ?? AT_START));
      if (old)
        old.replaceWith(mine);
      else
        el.append(mine);
      nodes.push(mine);
      added.push(mine);
    });
    for (const extra of was?.nodes.slice(next.length) ?? [])
      extra.remove();
    shown.set(el, { source: sources, nodes, since });
    return added;
  }
  function arrive(n, age) {
    if (age >= ARRIVE_MS || !(n instanceof HTMLElement))
      return;
    n.classList.add("arriving");
    if (age > 0)
      n.style.animationDelay = `${-Math.round(age)}ms`;
    setTimeout(() => {
      n.classList.remove("arriving");
      n.style.animationDelay = "";
    }, ARRIVE_MS - age + 50);
  }

  // internal/web/ts/lib/offline_clear.ts
  var SHELL_CACHE = "intelligence-shell-v1";

  // internal/web/ts/bots_next/attachments.ts
  var MAX_FILE = 4 * 1024 * 1024;
  var MAX_TOTAL = 8 * 1024 * 1024;
  var previews = new Map;

  // internal/web/ts/bots_next/outbox.ts
  var EXPIRE_MS = 12 * 60 * 60 * 1000;

  // internal/web/ts/bots_next/memory.ts
  var PREFIX = "bots-next:";
  function browserStore(s) {
    return {
      keys(prefix) {
        try {
          return Object.keys(s()).filter((k) => k.startsWith(PREFIX + prefix)).map((k) => k.slice(PREFIX.length));
        } catch {
          return [];
        }
      },
      read(key) {
        try {
          const raw = s().getItem(PREFIX + key);
          return raw === null ? null : JSON.parse(raw);
        } catch {
          return null;
        }
      },
      write(key, value) {
        try {
          if (value === null || Array.isArray(value) && !value.length) {
            s().removeItem(PREFIX + key);
            return true;
          }
          s().setItem(PREFIX + key, JSON.stringify(value));
          return true;
        } catch {
          return false;
        }
      }
    };
  }
  class ScrollPlaces {
    store;
    byThread;
    constructor(store) {
      this.store = store;
      this.byThread = new Map(store.read("scroll") ?? []);
    }
    get(threadId) {
      return this.byThread.get(threadId) ?? { end: true };
    }
    set(threadId, place) {
      if (place.end)
        this.byThread.delete(threadId);
      else
        this.byThread.set(threadId, place);
    }
    save() {
      this.store.write("scroll", [...this.byThread]);
    }
  }

  // internal/web/ts/bots_next/boot.ts
  var BOOT = {
    version: "",
    account: "",
    roster: { bots: [] },
    needs: { items: [], total: 0, recent: 0 },
    presets: [],
    dictation: "",
    pingMs: 30000
  };
  var NEEDS = BOOT.needs;
  var NEED = {
    kind: "",
    id: "",
    botId: "",
    threadId: "",
    asker: "",
    askerKind: "",
    askerVerified: false,
    askerRunId: "",
    askerHost: "",
    askerClaimed: "",
    reason: "",
    operation: "",
    groupKey: "",
    groupCount: 0,
    botUpdate: null,
    text: "",
    action: "",
    revision: 0,
    askedAt: "",
    older: false,
    adviceBotName: "",
    adviceVerdict: "",
    adviceReason: "",
    adviceAboutSelf: false,
    fromPrimaryBot: false,
    waiting: 0,
    link: "",
    postId: "",
    postBotName: "",
    postText: "",
    postRequestId: ""
  };
  var PRESET = { key: "", label: "", template: "", emoji: "", role: "" };
  var BOT = {
    id: "",
    slug: "",
    name: "",
    avatar: "",
    tone: 0,
    avatarShape: "",
    avatarColor: "",
    role: "",
    status: "",
    archived: false,
    primary: false,
    label: "",
    unread: 0,
    preview: "",
    lastMessageRole: "",
    lastMessageAt: null,
    fromOwner: false,
    sender: "",
    goalTitle: "",
    goalStatus: "",
    runningGoals: [],
    openGoals: 0,
    waiting: null,
    waitingGoals: 0,
    model: "",
    modelIsGroup: false,
    host: "",
    defaultThreadId: ""
  };
  var alike = (v, like) => like === null ? v !== undefined : v !== null && typeof v === typeof like && Array.isArray(v) === Array.isArray(like);
  function completeBoot(raw) {
    let complete = true;
    const fill = (from, defaults) => {
      const has = typeof from === "object" ? from : null;
      const out = { ...defaults, ...has };
      for (const key of Object.keys(defaults)) {
        if (alike(has?.[key], defaults[key]))
          continue;
        out[key] = defaults[key];
        complete = false;
      }
      return out;
    };
    const whole = (rows, like) => {
      const kept = rows.filter((r) => r && Object.keys(like).every((key) => alike(r[key], like[key])));
      if (kept.length < rows.length)
        complete = false;
      return kept;
    };
    const boot = fill(raw, BOOT);
    const { bots } = fill(boot.roster, BOOT.roster);
    const needs = fill(boot.needs, NEEDS);
    return {
      boot: {
        ...boot,
        roster: { bots: bots.map((b) => fill(b, BOT)).filter((b) => b.id && b.slug && b.defaultThreadId) },
        needs: { ...needs, items: whole(needs.items, NEED) },
        presets: whole(boot.presets, PRESET),
        outliner: typeof boot.outliner === "string" ? boot.outliner : undefined
      },
      complete
    };
  }

  // internal/web/ts/bots_next/chatstate.ts
  function emptyThread() {
    return {
      ready: false,
      messages: [],
      turns: [],
      starts: [],
      stops: [],
      bot: null,
      live: {},
      posted: {},
      firstId: 0,
      lastId: 0,
      unreadId: 0,
      latestId: 0,
      older: "",
      newer: "",
      windowed: false,
      windowHasNew: false,
      pagedBefore: 0,
      open: { id: 0, jump: false, n: 0 }
    };
  }
  var RUNNING = new Set(["starting", "running"]);
  var ENDED = new Set(["succeeded", "failed", "canceled"]);
  var cutShort = (x) => (x.status === "canceled" || x.status === "failed") && Boolean(x.work);
  var PAST_TURNS = 100;
  function pastTurns(turns, newer = new Set) {
    return turns.filter((x) => (x.status === "succeeded" && x.work || cutShort(x)) && !newer.has(x.id)).slice(0, PAST_TURNS);
  }

  // internal/web/ts/bots_next/offline_cache.ts
  var META_KEY = "cache:meta";
  var THREAD_PREFIX = "cache:thread:";
  var DEFAULT_MAX_BYTES = 1500000;
  var DEFAULT_MAX_THREADS = 15;
  var MAX_CACHED_MESSAGES = 100;
  var DEFAULT_DEBOUNCE_MS = 2500;
  var encoder = new TextEncoder;
  var jsonBytes = (value) => encoder.encode(JSON.stringify(value)).length;
  var SAVED_CHATS = "/__offline_has_copy";
  var telling = Promise.resolve();
  function tellSavedChats(chats) {
    if (typeof caches === "undefined")
      return Promise.resolve();
    telling = telling.then(async () => {
      const c = await caches.open(SHELL_CACHE);
      if (chats)
        await c.put(SAVED_CHATS, new Response(JSON.stringify({ chats }), { headers: { "Content-Type": "application/json" } }));
      else
        await c.delete(SAVED_CHATS);
    }).catch(() => {});
    return telling;
  }
  function sanitizeRosterRow(b) {
    return {
      ...b,
      label: b.archived ? "Archived" : b.status === "paused" ? "Paused" : "Idle",
      goalStatus: "",
      runningGoals: [],
      waiting: null,
      waitingGoals: 0
    };
  }
  function withoutBackground({ background: _, ...bot }) {
    return bot;
  }
  function sanitizeThread(t) {
    const messages = t.messages.slice(-MAX_CACHED_MESSAGES);
    const theirs = new Set(messages.map((m) => m.turnId));
    const since = messages[0]?.createdAt ?? "";
    return {
      ready: true,
      messages,
      turns: pastTurns(t.turns).filter((x) => theirs.has(x.id) || !x.messageIds?.length && Date.parse(x.createdAt) >= Date.parse(since)).map((x) => ({ ...x, canRetry: false })),
      starts: [],
      stops: t.stops,
      bot: t.bot ? { ...withoutBackground(t.bot), activeTurnId: "", activeTurnStatus: "", queuedTurns: 0, workingThreads: [], goals: [] } : null,
      live: {},
      posted: {},
      firstId: messages[0]?.id ?? 0,
      lastId: messages[messages.length - 1]?.id ?? 0,
      unreadId: 0,
      latestId: messages[messages.length - 1]?.id ?? 0,
      older: "",
      newer: "",
      windowed: false,
      windowHasNew: false,
      pagedBefore: 0,
      open: { id: 0, jump: false, n: 0 }
    };
  }
  var record = (v) => v !== null && typeof v === "object" && !Array.isArray(v) ? v : null;
  var texts = (v, ...keys) => keys.every((k) => typeof v[k] === "string");
  var isRef = (v) => {
    const r = record(v);
    return r !== null && typeof r.id === "number" && texts(r, "threadId");
  };
  var isStop = (v) => {
    const r = record(v);
    return r !== null && typeof r.messageId === "number" && texts(r, "turnId", "at");
  };
  var isRequest = (v) => {
    const r = record(v);
    return r !== null && texts(r, "kind", "id");
  };
  function completePost(raw) {
    const p = record(raw);
    if (!p || !texts(p, "id", "reason", "status", "title"))
      return;
    return { ...p, about: Array.isArray(p.about) ? p.about.filter(isRef) : [], asked: isRef(p.asked) ? p.asked : undefined, request: isRequest(p.request) ? p.request : undefined };
  }
  function completeMessage(raw) {
    const m = record(raw);
    if (!m || typeof m.id !== "number" || m.id <= 0 || !texts(m, "threadId", "role", "html", "createdAt"))
      return null;
    const cards = (Array.isArray(m.cards) ? m.cards : []).filter((c) => {
      const card = record(c);
      return card !== null && texts(card, "id", "server", "resourceUri", "appUrl");
    });
    const text = (k) => typeof m[k] === "string" ? m[k] : "";
    const post = completePost(m.post);
    const copyOf = isRef(m.copyOf) ? m.copyOf : undefined;
    const whole = cards.length === (Array.isArray(m.cards) ? m.cards.length : 0) && Boolean(post) === Boolean(m.post) && Boolean(copyOf) === Boolean(m.copyOf);
    return {
      ...m,
      originClass: text("originClass"),
      author: text("author"),
      sender: text("sender"),
      body: text("body"),
      turnId: text("turnId"),
      fromOwner: typeof m.fromOwner === "boolean" ? m.fromOwner : m.role === "user",
      cards,
      post,
      copyOf,
      rev: whole && typeof m.rev === "string" ? m.rev : undefined
    };
  }
  var isTurn = (v) => {
    const r = record(v);
    return r !== null && texts(r, "id", "status", "host", "agentId", "agentUrl", "createdAt") && record(r.work) !== null;
  };
  function completeThread(raw, latest) {
    const t = record(raw);
    if (!t || !Array.isArray(t.messages))
      return null;
    let messages = [];
    for (const saved of latest ? t.messages.slice(-latest) : t.messages) {
      const m = completeMessage(saved);
      if (!m)
        messages = [];
      else if (m.id > (messages[messages.length - 1]?.id ?? 0))
        messages.push(m);
    }
    const saved = record(t.bot);
    const bot = saved && { ...saved, posts: (Array.isArray(saved.posts) ? saved.posts : []).flatMap((p) => completePost(p) ?? []) };
    return { ...sanitizeThread({ ...emptyThread(), messages, bot, turns: Array.isArray(t.turns) ? t.turns.filter(isTurn) : [], stops: Array.isArray(t.stops) ? t.stops.filter(isStop) : [] }), ready: false, updating: true };
  }
  class OfflineCache {
    store;
    maxBytes;
    maxThreads;
    debounceMs;
    now;
    pendingRoster = null;
    pendingThreads = new Map;
    debounceTimer;
    idleHandle;
    disabled = false;
    constructor(store, opts = {}) {
      this.store = store;
      this.maxBytes = opts.maxBytes ?? DEFAULT_MAX_BYTES;
      this.maxThreads = opts.maxThreads ?? DEFAULT_MAX_THREADS;
      this.debounceMs = opts.debounceMs ?? DEFAULT_DEBOUNCE_MS;
      this.now = opts.now ?? (() => Date.now());
    }
    disable() {
      this.disabled = true;
      this.clear();
    }
    readMeta() {
      const m = record(this.store.read(META_KEY));
      if (!m || typeof m.accountId !== "string" || !m.accountId || !Array.isArray(m.roster))
        return null;
      const threads = (Array.isArray(m.threads) ? m.threads : []).flatMap((raw) => {
        const t = record(raw);
        if (!t || !texts(t, "threadId", "botId"))
          return [];
        return [{
          threadId: String(t.threadId),
          botId: String(t.botId),
          accessedAt: Number(t.accessedAt) || 0,
          bytes: Number(t.bytes) || 0,
          ...typeof t.asOf === "string" && { asOf: t.asOf },
          ...Array.isArray(t.messages) && { messages: t.messages.filter((id) => typeof id === "number") }
        }];
      });
      return { accountId: m.accountId, savedAt: typeof m.savedAt === "string" ? m.savedAt : "", roster: m.roster, threads };
    }
    writeMeta(meta) {
      meta.savedAt = new Date(this.now()).toISOString();
      if (this.store.write(META_KEY, meta) === false) {
        tellSavedChats(null);
        return;
      }
      const chats = meta.threads.flatMap((t) => {
        const bot = meta.roster.find((b) => b.id === t.botId);
        if (!bot || t.messages?.length === 0)
          return [];
        return [{ bots: bot.archived ? [bot.id] : [bot.slug, bot.id], thread: t.threadId, main: bot.defaultThreadId === t.threadId, messages: t.messages ?? [] }];
      });
      tellSavedChats(chats);
    }
    ensureAccount(accountId) {
      const existing = this.readMeta();
      if (existing?.accountId === accountId)
        return existing;
      if (this.store.read(META_KEY))
        this.clear();
      return { accountId, savedAt: new Date(this.now()).toISOString(), roster: [], threads: [] };
    }
    scheduleRoster(accountId, roster) {
      if (this.disabled || !accountId)
        return;
      this.pendingRoster = { accountId, roster };
      this.scheduleFlush();
    }
    scheduleThread(accountId, botId, threadId, thread, asOf = "") {
      if (this.disabled || !accountId || !threadId || !thread.ready || thread.windowed)
        return;
      this.pendingThreads.set(threadId, { accountId, botId, thread, asOf });
      this.scheduleFlush();
    }
    scheduleFlush() {
      if (this.debounceTimer !== undefined || this.idleHandle !== undefined)
        return;
      this.debounceTimer = setTimeout(() => {
        this.debounceTimer = undefined;
        if (typeof globalThis.requestIdleCallback === "function") {
          this.idleHandle = globalThis.requestIdleCallback(() => {
            this.idleHandle = undefined;
            this.flush();
          }, { timeout: 2000 });
        } else {
          this.flush();
        }
      }, this.debounceMs);
    }
    flush() {
      if (this.disabled) {
        this.pendingRoster = null;
        this.pendingThreads.clear();
        return;
      }
      if (this.debounceTimer !== undefined) {
        clearTimeout(this.debounceTimer);
        this.debounceTimer = undefined;
      }
      if (this.idleHandle !== undefined && typeof globalThis.cancelIdleCallback === "function") {
        globalThis.cancelIdleCallback(this.idleHandle);
        this.idleHandle = undefined;
      }
      const r = this.pendingRoster;
      this.pendingRoster = null;
      if (r)
        this.saveRoster(r.accountId, r.roster);
      if (this.pendingThreads.size) {
        const entries = [...this.pendingThreads.entries()];
        this.pendingThreads.clear();
        for (const [threadId, item] of entries) {
          this.saveThread(item.accountId, item.botId, threadId, item.thread, item.asOf);
        }
      }
    }
    saveRoster(accountId, roster) {
      if (this.disabled || !accountId)
        return;
      const meta = this.ensureAccount(accountId);
      const botIds = new Set(roster.map((b) => b.id));
      const kept = [];
      for (const t of meta.threads) {
        if (botIds.has(t.botId))
          kept.push(t);
        else
          this.store.write(THREAD_PREFIX + t.threadId, null);
      }
      meta.roster = roster.map(sanitizeRosterRow);
      meta.threads = kept;
      this.writeMeta(meta);
    }
    saveThread(accountId, botId, threadId, thread, asOf = "") {
      if (this.disabled || !accountId || !threadId || !thread.ready || thread.windowed)
        return;
      const meta = this.ensureAccount(accountId);
      const clean = sanitizeThread(thread);
      const bytes = jsonBytes(clean);
      if (bytes > this.maxBytes)
        return;
      const rest = meta.threads.filter((t) => t.threadId !== threadId);
      rest.push({ threadId, botId, accessedAt: this.now(), bytes, messages: clean.messages.map((m) => m.id), asOf });
      rest.sort((a, b) => a.accessedAt - b.accessedAt);
      let total = rest.reduce((sum, t) => sum + t.bytes, 0);
      while (rest.length > 1 && (total > this.maxBytes || rest.length > this.maxThreads)) {
        const evicted = rest.shift();
        if (!evicted)
          break;
        total -= evicted.bytes;
        this.store.write(THREAD_PREFIX + evicted.threadId, null);
      }
      const wroteThread = this.store.write(THREAD_PREFIX + threadId, clean) !== false;
      if (!wroteThread)
        return;
      meta.threads = rest;
      this.writeMeta(meta);
    }
    roomAhead(threads, threadId, asOf) {
      const was = threads.find((t) => t.threadId === threadId);
      if (was?.asOf === asOf)
        return null;
      const share = this.maxBytes / this.maxThreads;
      const left = this.maxBytes - threads.reduce((sum, t) => sum + t.bytes, 0);
      if (was)
        return { room: Math.min(left + was.bytes, Math.max(share, was.bytes)), was };
      if (threads.length < this.maxThreads && left >= share)
        return { room: share };
      let evict;
      let oldest = Date.parse(asOf);
      for (const t of threads) {
        if (!t.accessedAt && t.asOf && Date.parse(t.asOf) < oldest) {
          evict = t;
          oldest = Date.parse(t.asOf);
        }
      }
      return evict ? { room: Math.min(share, left + evict.bytes), evict } : null;
    }
    lacks(accountId, threadId, asOf) {
      const meta = this.readMeta();
      return !this.disabled && !!accountId && !!asOf && (!meta || meta.accountId === accountId) && !!this.roomAhead(meta?.threads ?? [], threadId, asOf);
    }
    saveAhead(accountId, botId, threadId, thread, asOf) {
      if (!accountId || !thread.ready || thread.windowed || !this.lacks(accountId, threadId, asOf))
        return false;
      const meta = this.ensureAccount(accountId);
      const space = this.roomAhead(meta.threads, threadId, asOf);
      if (!space)
        return false;
      const { room, was, evict } = space;
      const clean = sanitizeThread(thread);
      let left = room - jsonBytes({ ...clean, messages: [] });
      const from = clean.messages.findLastIndex((m) => (left -= jsonBytes(m) + 1) < 0) + 1;
      const some = sanitizeThread({ ...clean, messages: clean.messages.slice(from) });
      const bytes = jsonBytes(some);
      if (!some.messages.length || bytes > room || this.store.write(THREAD_PREFIX + threadId, some) === false)
        return false;
      if (evict)
        this.store.write(THREAD_PREFIX + evict.threadId, null);
      const others = meta.threads.filter((t) => t !== was && t !== evict);
      meta.threads = [...others, { threadId, botId, accessedAt: was?.accessedAt ?? 0, bytes, messages: some.messages.map((m) => m.id), asOf }];
      this.writeMeta(meta);
      return true;
    }
    load(at, latest) {
      const meta = this.readMeta();
      if (!meta)
        return null;
      const threads = {};
      const bot = at && (meta.roster.find((b) => !b.archived && b.slug === at.bot) ?? meta.roster.find((b) => b.id === at.bot));
      const only = at && (at.thread || bot?.defaultThreadId);
      for (const entry of meta.threads) {
        if (at && (entry.threadId !== only || entry.botId !== bot?.id))
          continue;
        const t = completeThread(this.store.read(THREAD_PREFIX + entry.threadId), latest);
        if (t && (!at || t.messages.length))
          threads[entry.threadId] = t;
      }
      if (at && !Object.keys(threads).length)
        return null;
      return {
        accountId: meta.accountId,
        savedAt: meta.savedAt,
        roster: completeBoot({ roster: { bots: meta.roster } }).boot.roster.bots.map(sanitizeRosterRow),
        threads
      };
    }
    loadThread(accountId, botId, threadId) {
      if (this.disabled || !accountId)
        return null;
      const meta = this.readMeta();
      if (meta?.accountId !== accountId || !meta.threads.some((t) => t.threadId === threadId && t.botId === botId))
        return null;
      const t = completeThread(this.store.read(THREAD_PREFIX + threadId));
      return t?.messages.length ? t : null;
    }
    clear() {
      this.pendingRoster = null;
      this.pendingThreads.clear();
      if (this.debounceTimer !== undefined) {
        clearTimeout(this.debounceTimer);
        this.debounceTimer = undefined;
      }
      if (this.idleHandle !== undefined && typeof globalThis.cancelIdleCallback === "function") {
        globalThis.cancelIdleCallback(this.idleHandle);
        this.idleHandle = undefined;
      }
      for (const k of this.store.keys("cache:")) {
        this.store.write(k, null);
      }
      tellSavedChats(null);
    }
  }

  // internal/web/ts/bots_next/router.ts
  var BASE = "/bots";
  var TABS = ["goals", "pages", "memory", "skills", "routines", "settings"];
  var ROSTER = { bot: "", thread: "", message: 0, find: "", page: "", tab: "", creating: false, about: false, needs: false, channels: false, channel: "", topic: "" };
  var CHANNELS = "channels";
  function parseRoute(url) {
    const parts = url.pathname.slice(BASE.length).split("/").filter(Boolean).map(decode);
    const q = new URLSearchParams(url.search);
    const tab = url.hash.replace(/^#/, "");
    const bot = parts[0] ?? "";
    if (bot === CHANNELS)
      return { ...ROSTER, channels: true, channel: parts[1] ?? "", topic: parts[1] ? parts[2] ?? "" : "" };
    const message = bot && /^[1-9]\d{0,14}$/.test(q.get("message") ?? "") ? Number(q.get("message")) : 0;
    return {
      ...ROSTER,
      bot,
      thread: bot ? (q.get("thread") ?? "").toLowerCase() : "",
      message,
      find: message ? (q.get("find") ?? "").slice(0, 200) : "",
      page: parts[1] === "pages" ? parts[2] ?? "" : "",
      tab: bot && TABS.includes(tab) ? tab : "",
      creating: !bot && q.get("new") === "1",
      about: !bot && (q.get("about") === "1" || q.get("rules") === "1"),
      needs: !bot && q.get("needs") === "1"
    };
  }
  function decode(s) {
    try {
      return decodeURIComponent(s);
    } catch {
      return s;
    }
  }

  // internal/web/ts/bots_saved.ts
  function showSaved(root) {
    const route = parseRoute(location);
    if (!route.bot || route.tab || route.page || !navigator.onLine)
      return;
    const snap = new OfflineCache(browserStore(() => localStorage)).load(route, 10);
    if (!snap)
      return;
    const bot = snap.roster.find((b) => b.id === route.bot || !b.archived && b.slug === route.bot);
    if (!bot)
      return;
    const id = route.thread || bot.defaultThreadId;
    if (!new ScrollPlaces(browserStore(() => sessionStorage)).get(id).end)
      return;
    const messages = snap.threads[id]?.messages;
    if (!messages?.length)
      return;
    if (route.message && messages.some((m) => m.id >= route.message))
      return;
    const pane = document.createElement("section");
    pane.className = "saved-chat";
    pane.inert = true;
    pane.dataset.shown = "true";
    pane.dataset.pane = id;
    const header = document.createElement("header");
    header.textContent = bot.name;
    const status = document.createElement("span");
    status.dataset.updating = "";
    status.textContent = "Updating…";
    header.append(status);
    const log = document.createElement("div");
    let size = 0;
    for (const m of messages.reverse()) {
      if (m.threadId !== id || m.betweenBots || m.cards?.length || m.post || m.role !== "bot" && !m.fromOwner)
        break;
      const html = splitDetails(m.html).view;
      if (!html)
        break;
      const row = document.createElement("article");
      row.dataset.messageId = String(m.id);
      row.className = m.role === "bot" ? "prose" : "prose on-raised";
      patchHTML(row, html);
      log.prepend(row);
      size += html.length;
      if (size >= 3000)
        break;
    }
    if (!size)
      return;
    pane.append(header, log);
    document.body.dataset.view = "chat";
    root.append(pane);
    return pane;
  }
  var root = document.getElementById("bots-next");
  if (root?.dataset.offlineShell === "saved") {
    const start = () => navigator.serviceWorker?.controller?.postMessage({ type: "start-app" });
    const pane = showSaved(root);
    if (!pane || document.visibilityState !== "visible")
      start();
    else
      requestAnimationFrame(() => setTimeout(() => {
        if (pane.isConnected)
          performance.mark("bots-saved-painted");
        start();
      }));
  }
})();
