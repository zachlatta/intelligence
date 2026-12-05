(() => {
  // internal/web/ts/api/client.ts
  class APIError extends Error {
    status;
    statusText;
    body;
    constructor(message, status, statusText, body) {
      super(message);
      this.name = "APIError";
      this.status = status;
      this.statusText = statusText;
      this.body = body;
    }
  }
  async function fetchJSON(method, path, body, opts = {}) {
    const headers = {};
    const init = { method, headers };
    if (body !== undefined) {
      headers["Content-Type"] = "application/json";
      init.body = JSON.stringify(body);
    }
    if (opts.keepalive !== undefined)
      init.keepalive = opts.keepalive;
    if (opts.credentials !== undefined)
      init.credentials = opts.credentials;
    if (opts.signal !== undefined)
      init.signal = opts.signal;
    const r = await fetch(path, init);
    if (r.status === 401 && opts.redirectOnUnauthorized) {
      if (location.pathname !== "/login") {
        location.href = "/login?next=" + encodeURIComponent(location.pathname);
      }
      throw new APIError("signed out", 401, r.statusText ?? "", null);
    }
    let rawText = "";
    let parsed = undefined;
    if (r.status !== 204) {
      if (typeof r.text === "function") {
        rawText = await r.text();
        if (rawText) {
          try {
            parsed = JSON.parse(rawText);
          } catch {
            parsed = { error: rawText };
          }
        }
      } else if (typeof r.json === "function") {
        try {
          parsed = await r.json();
        } catch {
          parsed = undefined;
        }
      }
    }
    if (!r.ok) {
      const obj = parsed && typeof parsed === "object" ? parsed : null;
      const msg = obj && typeof obj.error === "string" && obj.error || obj && typeof obj.message === "string" && obj.message || rawText || `${r.status} ${r.statusText ?? ""}`.trim();
      throw new APIError(msg, r.status, r.statusText ?? "", parsed ?? rawText);
    }
    return parsed === undefined ? {} : parsed;
  }
  async function querySQL(query, opts = {}) {
    const req = opts.limit !== undefined ? { query, limit: opts.limit } : { query };
    return fetchJSON("POST", "/api/sql", req, {
      signal: opts.signal,
      redirectOnUnauthorized: opts.redirectOnUnauthorized
    });
  }
  async function querySQLRows(query, opts = {}) {
    const res = await querySQL(query, opts);
    return res.rows || [];
  }
  function uploadAttachment(req, opts) {
    return fetchJSON("POST", "/api/attachments", req, opts);
  }
  function savePushSubscription(req) {
    return fetchJSON("POST", "/api/push-subscriptions", req);
  }

  // internal/web/ts/grimm/dom.ts
  var PROVIDER = {
    claude: "Claude",
    codex: "Codex",
    antigravity: "Antigravity"
  };
  var ICONS = {
    hire: "＋",
    say: "✉",
    peek: "\uD83D\uDC41",
    wait: "⏳",
    stop: "■",
    archive: "⌫",
    roster: "☰",
    quota: "◔",
    directive: "§",
    bus: "⇄",
    shell: "$",
    read: "\uD83D\uDCC4",
    edit: "✎",
    search: "⌕",
    tool: "•"
  };
  var $ = (sel, rootEl = document) => rootEl.querySelector(sel);
  var $$ = (sel, rootEl = document) => Array.from(rootEl.querySelectorAll(sel));
  var escMap = {
    "&": "&amp;",
    "<": "&lt;",
    ">": "&gt;",
    '"': "&quot;",
    "'": "&#39;"
  };
  function esc(s) {
    return String(s ?? "").replace(/[&<>"']/g, (c) => escMap[c] ?? c);
  }
  function errMsg(e) {
    return e instanceof Error ? e.message : String(e ?? "");
  }
  function el(tag, cls, html) {
    const e = document.createElement(tag);
    if (cls)
      e.className = cls;
    if (html !== undefined)
      e.innerHTML = html;
    return e;
  }
  function shortTime(iso) {
    return iso ? new Date(iso).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" }) : "";
  }
  function since(iso) {
    if (!iso)
      return "";
    const s = Math.max(0, (Date.now() - new Date(iso).getTime()) / 1000);
    if (s < 60)
      return `${Math.floor(s)}s`;
    if (s < 3600)
      return `${Math.floor(s / 60)}m ${Math.floor(s % 60)}s`;
    return `${Math.floor(s / 3600)}h ${Math.floor(s % 3600 / 60)}m`;
  }
  function provClass(p) {
    return p && ["claude", "codex", "antigravity"].includes(p) ? "p-" + p : "p-other";
  }
  var sqlText = (v) => "'" + String(v).replace(/'/g, "''") + "'";
  function sql(query) {
    return querySQLRows(query);
  }
  function shortModelName(model, thinking) {
    const m = String(model || "").replace(/^claude-/, "");
    const thMap = { medium: "med", high: "high", low: "low", max: "max", minimal: "min" };
    const th = thMap[String(thinking || "").toLowerCase()] || (thinking ? String(thinking) : "");
    return th ? `${m} ${th}` : m;
  }
  function shortPlanReason(reason) {
    const r = String(reason || "");
    if (/login switch/i.test(r))
      return "login switch";
    if (/unavailable/i.test(r))
      return "unavail.";
    if (/stale|unknown/i.test(r))
      return "stale";
    if (/disabled/i.test(r))
      return "disabled";
    return r.length > 16 ? r.slice(0, 15) + "…" : r;
  }
  function formatUnifiedDiff(text) {
    return String(text || "").split(`
`).map((line) => {
      let cls = "ctx";
      if (line.startsWith("@@"))
        cls = "hunk";
      else if (line.startsWith("+++") || line.startsWith("---") || line.startsWith("diff --git ") || line.startsWith("index "))
        cls = "meta";
      else if (line.startsWith("+"))
        cls = "add";
      else if (line.startsWith("-"))
        cls = "del";
      return `<span class="g-dl ${cls}">${esc(line)}</span>`;
    }).join("");
  }
  function formatBytes(n) {
    if (n == null || n < 0)
      return "";
    if (n < 1024)
      return `${n} B`;
    if (n < 1024 * 1024)
      return `${(n / 1024).toFixed(1)} KiB`;
    return `${(n / (1024 * 1024)).toFixed(2)} MiB`;
  }
  function parseLineRange(hash) {
    const m = String(hash || "").match(/^#L(\d+)(?:-L?(\d+))?$/i);
    if (!m || !m[1])
      return null;
    const start = parseInt(m[1], 10);
    const end = m[2] ? Math.max(start, parseInt(m[2], 10)) : start;
    return { start, end };
  }
  function renderCodeLines(text, range) {
    const lines = String(text ?? "").split(`
`);
    const rows = lines.map((line, idx) => {
      const n = idx + 1;
      const hi = range && n >= range.start && n <= range.end ? " hi" : "";
      return `<div class="g-fline${hi}" data-line="${n}"><span class="g-fnum">${n}</span><span class="g-ftxt">${esc(line) || " "}</span></div>`;
    }).join("");
    return `<div class="g-fcode">${rows}</div>`;
  }
  function safeRawBlobType(mediaType) {
    const base = String(mediaType || "").split(";")[0]?.trim().toLowerCase() ?? "";
    if (["image/png", "image/jpeg", "image/gif", "image/webp", "application/pdf"].includes(base))
      return base;
    return "text/plain; charset=utf-8";
  }

  // internal/web/ts/grimm/markdown.ts
  var LIST_RE = /^\s*([-*+]|\d+[.)])\s+/;
  var REL_PATH_EXT = /\.(?:md|markdown|mdx|go|js|mjs|cjs|ts|tsx|jsx|css|scss|html|htm|json|ya?ml|sql|py|sh|bash|zsh|txt|toml|rs|rb|kt|java|swift|c|h|cpp|hpp|csv|png|jpe?g|gif|webp|svg|pdf)$/i;
  function unescAttr(s) {
    return String(s ?? "").replace(/&amp;/g, "&").replace(/&#39;/g, "'").replace(/&quot;/g, '"');
  }
  function parseFileURL(raw) {
    const s = unescAttr(raw);
    let rest;
    if (s.startsWith("file:///"))
      rest = s.slice(7);
    else if (/^file:\/\/localhost\//i.test(s))
      rest = s.slice(16);
    else
      return null;
    let hash = "";
    const hashIdx = rest.indexOf("#");
    if (hashIdx >= 0) {
      const frag = rest.slice(hashIdx);
      rest = rest.slice(0, hashIdx);
      if (/^#L\d+(-L?\d+)?$/i.test(frag))
        hash = frag;
    }
    let filePath = rest;
    try {
      filePath = decodeURIComponent(rest);
    } catch (_) {}
    if (!filePath.startsWith("/") || filePath.length < 2 || filePath.includes("\x00"))
      return null;
    return { path: filePath, hash };
  }
  function fileAnchorHTML(labelHTML, info) {
    if (!info)
      return null;
    const href = `#file-${encodeURIComponent(info.path)}${info.hash || ""}`;
    return `<a class="g-file-link" href="${esc(href)}" data-file-path="${esc(info.path)}"${info.hash ? ` data-file-hash="${esc(info.hash)}"` : ""} title="${esc(info.path)}"><span class="g-file-ico" aria-hidden="true">\uD83D\uDCC4</span>${labelHTML}</a>`;
  }
  function fileLinkHTML(labelHTML, rawURL) {
    return fileAnchorHTML(labelHTML, parseFileURL(rawURL));
  }
  function resolveRelativePath(raw, baseDir) {
    const base = String(baseDir || "").replace(/\/+$/, "");
    if (!base || !base.startsWith("/"))
      return null;
    let s = unescAttr(raw).trim();
    if (!s || s.startsWith("/") || s.includes("://") || s.includes("\x00"))
      return null;
    let hash = "";
    const hashIdx = s.indexOf("#");
    if (hashIdx >= 0) {
      const frag = s.slice(hashIdx);
      s = s.slice(0, hashIdx);
      if (/^#L\d+(-L?\d+)?$/i.test(frag))
        hash = frag;
      else
        return null;
    }
    if (!s.includes("/") || !REL_PATH_EXT.test(s))
      return null;
    const parts = s.split("/");
    if (parts.some((p) => !p || p === "." || p === ".." || /[\s<>"'`]/.test(p)))
      return null;
    return { path: `${base}/${s}`, hash };
  }
  function relFileLinkHTML(labelHTML, rawPath, baseDir) {
    return fileAnchorHTML(labelHTML, resolveRelativePath(rawPath, baseDir));
  }
  function cleanUpdateBody(body) {
    let s = String(body || "").trim();
    if (!s)
      return "";
    s = s.replace(/^\[Grimm update\][^\n]*\n*/i, "");
    s = s.replace(/\n+(?:Review the update|Decide whether|Respond to the human|Report back to)[^\n]*(?:\n[^\n]*)?$/i, "");
    return s.trim();
  }
  function renderList(lines, inline) {
    const indent = (l) => (l.match(/^\s*/)?.[0] ?? "").length;
    const first = lines[0] ?? "";
    const base = indent(first);
    const ordered = /^\s*\d+[.)]\s+/.test(first);
    const items = [];
    for (const l of lines) {
      if (LIST_RE.test(l) && indent(l) <= base + 1)
        items.push({ text: l.replace(LIST_RE, ""), sub: [] });
      else if (items.length) {
        const it = items[items.length - 1];
        if (LIST_RE.test(l) || it.sub.length)
          it.sub.push(l);
        else
          it.text += " " + l.trim();
      }
    }
    const html = items.map((it) => `<li>${inline(it.text)}${it.sub.length ? renderList(it.sub, inline) : ""}</li>`).join("");
    return ordered ? `<ol>${html}</ol>` : `<ul>${html}</ul>`;
  }
  function renderMarkdown(src, names, baseDir, chipHTML) {
    const blocks = [];
    const text = String(src ?? "").replace(/```([\w-]*)\n?([\s\S]*?)```/g, (_, lang, code) => {
      const langAttr = lang ? ` data-lang="${esc(lang)}"` : "";
      blocks.push(`<pre${langAttr}><code>${esc(code.replace(/\n$/, ""))}</code></pre>`);
      return `\x00${blocks.length - 1}\x00`;
    });
    const nameRe = names && names.length ? new RegExp(`\\b(${names.map((n) => n.replace(/[-]/g, "\\-")).join("|")})\\b`, "g") : null;
    const inline = (s) => {
      const codes = [];
      s = esc(s).replace(/`([^`]+)`/g, (_, c) => {
        const rel = baseDir ? relFileLinkHTML(`<code>${c}</code>`, c, baseDir) : null;
        codes.push(rel || `<code>${c}</code>`);
        return `\x01${codes.length - 1}\x01`;
      });
      s = s.replace(/\*\*([^*]+)\*\*/g, "<strong>$1</strong>").replace(/~~([^~\n]+)~~/g, "<del>$1</del>").replace(/(^|[^*\w])\*([^*\n]+)\*(?!\w)/g, "$1<em>$2</em>").replace(/\[([^\]]+)\]\((https?:\/\/[^\s)]+)\)/g, '<a href="$2" target="_blank" rel="noopener noreferrer">$1</a>').replace(/\[([^\]]+)\]\((file:\/\/[^\s)]+)\)/g, (full, label, url) => fileLinkHTML(label, url) || full).replace(/(^|[\s(])(https?:\/\/[^\s<)]+)/g, '$1<a href="$2" target="_blank" rel="noopener noreferrer">$2</a>').replace(/(^|[\s(])(file:\/\/\/[^\s<)]+)/g, (full, pre, url) => {
        const info = parseFileURL(url);
        if (!info)
          return full;
        const name = info.path.split("/").pop() || info.path;
        return pre + (fileLinkHTML(esc(name), url) ?? full);
      });
      if (baseDir) {
        let inLink = false;
        s = s.split(/(<[^>]+>)/).map((p) => {
          if (p.startsWith("<")) {
            if (/^<a[\s>]/i.test(p))
              inLink = true;
            else if (/^<\/a>/i.test(p))
              inLink = false;
            return p;
          }
          if (inLink)
            return p;
          return p.replace(/(^|[\s(])((?:[A-Za-z0-9._-]+\/)+[A-Za-z0-9._-]+\.[A-Za-z0-9]{1,8}(?:#L\d+(?:-L?\d+)?)?)/g, (full, pre, rp) => {
            const link = relFileLinkHTML(esc(rp), rp, baseDir);
            return link ? pre + link : full;
          });
        }).join("");
      }
      if (nameRe) {
        let inLink = false;
        s = s.split(/(<[^>]+>)/).map((p) => {
          if (p.startsWith("<")) {
            if (/^<a[\s>]/i.test(p))
              inLink = true;
            else if (/^<\/a>/i.test(p))
              inLink = false;
            return p;
          }
          return inLink ? p : p.replace(nameRe, (m) => chipHTML(m));
        }).join("");
      }
      return s.replace(/\u0001(\d+)\u0001/g, (_, idx) => codes[+idx] ?? "");
    };
    const lines = text.split(`
`);
    const out = [];
    let i = 0;
    while (i < lines.length) {
      const line = lines[i] ?? "";
      let m;
      if (/^\u0000\d+\u0000$/.test(line.trim())) {
        out.push(line.trim());
        i++;
        continue;
      }
      if (/^\s*$/.test(line)) {
        i++;
        continue;
      }
      if (/^\s*(?:---+|\*\*\*+|___+)\s*$/.test(line)) {
        out.push("<hr>");
        i++;
        continue;
      }
      if ((m = line.match(/^(#{1,4})\s+(.*)$/)) && m[1] !== undefined && m[2] !== undefined) {
        out.push(`<h${m[1].length + 1}>${inline(m[2])}</h${m[1].length + 1}>`);
        i++;
        continue;
      }
      if (LIST_RE.test(line)) {
        const start = i;
        while (i < lines.length && (LIST_RE.test(lines[i] ?? "") || /^\s{2,}\S/.test(lines[i] ?? "")))
          i++;
        out.push(renderList(lines.slice(start, i), inline));
        continue;
      }
      if (/^\|.*\|\s*$/.test(line) && i + 1 < lines.length && /^\|[\s:|-]+\|\s*$/.test(lines[i + 1] ?? "")) {
        const row = (l) => l.trim().replace(/^\||\|$/g, "").split("|").map((c) => c.trim());
        const head = row(line);
        i += 2;
        const rows = [];
        while (i < lines.length && /^\|.*\|\s*$/.test(lines[i] ?? "")) {
          rows.push(row(lines[i] ?? ""));
          i++;
        }
        out.push(`<div class="g-table-wrap" role="region" aria-label="Table" tabindex="0"><table><thead><tr>${head.map((h) => `<th>${inline(h)}</th>`).join("")}</tr></thead><tbody>${rows.map((r) => `<tr>${r.map((c) => `<td>${inline(c)}</td>`).join("")}</tr>`).join("")}</tbody></table></div>`);
        continue;
      }
      if (/^>\s?/.test(line)) {
        const q = [];
        while (i < lines.length && /^>\s?/.test(lines[i] ?? "")) {
          q.push((lines[i] ?? "").replace(/^>\s?/, ""));
          i++;
        }
        out.push(`<blockquote>${inline(q.join(" "))}</blockquote>`);
        continue;
      }
      const para = [];
      while (i < lines.length && !/^\s*$/.test(lines[i] ?? "") && !/^\s*(?:---+|\*\*\*+|___+)\s*$/.test(lines[i] ?? "") && !/^(#{1,4})\s/.test(lines[i] ?? "") && !LIST_RE.test(lines[i] ?? "") && !/^\u0000\d+\u0000$/.test((lines[i] ?? "").trim())) {
        para.push(lines[i] ?? "");
        i++;
      }
      out.push(`<p>${para.map(inline).join("<br>")}</p>`);
    }
    return out.join("").replace(/\u0000(\d+)\u0000/g, (_, n) => blocks[+n] ?? "");
  }

  // internal/web/ts/grimm/tools.ts
  function splitShell(s) {
    const out = [];
    let cur = "";
    let q = "";
    for (let i = 0;i < s.length; i++) {
      const c = s[i];
      if (q) {
        if (c === q)
          q = "";
        else
          cur += c;
        continue;
      }
      if (c === "'" || c === '"') {
        q = c;
        continue;
      }
      if (/\s/.test(c)) {
        if (cur) {
          out.push(cur);
          cur = "";
        }
        continue;
      }
      cur += c;
    }
    if (cur)
      out.push(cur);
    return out;
  }
  function grimmCalls(command) {
    const calls = [];
    for (const part of String(command || "").split(/\s*(?:&&|\|\||;|\n|\|)\s*/)) {
      const toks = splitShell(part.trim());
      for (let i = 0;i < toks.length; i++) {
        const tok = toks[i];
        if (/(^|\/)(intelligence|grimm)$/.test(tok)) {
          let j = i + 1;
          if (tok.endsWith("intelligence") && toks[j] === "grimm")
            j++;
          if (toks[j] === "ctl" || toks[j] === "bus") {
            const rest = toks.slice(j).filter((t, k, a) => t !== "--state-dir" && a[k - 1] !== "--state-dir");
            calls.push(rest);
            break;
          }
        }
      }
    }
    return calls;
  }
  function flag(toks, name) {
    for (let i = 0;i < toks.length; i++) {
      const tok = toks[i];
      if (tok === name && i + 1 < toks.length)
        return toks[i + 1] ?? "";
      if (tok.startsWith(name + "="))
        return tok.slice(name.length + 1);
    }
    return "";
  }
  function positionals(toks) {
    const out = [];
    const skip = new Set(["--lines", "--timeout", "--from", "--file", "--role", "--name", "--provider", "--to", "--kind", "--limit"]);
    for (let i = 0;i < toks.length; i++) {
      const tok = toks[i];
      if (skip.has(tok)) {
        i++;
        continue;
      }
      if (tok.startsWith("--") || tok === "-" || tok.startsWith("<<"))
        continue;
      out.push(tok);
    }
    return out;
  }
  function toolInfo(item) {
    const d = item && item.detail || {};
    const input = d.input || {};
    const command = d.command || input.command || "";
    const output = typeof d.output === "string" ? d.output : d.output != null ? JSON.stringify(d.output, null, 2) : typeof d.content === "string" ? d.content : "";
    const name = item && item.name || d.type || "tool";
    const shell = d.type === "shell" || !!command;
    return { name, command, output, input, detail: d, shell, status: item && item.status || "running", error: item?.error };
  }
  function describeTool(item) {
    const t = toolInfo(item);
    let icon = "tool";
    const workers = [];
    let label = "";
    if (t.shell) {
      const calls = grimmCalls(t.command);
      if (calls.length) {
        const hired = [...String(t.output || "").matchAll(/^hired ([\w-]+) \(([^)]+)\) on ([\w.-]+\/[\w.-]+)/gm)].map((m) => ({ name: m[1] ?? "", role: m[2] ?? "", spec: m[3] ?? "" }));
        let labels = [];
        for (const call of calls) {
          const verb = call[1] || "";
          const args = call.slice(2);
          if (call[0] === "bus") {
            labels.push(verb === "read" ? "Read the message board" : `Posted to ${flag(args, "--to") || "the board"} on the bus`);
            icon = "bus";
            continue;
          }
          const pos = positionals(args);
          const firstPos = pos[0] || "";
          const subCmd = args[0] || "";
          switch (verb) {
            case "hire":
              labels.push(`Hiring ${flag(args, "--name") || "a " + (flag(args, "--role") || "worker")}`);
              icon = "hire";
              break;
            case "say":
              labels.push(`Messaged ${firstPos || "a worker"}`);
              if (firstPos)
                workers.push(firstPos);
              icon = "say";
              break;
            case "peek":
              labels.push(`Checked on ${firstPos || "a worker"}`);
              if (firstPos)
                workers.push(firstPos);
              icon = "peek";
              break;
            case "result":
              labels.push(`Read ${firstPos || "a worker"}'s report`);
              if (firstPos)
                workers.push(firstPos);
              icon = "peek";
              break;
            case "stop":
              labels.push(`Stopped ${firstPos || "a worker"}`);
              if (firstPos)
                workers.push(firstPos);
              icon = "stop";
              break;
            case "wait":
              labels.push(`Waiting for ${pos.join(", ") || "all running workers"}`);
              workers.push(...pos);
              icon = "wait";
              break;
            case "archive":
              labels.push(firstPos === "all" ? "Archived everyone" : `Archived ${firstPos || "a worker"}`);
              icon = "archive";
              break;
            case "roster":
              labels.push("Checked the roster");
              icon = "roster";
              break;
            case "quota":
              labels.push("Checked plan headroom");
              icon = "quota";
              break;
            case "directive": {
              const dirMap = { add: "Added a standing directive", remove: "Removed a directive" };
              labels.push(dirMap[subCmd] || "Read the directives");
              icon = "directive";
              break;
            }
            case "workflow": {
              const wfMap = {
                request: `Requested workflow ${flag(args, "--workflow") || ""}`.trim(),
                status: "Checked workflow status"
              };
              labels.push(wfMap[subCmd] || "Listed workflow runs");
              icon = "tool";
              break;
            }
            default:
              labels.push("grimm " + call.join(" ").slice(0, 80));
          }
        }
        if (hired.length) {
          labels = ["Hired " + hired.map((h) => `${h.name} (${h.role}) on ${h.spec}`).join(", ")].concat(labels.filter((l) => !l.startsWith("Hiring")));
        }
        label = [...new Set(labels)].join("; ");
      } else {
        label = t.input && t.input.description || t.detail && t.detail.description || `Ran ${(String(t.command).split(`
`)[0] ?? "").slice(0, 90) || "a command"}`;
        icon = "shell";
      }
    } else if (t.detail.type === "read" || /^read$/i.test(t.name)) {
      label = "Read " + (t.detail.filePath || t.input.file_path || "");
      icon = "read";
    } else if (t.detail.type === "edit" || t.detail.type === "write" || /^(edit|write)$/i.test(t.name)) {
      label = "Edited " + (t.detail.filePath || t.input.file_path || "");
      icon = "edit";
    } else if (t.detail.type === "search" || /^(grep|glob)$/i.test(t.name)) {
      label = "Searched for " + JSON.stringify(String(t.detail.query || t.input.pattern || "").slice(0, 60));
      icon = "search";
    } else if (t.detail.type === "unknown" && t.status === "running") {
      label = /^bash$/i.test(t.name) ? "Running a command…" : `Running ${t.name}…`;
      icon = /^bash$/i.test(t.name) ? "shell" : "tool";
    } else {
      label = t.name;
    }
    return { label, icon, workers: workers.filter(Boolean), info: t };
  }
  function statusHTML(st) {
    if (st === "running")
      return '<span class="g-st running" aria-label="running"></span>';
    if (st === "failed" || st === "error")
      return '<span class="g-st error" aria-label="failed">✕</span>';
    if (st === "unknown")
      return '<span class="g-st unknown" aria-label="unknown">·</span>';
    return '<span class="g-st done" aria-label="done">✓</span>';
  }

  // internal/web/ts/grimm/state.ts
  var toastTimer;
  function toast(msg, bad) {
    let t = $("#g-toast");
    if (!t) {
      t = el("div", "g-toast");
      t.id = "g-toast";
      t.setAttribute("role", "status");
      document.body.append(t);
    }
    t.textContent = msg;
    t.className = "g-toast " + (bad ? "bad" : "ok");
    t.hidden = false;
    clearTimeout(toastTimer);
    toastTimer = setTimeout(() => {
      if (t)
        t.hidden = true;
    }, 4200);
  }
  var root = $("#grimm");
  var S = {
    id: root ? root.dataset.session || "" : "",
    session: {},
    workers: [],
    directives: [],
    quota: [],
    items: new Map,
    nodes: new Map,
    order: [],
    bus: [],
    workedOpen: new Map,
    workedNodes: new Map,
    focus: null,
    focusTab: "updates",
    focusES: null,
    focusReconnectTimer: null,
    focusReconnectDelay: 1000,
    focusEntries: new Map,
    focusWorker: null,
    focusTaskOpen: new Map,
    focusBusOpen: new Set,
    focusLogOpen: new Set,
    es: null,
    lastEventId: "",
    hiddenAt: 0,
    reconnectTimer: null,
    reconnectDelay: 1000,
    optimistic: new Map,
    optimisticWorking: false,
    mdTimers: new Map,
    mdParsedText: new Map,
    mdLastAt: new Map,
    pinned: true,
    ready: false,
    gotThread: false,
    gotState: false,
    unseen: 0,
    older: false,
    beforeCursor: "",
    detached: false,
    jumpingToHash: false,
    runs: []
  };
  function workerByName(name) {
    return S.workers.find((w) => w.name === name);
  }
  function knownNames() {
    return S.workers.map((w) => w.name).filter((n) => n.length > 2);
  }
  function chipHTML(name) {
    const w = workerByName(name);
    return `<span class="g-wchip ${w ? provClass(w.provider) : "p-other"}" data-worker="${esc(name)}"><i></i>${esc(name)}</span>`;
  }
  function md(src, names, worktreeOverride) {
    const baseDir = worktreeOverride !== undefined ? worktreeOverride : S && S.session && (S.session.worktree || S.session.repo) || "";
    return renderMarkdown(src, names, baseDir, chipHTML);
  }
  function managerWorking() {
    return !isArchived() && (S.optimisticWorking || ["working", "starting"].includes(S.session.manager_state || ""));
  }
  function isArchived() {
    return (S.session.status || root?.dataset.status) === "archived";
  }
  var PHONE_MQ = "(max-width: 780px)";
  function isPhone() {
    return typeof matchMedia === "function" && matchMedia(PHONE_MQ).matches;
  }

  // internal/web/ts/grimm/tree.ts
  function countTree(ws) {
    const c = { working: 0, idle: 0, failed: 0, archived: 0, attention: 0 };
    for (const w of ws) {
      if (w.status === "running" || w.status === "starting")
        c.working++;
      else if (w.status === "idle")
        c.idle++;
      else if (w.status === "archived")
        c.archived++;
      else
        c.failed++;
      if (w.requires_attention && w.status !== "archived")
        c.attention++;
    }
    return c;
  }
  function allDescendants(name, all) {
    const out = [];
    const seen = new Set([name]);
    const walk = (n) => {
      for (const w of all) {
        if (w.parent === n && !seen.has(w.name)) {
          seen.add(w.name);
          out.push(w);
          walk(w.name);
        }
      }
    };
    walk(name);
    return out;
  }
  function treeLine(w, all) {
    const parts = [];
    if (w.status === "archived" && w.parent)
      parts.push(`under ${w.parent}`);
    const left = w.hire_budget ?? 0;
    const granted = Math.max(w.hire_budget_granted ?? 0, left);
    if (granted > 0)
      parts.push(`budget ${granted - left}/${granted} used, ${left} left`);
    const below = allDescendants(w.name, all);
    if (below.length) {
      const c = countTree(below);
      const live = [c.working ? `${c.working} working` : "", c.idle ? `${c.idle} idle` : "", c.failed ? `${c.failed} failed` : ""].filter(Boolean);
      let text = `sub-workers: ${c.working + c.idle + c.failed} live${live.length ? ` (${live.join(", ")})` : ""}`;
      if (c.archived)
        text += `, ${c.archived} archived`;
      parts.push(text);
    }
    return parts.join(" · ");
  }

  // internal/web/ts/grimm/fleet.ts
  var FLEET_GROUPS = [
    { id: "needs", label: "Needs you" },
    { id: "failed", label: "Failed or stalled" },
    { id: "landing", label: "Landing" },
    { id: "running", label: "Running" },
    { id: "queued", label: "Queued" },
    { id: "idle", label: "Idle" },
    { id: "done", label: "Done today" }
  ];
  function fleetFirstLine(s, max = 140) {
    const t = String(s || "").trim();
    if (!t)
      return "";
    const line = t.split(`
`).map((x) => x.trim()).find(Boolean) || "";
    return line.length > max ? line.slice(0, max) + "…" : line;
  }
  function fleetSameDay(iso, now) {
    if (!iso)
      return false;
    const d = new Date(iso);
    if (Number.isNaN(d.getTime()))
      return false;
    return d.getFullYear() === now.getFullYear() && d.getMonth() === now.getMonth() && d.getDate() === now.getDate();
  }
  function fleetRunKey(r) {
    return "r:" + (r.run_id || r.proposal_id || r.item_key || "");
  }
  function fleetWorkerKey(name) {
    return "w:" + name;
  }
  var FLEET_MANAGER_KEY = "grimm";
  function workerActivity(w) {
    const a = w.activity;
    if (!a || typeof a !== "object")
      return "";
    if (a.type === "tool_call")
      return describeTool(a).label;
    if (a.type === "reasoning")
      return "Thinking…";
    if (a.type === "assistant_message")
      return String(a.text || "").replace(/\s+/g, " ").slice(0, 200);
    return "";
  }
  function fleetAskLabel(r) {
    const ak = r.ask_kind || (r.require_human_signoff || r.step_kind === "signoff" ? "signoff" : "");
    if (ak === "signoff")
      return "Your sign-off";
    if (ak === "secret")
      return "A secret from you";
    return "Your answer";
  }
  function fleetIsLanding(r) {
    return r.step_id === "land" || /\bland(ing)?\b/i.test(r.step_title || "");
  }
  function fleetRunRow(r, now) {
    if (r.link_status === "released")
      return null;
    const key = fleetRunKey(r);
    if (key === "r:")
      return null;
    const title = (r.run_title || r.summary || fleetFirstLine(r.input) || r.workflow_name || "Workflow").trim();
    const count = r.step_count ?? 0;
    const step = r.run_step ?? -1;
    const stage = r.run_id && count > 0 && step >= 0 ? `${Math.min(step + 1, count)} of ${count}${r.step_title || r.step_id ? " · " + (r.step_title || r.step_id) : ""}` : "";
    const row = {
      key,
      kind: "run",
      group: "running",
      title,
      sub: r.workflow_name || "Workflow",
      stage,
      host: r.host || "",
      since: r.run_created_at || r.created_at || "",
      sinceLabel: "",
      status: "",
      statusCls: "",
      waitsOn: "",
      href: r.run_id ? `/workflow-runs/${r.run_id}` : r.proposal_id ? `/workflow-proposals/${r.proposal_id}` : "",
      worker: "",
      events: []
    };
    const set = (group, status, cls, waitsOn) => {
      row.group = group;
      row.status = status;
      row.statusCls = cls;
      row.waitsOn = waitsOn;
      return row;
    };
    if (r.mode === "steer" && r.link_status === "pending")
      return set("needs", "Steer request", "waiting", "Your approval to steer it");
    if (r.run_id) {
      switch (r.run_status) {
        case "waiting":
        case "parked_signoff":
          return set("needs", "Waiting on you", "waiting", fleetFirstLine(r.waiting_on || r.run_note) || fleetAskLabel(r));
        case "failed":
          row.since = r.run_finished_at || row.since;
          row.sinceLabel = "ended";
          return set("failed", "Failed", "error", fleetFirstLine(r.run_error) || "Look at the run");
        case "stalled":
          return set("failed", "Stalled", "warn", fleetFirstLine(r.run_error || r.waiting_on) || "No progress");
        case "dependency_blocked":
          return set("failed", "Blocked on dep", "error", fleetDeps(r) || "A dependency failed");
        case "queued":
          return set("queued", "Queued", "queued", fleetFirstLine(r.queue_reason) || "A free slot on the host");
        case "waiting_dependency":
          return set("queued", "Waiting on dep", "queued", fleetDeps(r) || "Another run");
        case "succeeded":
        case "canceled":
          if (!fleetSameDay(r.run_finished_at || r.run_updated_at, now))
            return null;
          row.since = r.run_finished_at || r.run_updated_at || row.since;
          row.sinceLabel = "ended";
          return set("done", r.run_status === "succeeded" ? "Succeeded" : "Canceled", r.run_status === "succeeded" ? "done" : "muted", fleetFirstLine(r.done_summary) || "");
        default: {
          const waits = r.sent_back ? `Sent back: ${fleetFirstLine(r.last_back_reason) || "an earlier step"}` : fleetFirstLine(r.waiting_on);
          if (fleetIsLanding(r))
            return set("landing", "Landing", "running", waits);
          const label = r.run_status === "starting" ? "Starting" : r.run_status === "finding_project" ? "Finding project" : r.sent_back ? "Sent back" : "Running";
          return set("running", label, r.sent_back ? "warn" : "running", waits);
        }
      }
    }
    switch (r.proposal_status) {
      case "pending":
        return set("needs", "Proposal", "pending", "Your approval to start");
      case "applied":
        return set("queued", "Approved", "queued", "The run to start");
      case "stale":
        return set("failed", "Stale", "warn", "The workflow changed since the proposal");
      default:
        if (!fleetSameDay(r.decided_at || r.created_at, now))
          return null;
        row.since = r.decided_at || row.since;
        row.sinceLabel = "ended";
        return set("done", r.proposal_status === "rejected" ? "Denied" : r.proposal_status === "withdrawn" ? "Withdrawn" : "Expired", "muted", fleetFirstLine(r.reject_reason || r.withdraw_reason));
    }
  }
  function fleetDeps(r) {
    const deps = Array.isArray(r.dependencies) ? r.dependencies : [];
    return deps.map((d) => d.title || String(d.id || "").slice(0, 8)).filter(Boolean).join(", ");
  }
  function fleetTreeStage(w, all) {
    const tree = treeLine(w, all);
    if (w.status === "archived" || !w.parent)
      return tree;
    return tree ? `under ${w.parent} · ${tree}` : `under ${w.parent}`;
  }
  function fleetWorkerRow(w, now, all = []) {
    const model = shortModelName(w.model, "");
    const row = {
      key: fleetWorkerKey(w.name),
      kind: "worker",
      group: "running",
      title: w.name,
      sub: `${w.role || "worker"} · ${PROVIDER[w.provider] || w.provider}${model ? " " + model : ""}`,
      stage: fleetTreeStage(w, all),
      host: w.host || "",
      since: w.turn_at || w.created_at || "",
      sinceLabel: "",
      status: w.status,
      statusCls: "running",
      waitsOn: "",
      href: "",
      worker: w.name,
      events: []
    };
    if (w.status === "archived") {
      if (!fleetSameDay(w.archived_at, now))
        return null;
      row.group = "done";
      row.status = "Archived";
      row.statusCls = "muted";
      row.since = w.archived_at || row.since;
      row.sinceLabel = "ended";
      row.waitsOn = fleetFirstLine(w.archive_reason);
      return row;
    }
    if (w.requires_attention) {
      row.group = "needs";
      row.status = "Needs you";
      row.statusCls = "waiting";
      row.waitsOn = fleetFirstLine(w.attention_reason) || "A permission or answer";
      return row;
    }
    switch (w.status) {
      case "failed":
        row.group = "failed";
        row.status = "Failed";
        row.statusCls = "error";
        row.waitsOn = fleetFirstLine(w.last_response) || "A new task or archiving";
        break;
      case "starting":
        row.group = "running";
        row.status = "Starting";
        row.statusCls = "running";
        row.since = w.created_at || row.since;
        row.waitsOn = "Its agent to start";
        break;
      case "running":
        row.group = "running";
        row.status = "Running";
        row.statusCls = "running";
        row.waitsOn = workerActivity(w);
        break;
      default:
        row.group = "idle";
        row.status = "Idle";
        row.statusCls = "muted";
        row.since = w.finished_at || w.turn_at || w.created_at || "";
        row.waitsOn = `A message from ${w.parent || "Grimm"}`;
    }
    return row;
  }
  function fleetManagerRow(s, now) {
    if (!s.id)
      return null;
    const model = shortModelName(s.manager_model || "claude-opus-5-5", s.manager_thinking);
    const row = {
      key: FLEET_MANAGER_KEY,
      kind: "manager",
      group: "idle",
      title: "Grimm",
      sub: `manager · ${model}`,
      stage: "",
      host: s.host || "",
      since: s.manager_turn_at || "",
      sinceLabel: "",
      status: "Idle",
      statusCls: "muted",
      waitsOn: "Your next message",
      href: "",
      worker: "",
      events: []
    };
    const st = s.manager_state || "offline";
    if (s.status === "archived") {
      row.group = fleetSameDay(s.manager_turn_at, now) ? "done" : "idle";
      row.status = "Ended";
      row.waitsOn = "";
    } else if (s.workspace_error || st === "offline" && s.manager_error) {
      row.group = "failed";
      row.status = "Error";
      row.statusCls = "error";
      row.waitsOn = fleetFirstLine(s.workspace_error || s.manager_error);
    } else if (st === "working" || st === "starting") {
      row.group = "running";
      row.status = st === "starting" ? "Starting" : "Working";
      row.statusCls = "running";
      row.waitsOn = s.pending_updates ? `${s.pending_updates} update${s.pending_updates === 1 ? "" : "s"} queued` : "";
    }
    if (s.host_online === false)
      row.waitsOn = `${s.host || "Its host"} to come back online`;
    return row;
  }
  function fleetSinceMs(row) {
    const ms = row.since ? Date.parse(row.since) : 0;
    return Number.isFinite(ms) ? ms : 0;
  }
  var KIND_ORDER = { manager: 0, run: 1, worker: 2 };
  var GROUP_ORDER = new Map(FLEET_GROUPS.map((g, i) => [g.id, i]));
  function buildFleet(input) {
    const now = input.now || new Date;
    const rows = [];
    const mgr = fleetManagerRow(input.session, now);
    if (mgr)
      rows.push(mgr);
    for (const r of input.runs) {
      const row = fleetRunRow(r, now);
      if (row)
        rows.push(row);
    }
    const live = new Map;
    for (const w of input.workers) {
      const row = fleetWorkerRow(w, now, input.workers);
      if (!row)
        continue;
      rows.push(row);
      if (w.status !== "archived")
        live.set(w.name, { w, row });
    }
    if (input.events)
      for (const row of rows)
        row.events = input.events.get(row.key);
    const kids = new Map;
    const nested = new Set;
    for (const { w, row } of live.values()) {
      if (!w.parent || w.parent === w.name || !live.has(w.parent))
        continue;
      nested.add(row);
      const arr = kids.get(w.parent) || [];
      arr.push(row);
      kids.set(w.parent, arr);
    }
    const created = (r) => {
      const t = Date.parse(live.get(r.worker)?.w.created_at || "");
      return Number.isNaN(t) ? 0 : t;
    };
    for (const arr of kids.values())
      arr.sort((a, b) => created(a) - created(b) || (a.key < b.key ? -1 : a.key > b.key ? 1 : 0));
    const below = (row, depth, seen) => {
      const out = [];
      for (const k of kids.get(row.worker) || []) {
        if (seen.has(k.worker) || depth > 16)
          continue;
        seen.add(k.worker);
        k.depth = depth;
        out.push(k, ...below(k, depth + 1, seen));
      }
      return out;
    };
    const trees = new Map;
    for (const row of rows) {
      if (nested.has(row) || row.kind !== "worker" || !kids.has(row.worker))
        continue;
      const sub = below(row, 1, new Set([row.worker]));
      let group = row.group;
      for (const k of sub)
        if ((GROUP_ORDER.get(k.group) ?? 99) < (GROUP_ORDER.get(group) ?? 99))
          group = k.group;
      row.group = group;
      for (const k of sub)
        k.group = group;
      trees.set(row, sub);
    }
    return FLEET_GROUPS.map((g) => ({
      ...g,
      rows: rows.filter((r) => r.group === g.id && !nested.has(r)).sort((a, b) => KIND_ORDER[a.kind] - KIND_ORDER[b.kind] || fleetSinceMs(b) - fleetSinceMs(a) || (a.key < b.key ? -1 : a.key > b.key ? 1 : 0)).flatMap((r) => [r, ...trees.get(r) || []])
    })).filter((g) => g.rows.length > 0);
  }
  function fleetRowSig(row) {
    return JSON.stringify([
      row.group,
      row.depth ?? 0,
      row.title,
      row.sub,
      row.stage,
      row.host,
      row.since,
      row.sinceLabel,
      row.status,
      row.statusCls,
      row.waitsOn,
      row.href,
      row.worker,
      row.events.length,
      row.events.map((e) => e.id + "\x00" + e.text + "\x00" + e.level)
    ]);
  }
  var MAX_EVENTS_PER_ROW = 50;

  class FleetTimeline {
    byKey = new Map;
    itemKeys = new Map;
    itemSig = new Map;
    get(key) {
      return this.byKey.get(key) || [];
    }
    filedAs(itemId) {
      return this.itemSig.get(itemId);
    }
    drop(itemId) {
      const touched = new Set;
      for (const key of this.itemKeys.get(itemId) || []) {
        const list = this.byKey.get(key);
        if (!list)
          continue;
        this.byKey.set(key, list.filter((e) => !e.id.startsWith(itemId + ":")));
        touched.add(key);
      }
      this.itemKeys.delete(itemId);
      return touched;
    }
    add(itemId, key, ev) {
      let list = this.byKey.get(key);
      if (!list) {
        list = [];
        this.byKey.set(key, list);
      }
      list.push(ev);
      list.sort((a, b) => a.at < b.at ? -1 : a.at > b.at ? 1 : a.id < b.id ? -1 : 1);
      if (list.length > MAX_EVENTS_PER_ROW)
        list.splice(0, list.length - MAX_EVENTS_PER_ROW);
      let keys = this.itemKeys.get(itemId);
      if (!keys) {
        keys = new Set;
        this.itemKeys.set(itemId, keys);
      }
      keys.add(key);
    }
    fileUpdate(item, subjects) {
      const touched = this.drop(item.item_id);
      const at = item.at || "";
      if (subjects.length) {
        subjects.forEach((s, i) => {
          const key = s.worker ? fleetWorkerKey(s.worker) : s.run_id ? "r:" + s.run_id : FLEET_MANAGER_KEY;
          this.add(item.item_id, key, { id: `${item.item_id}:${s.wakeup_id ?? i}`, at: s.at || at, text: fleetFirstLine(s.summary, 240), level: "" });
          touched.add(key);
        });
      } else {
        const sums = (item.data?.summaries || []).filter(Boolean);
        const lines = sums.length ? sums : [fleetFirstLine(item.body, 240) || "Update"];
        lines.forEach((text, i) => {
          this.add(item.item_id, FLEET_MANAGER_KEY, { id: `${item.item_id}:${i}`, at, text: fleetFirstLine(text, 240), level: "" });
        });
        touched.add(FLEET_MANAGER_KEY);
      }
      this.itemSig.set(item.item_id, item.body || "");
      return touched;
    }
    fileNotice(item) {
      const touched = this.drop(item.item_id);
      const d = item.data || {};
      const worker = typeof d.worker === "string" ? d.worker : "";
      const key = typeof d.runId === "string" && d.runId ? "r:" + d.runId : worker ? fleetWorkerKey(worker) : FLEET_MANAGER_KEY;
      this.add(item.item_id, key, { id: `${item.item_id}:0`, at: item.at || "", text: fleetFirstLine(item.body, 240) || "Notice", level: d.level === "error" ? "error" : "" });
      touched.add(key);
      this.itemSig.set(item.item_id, item.body || "");
      return touched;
    }
  }
  function fleetQuota(cands, limit = 3) {
    const elig = cands.filter((c) => c.eligible);
    const top = elig.slice(0, limit).map((c, i) => ({
      label: `${PROVIDER[c.provider] || c.provider} · ${shortModelName(c.model, "").replace(/-(medium|high|low|max|minimal)$/i, "")}`,
      pct: c.remaining_pct == null ? null : +c.remaining_pct,
      next: i === 0,
      provider: c.provider
    }));
    return { top, more: Math.max(0, cands.length - top.length) };
  }

  // internal/web/ts/grimm/keyed.ts
  class KeyedPool {
    opts;
    entries = new Map;
    used = new Set;
    stats = { created: 0, updated: 0, moved: 0, removed: 0 };
    constructor(opts) {
      this.opts = opts;
    }
    get size() {
      return this.entries.size;
    }
    node(key) {
      return this.entries.get(key)?.node;
    }
    begin() {
      this.used = new Set;
      this.stats = { created: 0, updated: 0, moved: 0, removed: 0 };
    }
    place(container, items) {
      const st = { created: 0, updated: 0, moved: 0, removed: 0 };
      const want = new Set;
      const canInsert = typeof container.insertBefore === "function";
      let prev = null;
      for (const item of items) {
        const k = this.opts.key(item);
        this.used.add(k);
        let entry = this.entries.get(k);
        if (!entry) {
          entry = { node: this.opts.create(item), sig: null };
          entry.node.dataset.key = k;
          this.entries.set(k, entry);
          st.created++;
        }
        const sig = this.opts.sig(item);
        if (entry.sig !== sig) {
          this.opts.update(entry.node, item);
          if (entry.sig !== null)
            st.updated++;
          entry.sig = sig;
        }
        const node = entry.node;
        want.add(node);
        const expected = prev ? keyedNext(prev) : keyedFirst(container);
        if (expected !== node) {
          const wasPlaced = !!node.parentNode;
          if (canInsert)
            container.insertBefore(node, expected);
          else if (node.parentNode !== container)
            container.append(node);
          if (wasPlaced)
            st.moved++;
        }
        prev = node;
      }
      for (const child of Array.from(container.children || [])) {
        if (want.has(child))
          continue;
        child.remove();
        if (child.dataset?.key)
          st.removed++;
      }
      this.stats.created += st.created;
      this.stats.updated += st.updated;
      this.stats.moved += st.moved;
      this.stats.removed += st.removed;
      return st;
    }
    end() {
      for (const [k, entry] of this.entries) {
        if (this.used.has(k))
          continue;
        if (entry.node.parentNode) {
          entry.node.remove();
          this.stats.removed++;
        }
        this.entries.delete(k);
      }
    }
  }
  function keyedFirst(container) {
    return container.firstElementChild !== undefined ? container.firstElementChild : container.firstChild;
  }
  function keyedNext(node) {
    return node.nextElementSibling !== undefined ? node.nextElementSibling : node.nextSibling;
  }

  // internal/web/ts/grimm/fleetview.ts
  function fleetRowHTML(row, open) {
    const last = row.events[row.events.length - 1];
    const events = row.events.slice().reverse();
    const meta = [
      `<span class="g-fl-sub">${esc(row.sub)}</span>`,
      row.stage ? `<span class="g-fl-stage" title="Stage ${esc(row.stage)}">${row.kind === "run" ? "Stage " : ""}${esc(row.stage)}</span>` : "",
      row.host ? `<code class="g-fl-host">${esc(row.host)}</code>` : "",
      row.since ? `<span class="g-fl-elapsed">${row.sinceLabel ? esc(row.sinceLabel) + " " : ""}<span class="g-since" data-since="${esc(row.since)}">${esc(since(row.since))}</span>${row.sinceLabel ? " ago" : ""}</span>` : ""
    ].join("");
    return `<div class="g-fl-top"><span class="g-fl-title">${esc(row.title)}</span><span class="g-fl-badge g-fl-b-${esc(row.statusCls || "muted")}"><i></i>${esc(row.status)}</span></div>` + `<div class="g-fl-meta">${meta}</div>` + (row.waitsOn ? `<div class="g-fl-wait"><span class="g-fl-wait-k">Waits on</span> ${esc(row.waitsOn)}</div>` : "") + (events.length ? `<details class="g-fl-tl"${open ? " open" : ""}><summary><span class="g-fl-tl-n">Updates (${events.length})</span><span class="g-fl-tl-last">${esc(last?.text || "")}</span></summary>` + `<ol class="g-fl-tl-list">${events.map((e) => `<li class="${e.level ? "is-" + esc(e.level) : ""}"><time>${esc(fleetClock(e.at))}</time> ${esc(e.text)}</li>`).join("")}</ol></details>` : "") + (row.worker || row.href ? `<div class="g-fl-acts">${row.worker ? `<button type="button" class="btn sm ghost g-fl-open" data-worker="${esc(row.worker)}">Updates &amp; log</button>` : ""}` + `${row.href ? `<a class="btn sm ghost g-fl-link" href="${esc(row.href)}">${row.href.startsWith("/workflow-proposals/") ? "Proposal" : "Run"} ↗</a>` : ""}</div>` : "");
  }
  function fleetClock(iso) {
    if (!iso)
      return "";
    const d = new Date(iso);
    return Number.isNaN(d.getTime()) ? "" : d.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" });
  }
  function fleetQuotaHTML(q) {
    if (!q.top.length)
      return `<span class="g-fl-q muted">No eligible plans</span>`;
    return q.top.map((p) => `<span class="g-fl-q p-${esc(p.provider)}${p.next ? " next" : ""}"><span class="g-fl-qn">${esc(p.label)}</span>` + `<span class="g-fl-qbar"><i style="width:${Math.max(0, Math.min(100, p.pct ?? 0))}%"></i></span><b>${p.pct == null ? "n/a" : p.pct.toFixed(0) + "%"}</b></span>`).join("") + (q.more ? `<button type="button" class="g-fl-qmore" id="g-fleet-quota-more">+${q.more}</button>` : "");
  }

  class FleetView {
    els;
    open = new Set;
    rows;
    groups;
    renders = 0;
    quotaHTML = "";
    constructor(els) {
      this.els = els;
      this.rows = new KeyedPool({
        key: (r) => r.key,
        sig: (r) => fleetRowSig(r) + (this.open.has(r.key) ? "|open" : ""),
        create: (r) => {
          const node = document.createElement("article");
          node.addEventListener("toggle", (e) => {
            const det = e.target;
            if (!det || !det.classList || !det.classList.contains("g-fl-tl"))
              return;
            const key = node.dataset.key || r.key;
            if (det.open)
              this.open.add(key);
            else
              this.open.delete(key);
          }, true);
          return node;
        },
        update: (node, r) => {
          node.className = `g-fl-row g-fl-k-${r.kind} g-fl-st-${r.statusCls || "muted"}`;
          node.dataset.group = r.group;
          if (r.depth)
            node.dataset.depth = String(Math.min(r.depth, 3));
          else
            delete node.dataset.depth;
          node.innerHTML = fleetRowHTML(r, this.open.has(r.key));
        }
      });
      this.groups = new KeyedPool({
        key: (g) => "g:" + g.id,
        sig: (g) => `${g.label}|${g.rows.length}`,
        create: (g) => {
          const node = document.createElement("section");
          node.className = `g-fl-group g-fl-g-${g.id}`;
          node.innerHTML = `<h3 class="g-fl-ghead"><span class="g-fl-glabel"></span><span class="g-fl-gcount"></span></h3><div class="g-fl-rows"></div>`;
          return node;
        },
        update: (node, g) => {
          const label = node.querySelector(".g-fl-glabel");
          const count = node.querySelector(".g-fl-gcount");
          if (label)
            label.textContent = g.label;
          if (count)
            count.textContent = String(g.rows.length);
        }
      });
    }
    render(input) {
      this.renders++;
      const groups = buildFleet({ session: input.session, workers: input.workers, runs: input.runs, events: input.events, now: input.now });
      this.groups.begin();
      this.rows.begin();
      this.groups.place(this.els.list, groups);
      for (const g of groups) {
        const node = this.groups.node("g:" + g.id);
        const box = node ? node.querySelector(".g-fl-rows") : null;
        if (box)
          this.rows.place(box, g.rows);
      }
      this.rows.end();
      this.groups.end();
      for (const key of [...this.open])
        if (!this.rows.node(key))
          this.open.delete(key);
      if (this.els.empty)
        this.els.empty.hidden = groups.some((g) => g.rows.some((r) => r.kind !== "manager"));
      if (this.els.count) {
        const active = groups.filter((g) => g.id !== "done" && g.id !== "idle").reduce((n, g) => n + g.rows.filter((r) => r.kind !== "manager").length, 0);
        const needs = groups.find((g) => g.id === "needs")?.rows.length || 0;
        const failed = groups.find((g) => g.id === "failed")?.rows.length || 0;
        const text = active ? String(active) : "";
        if (this.els.count.textContent !== text)
          this.els.count.textContent = text;
        this.els.count.hidden = !active;
        this.els.count.classList.toggle("is-waiting", needs > 0 || failed > 0);
      }
      if (this.els.quota) {
        const html = fleetQuotaHTML(fleetQuota(input.quota));
        if (html !== this.quotaHTML) {
          this.els.quota.innerHTML = html;
          this.quotaHTML = html;
        }
      }
      return groups;
    }
    tick() {
      for (const span of this.els.list.querySelectorAll(".g-since[data-since]")) {
        const t = since(span.dataset.since);
        if (span.textContent !== t)
          span.textContent = t;
      }
    }
  }

  // internal/web/ts/grimm/fleetpanel.ts
  var fleetTimeline = new FleetTimeline;
  var fleetView = null;
  var fleetPending = new Map;
  var fleetFlushQueued = false;
  function renderFleet() {
    if (!fleetView)
      return;
    fleetView.render({
      session: S.session,
      workers: S.workers,
      runs: S.runs,
      quota: S.quota,
      events: fleetTimeline
    });
  }
  function fleetSetRuns(items) {
    S.runs = items;
    renderFleet();
  }
  function fleetTick() {
    if (fleetView)
      fleetView.tick();
  }
  async function fleetResolve() {
    fleetFlushQueued = false;
    const batch = [...fleetPending.values()];
    fleetPending.clear();
    const ids = batch.map((it) => it.item_id).filter((id) => /^m[0-9]+$/.test(id));
    const bySubject = new Map;
    let ok = true;
    if (ids.length && S.id) {
      try {
        const rows = await sql(`SELECT to_jsonb(u) FROM grimm_update_subjects u WHERE u.session_id = ${sqlText(S.id)} AND u.item_id IN (${ids.map(sqlText).join(",")}) ORDER BY u.wakeup_id`);
        for (const r of rows) {
          const sub = r[0];
          if (!sub || !sub.item_id)
            continue;
          let list = bySubject.get(sub.item_id);
          if (!list) {
            list = [];
            bySubject.set(sub.item_id, list);
          }
          list.push(sub);
        }
      } catch (_) {
        ok = false;
      }
    }
    for (const it of batch) {
      const cur = S.items.get(it.item_id) || it;
      fleetTimeline.fileUpdate(cur, ok ? bySubject.get(it.item_id) || [] : []);
    }
    renderFleet();
  }
  function fleetThreadItems(items) {
    let changed = false;
    for (const it of items) {
      if (it.kind !== "update" && it.kind !== "notice")
        continue;
      if (fleetTimeline.filedAs(it.item_id) === (it.body || ""))
        continue;
      if (it.kind === "notice") {
        fleetTimeline.fileNotice(it);
        changed = true;
      } else {
        fleetPending.set(it.item_id, it);
      }
    }
    if (fleetPending.size && !fleetFlushQueued) {
      fleetFlushQueued = true;
      queueMicrotask(() => {
        fleetResolve();
      });
    }
    if (changed)
      renderFleet();
  }
  function bindFleet(onQuotaMore) {
    const list = $("#g-fleet-list");
    if (!list)
      return;
    fleetView = new FleetView({
      list,
      quota: $("#g-fleet-quota"),
      count: $("#g-fleet-count"),
      empty: $("#g-fleet-empty")
    });
    $("#g-fleet-quota")?.addEventListener("click", (e) => {
      const target = e.target;
      if (target && typeof target.closest === "function" && target.closest(".g-fl-q, .g-fl-qmore"))
        onQuotaMore();
    });
    renderFleet();
  }

  // internal/web/ts/grimm/thread.ts
  var ATTACH = /\[attachment:([0-9a-f-]{36})\]/g;
  var attachmentCache = new Map;
  function attachmentsOf(body) {
    return [...String(body || "").matchAll(ATTACH)].map((m) => m[1] ?? "").filter(Boolean);
  }
  function humanText(body) {
    return String(body || "").replace(/\n*Attached (images|files):\n(\[attachment:[0-9a-f-]{36}\]\n?)+\s*$/, "").replace(ATTACH, "").trim();
  }
  async function loadAttachment(id, holder) {
    if (!attachmentCache.has(id)) {
      attachmentCache.set(id, sql(`SELECT name, media_type, CASE WHEN media_type LIKE 'image/%' AND octet_length(data) <= 4194304 THEN encode(data, 'base64') ELSE '' END
      FROM attachments WHERE id = '${id}'`).then((rows) => rows[0] || null).catch(() => null));
    }
    const row = await attachmentCache.get(id);
    if (!row) {
      holder.append(el("span", "g-file", "attachment"));
      return;
    }
    const name = String(row[0] ?? "");
    const type = String(row[1] ?? "");
    const data = String(row[2] ?? "");
    if (data) {
      const img = el("img");
      img.alt = name;
      img.src = `data:${type};base64,${data}`;
      img.loading = "lazy";
      img.addEventListener("click", () => {
        const box = el("div", "g-lightbox");
        box.setAttribute("role", "dialog");
        box.setAttribute("aria-label", name);
        const big = el("img");
        big.src = img.src;
        big.alt = name;
        box.append(big);
        box.onclick = () => box.remove();
        document.body.append(box);
      });
      holder.append(img);
    } else {
      const f = el("span", "g-file");
      f.textContent = name;
      holder.append(f);
    }
  }
  function renderItem(it, isLast) {
    const names = knownNames();
    let node;
    const data = it.data || {};
    switch (it.kind) {
      case "human": {
        node = el("div", "g-msg human", `<span class="g-avatar h">Z</span><div class="g-msg-body"></div>`);
        const body = $(".g-msg-body", node);
        const text = humanText(it.body);
        if (text && body) {
          const b = el("div", "g-bubble" + (it.delivered_at ? "" : " pending"));
          b.textContent = text;
          b.title = it.delivered_at ? "" : "Waiting for Grimm to start";
          body.append(b);
        }
        const ids = attachmentsOf(it.body);
        if (ids.length && body) {
          const th = el("div", "g-thumbs");
          body.append(th);
          ids.forEach((id) => {
            loadAttachment(id, th);
          });
        }
        break;
      }
      case "assistant_message":
        node = el("div", "g-msg grimm", `<span class="g-avatar g">G</span><div class="g-msg-body"><div class="g-name">Grimm</div><div class="g-md${isLast && managerWorking() ? " cursor" : ""}">${md(it.body, names)}</div><div class="gw-msg-actions" hidden></div></div>`);
        S.mdParsedText.set(it.item_id, it.body || "");
        S.mdLastAt.set(it.item_id, Date.now());
        if (window.grimmRuns && typeof window.grimmRuns.syncMessageActions === "function") {
          window.grimmRuns.syncMessageActions(node, it.body || "", it.item_id);
        }
        break;
      case "reasoning": {
        const full = String(it.body || "").trim();
        const firstLine = (full.split(`
`)[0] ?? "").slice(0, 140) || "…";
        node = el("div", "g-think", `<div class="g-think-row" role="button" tabindex="0"><span class="g-think-label">Thinking: ${esc(firstLine)}</span></div><div class="g-think-body">${esc(full)}</div>`);
        if (S.items.get(it.item_id)?._open)
          node.classList.add("open");
        const toggle = () => {
          node.classList.toggle("open");
          const cur = S.items.get(it.item_id);
          if (cur)
            cur._open = node.classList.contains("open");
        };
        const row = $(".g-think-row", node);
        if (row) {
          row.addEventListener("click", toggle);
          row.addEventListener("keydown", (e) => {
            if (e.key === "Enter" || e.key === " ") {
              e.preventDefault();
              toggle();
            }
          });
        }
        break;
      }
      case "tool_call": {
        const d = describeTool(it.item || {});
        let label = esc(d.label);
        if (names.length)
          label = label.replace(new RegExp(`\\b(${names.map((n) => n.replace(/[-]/g, "\\-")).join("|")})\\b`, "g"), (m) => chipHTML(m));
        node = el("div", "g-tool", `<div class="g-tool-row"><span class="g-tool-ico">${ICONS[d.icon] || ICONS.tool}</span><span class="g-tool-label">${label}</span>${statusHTML(d.info.status)}</div>
        <div class="g-tool-detail">${d.info.command ? `<pre class="cmd">${esc(d.info.command)}</pre>` : `<pre class="cmd">${esc(JSON.stringify(d.info.input || d.info.detail || {}, null, 2))}</pre>`}${d.info.output ? `<pre>${esc(d.info.output)}</pre>` : ""}</div>`);
        node.dataset.icon = d.icon || "tool";
        if (S.items.get(it.item_id)?._open)
          node.classList.add("open");
        const row = $(".g-tool-row", node);
        if (row) {
          row.addEventListener("click", (e) => {
            const target = e.target;
            if (target && typeof target.closest === "function" && target.closest(".g-wchip"))
              return;
            node.classList.toggle("open");
            const cur = S.items.get(it.item_id);
            if (cur)
              cur._open = node.classList.contains("open");
          });
        }
        break;
      }
      case "update": {
        const sums = (data.summaries || []).map(esc).join(" · ");
        const cleaned = cleanUpdateBody(it.body);
        node = el("div", "", `<div class="g-update" role="button" tabindex="0"><span class="g-uline">⚡ <b>Update</b> ${sums}</span></div><div class="g-update-detail g-md g-md-compact" hidden>${md(cleaned || it.body, names)}</div>`);
        const toggle = () => {
          const dd = $(".g-update-detail", node);
          if (dd)
            dd.hidden = !dd.hidden;
        };
        const upd = $(".g-update", node);
        if (upd) {
          upd.addEventListener("click", toggle);
          upd.addEventListener("keydown", (e) => {
            if (e.key === "Enter" || e.key === " ") {
              e.preventDefault();
              toggle();
            }
          });
        }
        break;
      }
      case "command":
        node = el("div", "g-command" + (data.status === "error" ? " error" : ""), `<div class="chead"><span>${esc(it.body)}</span>${statusHTML(data.status === "error" ? "error" : "done")}</div>${data.output ? `<pre>${esc(data.output)}</pre>` : ""}`);
        break;
      case "divider":
        node = el("div", "g-divider", esc(it.body));
        break;
      case "workflow_request":
        node = window.grimmRuns ? window.grimmRuns.renderCard(it) : el("div", "g-notice", esc(it.body));
        break;
      case "workflow_ask":
        node = window.grimmRuns ? window.grimmRuns.renderAskCard(it) : el("div", "g-notice", esc(it.body));
        break;
      case "workflow_attach":
        node = window.grimmRuns && typeof window.grimmRuns.renderAttachCard === "function" ? window.grimmRuns.renderAttachCard(it) : el("div", "g-notice", esc(it.body));
        break;
      case "workflow_steer":
        node = window.grimmRuns && typeof window.grimmRuns.renderSteerCard === "function" ? window.grimmRuns.renderSteerCard(it) : el("div", "g-notice", esc(it.body));
        break;
      case "devbox_proposal":
        node = window.grimmRuns && typeof window.grimmRuns.renderDevboxCard === "function" ? window.grimmRuns.renderDevboxCard(it) : el("div", "g-notice", esc(it.body));
        break;
      default:
        node = el("div", "g-notice" + (data.level === "error" ? " error" : ""), md(it.body));
    }
    node.dataset.id = it.item_id;
    return node;
  }
  var lastScrollTop = 0;
  var newPillEl = null;
  function compareThreadItem(a, b) {
    const xa = a.at || "";
    const ya = b.at || "";
    return xa < ya ? -1 : xa > ya ? 1 : a.item_id < b.item_id ? -1 : a.item_id > b.item_id ? 1 : 0;
  }
  function syncNewPill() {
    const p = newPillEl || $("#g-new-pill");
    if (!p)
      return;
    if (S.detached) {
      p.hidden = false;
      p.textContent = S.unseen > 0 ? `↓ Jump to latest (${S.unseen} new)` : "↓ Jump to latest";
      return;
    }
    p.hidden = S.pinned || S.unseen <= 0;
    if (!p.hidden)
      p.textContent = `↓ ${S.unseen} new`;
  }
  function pinToBottom() {
    const t = $("#g-thread");
    if (!t)
      return;
    S.pinned = true;
    S.unseen = 0;
    syncNewPill();
    t.scrollTop = t.scrollHeight;
    lastScrollTop = t.scrollTop;
  }
  function finishInitialPin() {
    if (S.ready || !S.gotThread || !S.gotState)
      return;
    const h = typeof location !== "undefined" && location.hash || "";
    if (h.startsWith("#item-") && jumpedHash !== h) {
      if (scrollToHashTarget()) {
        S.ready = true;
        S.pinned = false;
        $("#g-thread")?.classList.remove("g-loading");
        return;
      }
      if (fetchedHash !== h) {
        jumpToHashTarget();
        return;
      }
    }
    S.ready = true;
    pinToBottom();
    $("#g-thread")?.classList.remove("g-loading");
  }
  function nearBottom() {
    return S.pinned;
  }
  function scrollBottom(force) {
    if (force || S.pinned)
      pinToBottom();
  }
  function lastAssistantID() {
    for (let i = S.order.length - 1;i >= 0; i--) {
      const id = S.order[i];
      if (!id)
        continue;
      const it = S.items.get(id);
      if (!it)
        continue;
      if (it.kind === "assistant_message")
        return it.item_id;
      if (it.kind === "human")
        return "";
    }
    return "";
  }
  var MD_THROTTLE_MS = 300;
  function flushMarkdown(id) {
    const timer = S.mdTimers.get(id);
    if (timer) {
      clearTimeout(timer);
      S.mdTimers.delete(id);
    }
    const it = S.items.get(id);
    const node = S.nodes.get(id);
    if (!it || !node || it.kind !== "assistant_message")
      return;
    const m = $(".g-md", node);
    if (!m)
      return;
    m.innerHTML = md(it.body, knownNames());
    m.classList.toggle("cursor", id === lastAssistantID() && managerWorking());
    S.mdParsedText.set(id, it.body || "");
    S.mdLastAt.set(id, Date.now());
    if (window.grimmRuns && typeof window.grimmRuns.syncMessageActions === "function") {
      window.grimmRuns.syncMessageActions(node, it.body || "", id);
    }
  }
  function flushAllMarkdown() {
    const ids = new Set(S.mdTimers.keys());
    for (const [id, it] of S.items) {
      if (it.kind === "assistant_message" && S.mdParsedText.get(id) !== (it.body || "")) {
        ids.add(id);
      }
    }
    for (const id of ids)
      flushMarkdown(id);
  }
  function updateAssistantNode(node, it, isLast) {
    const m = $(".g-md", node);
    if (!m)
      return;
    const body = it.body || "";
    const parsed = S.mdParsedText.get(it.item_id) || "";
    const working = managerWorking();
    const sinceLast = Date.now() - (S.mdLastAt.get(it.item_id) || 0);
    if (working && body.startsWith(parsed) && body.length > parsed.length && sinceLast < MD_THROTTLE_MS) {
      let tail = $(".g-stream-tail", m);
      if (!tail) {
        tail = el("span", "g-stream-tail");
        m.append(tail);
      }
      tail.textContent = body.slice(parsed.length);
      m.classList.toggle("cursor", isLast && working);
      if (!S.mdTimers.has(it.item_id)) {
        S.mdTimers.set(it.item_id, setTimeout(() => flushMarkdown(it.item_id), MD_THROTTLE_MS - sinceLast));
      }
      return;
    }
    const timer = S.mdTimers.get(it.item_id);
    if (timer) {
      clearTimeout(timer);
      S.mdTimers.delete(it.item_id);
    }
    m.innerHTML = md(body, knownNames());
    m.classList.toggle("cursor", isLast && working);
    S.mdParsedText.set(it.item_id, body);
    S.mdLastAt.set(it.item_id, Date.now());
    if (window.grimmRuns && typeof window.grimmRuns.syncMessageActions === "function") {
      window.grimmRuns.syncMessageActions(node, body, it.item_id);
    }
  }
  function reconcileOptimistic(incoming) {
    if (!S.optimistic.size || !incoming.length)
      return;
    for (const it of incoming) {
      if (it.kind !== "human" || S.optimistic.has(it.item_id))
        continue;
      for (const [cid, pending] of S.optimistic) {
        if (pending.messageId && it.item_id === "m" + pending.messageId || !pending.messageId && humanText(it.body) === humanText(pending.body)) {
          S.optimistic.delete(cid);
          S.items.delete(cid);
          const idx = S.order.indexOf(cid);
          if (idx >= 0)
            S.order.splice(idx, 1);
          const oldNode = S.nodes.get(cid);
          if (oldNode) {
            oldNode.remove();
            S.nodes.delete(cid);
          }
          break;
        }
      }
    }
  }
  function markSupersededReasoning() {
    let seenReply = false;
    for (let i = S.order.length - 1;i >= 0; i--) {
      const id = S.order[i];
      if (!id)
        continue;
      const it = S.items.get(id);
      if (!it)
        continue;
      if (it.kind === "assistant_message" && (it.body || "").trim()) {
        seenReply = true;
        continue;
      }
      if (it.kind === "human") {
        seenReply = false;
        continue;
      }
      if (it.kind === "reasoning") {
        const node = S.nodes.get(id);
        if (node) {
          node.classList.toggle("done", seenReply);
          if (seenReply && !it._open)
            node.classList.remove("open");
        }
      }
    }
  }
  function applyDeltas(deltas) {
    const stick = nearBottom() && !loadingOlder;
    const last = lastAssistantID();
    let drifted = false;
    for (const dl of deltas) {
      if (!dl || !dl.append)
        continue;
      const it = S.items.get(dl.item_id);
      const node = S.nodes.get(dl.item_id);
      if (!it || !node) {
        drifted = true;
        continue;
      }
      const curBody = it.body || "";
      if (typeof dl.offset === "number" && curBody.length !== dl.offset) {
        drifted = true;
        continue;
      }
      it.body = curBody + dl.append;
      if (it.kind === "assistant_message") {
        updateAssistantNode(node, it, dl.item_id === last);
      } else if (it.kind === "reasoning") {
        const full = String(it.body || "").trim();
        const firstLine = (full.split(`
`)[0] ?? "").slice(0, 140) || "…";
        const lbl = $(".g-think-label", node);
        if (lbl)
          lbl.textContent = "Thinking: " + firstLine;
        const bdy = $(".g-think-body", node);
        if (bdy)
          bdy.textContent = full;
      }
    }
    markSupersededReasoning();
    if (stick)
      scrollBottom(true);
    if (drifted)
      reconcileThread();
  }
  function reconcileWorkflowAttachments() {
    const mergedAttachIds = new Set;
    const byMsg = new Map;
    const runs = window.grimmRuns;
    const requestPending = (key) => !!(runs && typeof runs.isPendingProposal === "function" && runs.isPendingProposal(key));
    let turnStart = 0;
    const flushTurn = (from, to) => {
      const msgs = [];
      const cards = [];
      for (let i = from;i < to; i++) {
        const id = S.order[i];
        if (!id)
          continue;
        const it = S.items.get(id);
        if (!it)
          continue;
        if (it.kind === "assistant_message")
          msgs.push({ idx: i, it });
        else if (it.kind === "workflow_attach" || it.kind === "workflow_request")
          cards.push({ idx: i, it });
      }
      if (!msgs.length || !cards.length)
        return;
      const byKey = new Map;
      for (const c of cards) {
        const d = c.it.data || {};
        const key = d.itemKey || d.proposalId || d.runId || "";
        if (!key)
          continue;
        if (c.it.kind === "workflow_request" && !requestPending(key))
          continue;
        const nextMsg = msgs.find((m) => m.idx > c.idx) || msgs[msgs.length - 1];
        if (!nextMsg)
          continue;
        mergedAttachIds.add(c.it.item_id);
        const fromAttach = c.it.kind === "workflow_attach";
        const note = fromAttach ? c.it.body || "" : "";
        const prev = byKey.get(key);
        if (prev) {
          if (fromAttach && !prev.fromAttach) {
            prev.entry.note = note;
            prev.fromAttach = true;
          }
          if (!prev.entry.proposalId && d.proposalId)
            prev.entry.proposalId = d.proposalId;
          if (!prev.entry.runId && d.runId)
            prev.entry.runId = d.runId;
          continue;
        }
        const entry = { itemKey: key, proposalId: d.proposalId || "", runId: d.runId || "", note };
        byKey.set(key, { entry, fromAttach });
        let list = byMsg.get(nextMsg.it.item_id);
        if (!list) {
          list = [];
          byMsg.set(nextMsg.it.item_id, list);
        }
        list.push(entry);
      }
    };
    for (let i = 0;i < S.order.length; i++) {
      const id = S.order[i];
      const it = id ? S.items.get(id) : undefined;
      if (it && (it.kind === "human" || it.kind === "divider")) {
        flushTurn(turnStart, i);
        turnStart = i + 1;
      }
    }
    flushTurn(turnStart, S.order.length);
    if (window.grimmRuns && typeof window.grimmRuns.setMessageAttachments === "function") {
      for (const id of S.order) {
        const it = S.items.get(id);
        if (it && it.kind === "assistant_message") {
          window.grimmRuns.setMessageAttachments(id, byMsg.get(id) || []);
        }
      }
    }
    return { mergedAttachIds, byMsg };
  }
  function isWorkStepKind(kind) {
    return kind === "reasoning" || kind === "tool_call";
  }
  function groupWorkedRuns() {
    const box = $("#g-items");
    if (!box)
      return;
    const working = managerWorking();
    const desired = [];
    const usedGroups = new Set;
    let i = 0;
    while (i < S.order.length) {
      const id = S.order[i];
      const it = id ? S.items.get(id) : undefined;
      const node = id ? S.nodes.get(id) : undefined;
      if (!it || !node) {
        i++;
        continue;
      }
      if (isWorkStepKind(it.kind)) {
        const runIds = [];
        let j = i;
        while (j < S.order.length) {
          const jid = S.order[j];
          const jit = jid ? S.items.get(jid) : undefined;
          const jnode = jid ? S.nodes.get(jid) : undefined;
          if (!jid || !jit || !jnode) {
            j++;
            continue;
          }
          if (!isWorkStepKind(jit.kind))
            break;
          runIds.push(jid);
          j++;
        }
        if (runIds.length >= 2) {
          const key = runIds[0];
          usedGroups.add(key);
          let hasReplyAfter = false;
          for (let k = j;k < S.order.length; k++) {
            const kid = S.order[k];
            const kit = kid ? S.items.get(kid) : undefined;
            if (kit && kit.kind === "assistant_message" && (kit.body || "").trim()) {
              hasReplyAfter = true;
              break;
            }
            if (kit && kit.kind === "human")
              break;
          }
          const anyRunning = runIds.some((rid) => {
            const rit = S.items.get(rid);
            return !!(rit && rit.kind === "tool_call" && rit.item && rit.item.status === "running");
          });
          const isActiveRun = !hasReplyAfter && (anyRunning || working && j === S.order.length);
          let grp = S.workedNodes.get(key);
          if (!grp) {
            const created = el("details", "g-worked", `<summary class="g-worked-sum"><span class="g-worked-label"></span><span class="g-worked-caret" aria-hidden="true">▸</span></summary><div class="g-worked-steps"></div>`);
            created.dataset.workedKey = key;
            created.addEventListener("toggle", () => {
              S.workedOpen.set(key, created.open);
              const caret = $(".g-worked-caret", created);
              if (caret)
                caret.textContent = created.open ? "▾" : "▸";
            });
            S.workedNodes.set(key, created);
            grp = created;
          }
          const stepsEl = $(".g-worked-steps", grp);
          if (stepsEl) {
            let prevStep = null;
            for (const rid of runIds) {
              const rn = S.nodes.get(rid);
              if (!rn)
                continue;
              if (rn.parentNode !== stepsEl || (prevStep ? prevStep.nextSibling !== rn : stepsEl.firstChild !== rn)) {
                stepsEl.insertBefore(rn, prevStep ? prevStep.nextSibling : stepsEl.firstChild);
              }
              prevStep = rn;
            }
          }
          const lbl = $(".g-worked-label", grp);
          if (lbl)
            lbl.textContent = isActiveRun ? `Working (${runIds.length} steps)…` : `Worked (${runIds.length} steps)`;
          grp.classList.toggle("is-active", isActiveRun);
          const manual = S.workedOpen.has(key) ? S.workedOpen.get(key) ?? null : null;
          const shouldOpen = manual !== null ? manual : isActiveRun;
          if (grp.open !== shouldOpen)
            grp.open = shouldOpen;
          const caret = $(".g-worked-caret", grp);
          if (caret)
            caret.textContent = grp.open ? "▾" : "▸";
          desired.push(grp);
          i = j;
          continue;
        }
      }
      desired.push(node);
      i++;
    }
    for (const [key, grp] of S.workedNodes) {
      if (!usedGroups.has(key)) {
        grp.remove();
        S.workedNodes.delete(key);
      }
    }
    let prevNode = null;
    for (const node of desired) {
      if (node.parentNode !== box || (prevNode ? prevNode.nextSibling !== node : box.firstChild !== node)) {
        box.insertBefore(node, prevNode ? prevNode.nextSibling : box.firstChild);
      }
      prevNode = node;
    }
  }
  function upsertItems(items, reset, preservePlace) {
    const list = items || [];
    const stick = !preservePlace && (reset || nearBottom() && !loadingOlder);
    const box = $("#g-items");
    if (!box)
      return;
    if (reset) {
      const open = new Set([...S.items.values()].filter((x) => x._open).map((x) => x.item_id));
      for (const t of S.mdTimers.values())
        clearTimeout(t);
      S.mdTimers.clear();
      S.mdParsedText.clear();
      S.mdLastAt.clear();
      S.workedNodes.clear();
      S.items = new Map;
      S.nodes = new Map;
      S.order = [];
      box.innerHTML = "";
      for (const [cid, p] of S.optimistic) {
        S.items.set(cid, p);
        S.order.push(cid);
      }
      list.forEach((it) => {
        if (open.has(it.item_id))
          it._open = true;
      });
    }
    reconcileOptimistic(list);
    const addedIds = [];
    for (const it of list) {
      const prev = S.items.get(it.item_id);
      if (prev && prev._open)
        it._open = true;
      if (!prev) {
        S.order.push(it.item_id);
        addedIds.push(it.item_id);
      }
      S.items.set(it.item_id, it);
    }
    if (list.length || reset) {
      S.order.sort((a, b) => {
        const x = S.items.get(a);
        const y = S.items.get(b);
        return compareThreadItem({ at: x?.at, item_id: a }, { at: y?.at, item_id: b });
      });
    }
    const { mergedAttachIds, byMsg } = reconcileWorkflowAttachments();
    if (!reset && !preservePlace && !loadingOlder && S.ready && !S.pinned && addedIds.length) {
      const freshCount = addedIds.filter((id) => !mergedAttachIds.has(id) && chatShows(S.items.get(id))).length;
      if (freshCount > 0) {
        S.unseen += freshCount;
        syncNewPill();
      }
    }
    const last = lastAssistantID();
    const touched = new Set(list.map((i) => i.item_id));
    if (reset)
      for (const cid of S.optimistic.keys())
        touched.add(cid);
    for (const id of S.order) {
      const it = S.items.get(id);
      if (!it)
        continue;
      const node = S.nodes.get(id);
      if (mergedAttachIds.has(id) || !chatShows(it)) {
        if (node) {
          node.remove();
          S.nodes.delete(id);
        }
        continue;
      }
      if (node && !touched.has(id) && it.kind !== "assistant_message")
        continue;
      if (node && it.kind === "assistant_message" && !touched.has(id)) {
        if (!managerWorking() && S.mdTimers.has(id))
          flushMarkdown(id);
        $(".g-md", node)?.classList.toggle("cursor", id === last && managerWorking());
        if (byMsg.has(id) && window.grimmRuns && typeof window.grimmRuns.syncMessageActions === "function") {
          window.grimmRuns.syncMessageActions(node, it.body || "", id);
        }
        continue;
      }
      if (node && it.kind === "assistant_message") {
        updateAssistantNode(node, it, id === last);
        continue;
      }
      if (node && it.kind === "reasoning") {
        const full = String(it.body || "").trim();
        const firstLine = (full.split(`
`)[0] ?? "").slice(0, 140) || "…";
        const lbl = $(".g-think-label", node);
        if (lbl)
          lbl.textContent = "Thinking: " + firstLine;
        const bdy = $(".g-think-body", node);
        if (bdy)
          bdy.textContent = full;
        continue;
      }
      const fresh = renderItem(it, id === last);
      if (node)
        node.replaceWith(fresh);
      else
        box.append(fresh);
      S.nodes.set(id, fresh);
    }
    groupWorkedRuns();
    markSupersededReasoning();
    const emptyEl = $("#g-empty");
    if (emptyEl)
      emptyEl.hidden = S.items.size > 0;
    if (S.ready && !preservePlace && !scrollToHashTarget() && stick)
      scrollBottom(true);
    fleetThreadItems(list);
  }
  function applyResetKeepingPlace(kept, incoming, prevIds) {
    const keepIds = new Set(S.optimistic.keys());
    for (const it of kept)
      keepIds.add(it.item_id);
    for (const it of incoming)
      keepIds.add(it.item_id);
    for (const id of [...S.items.keys()]) {
      if (keepIds.has(id))
        continue;
      const t = S.mdTimers.get(id);
      if (t) {
        clearTimeout(t);
        S.mdTimers.delete(id);
      }
      S.mdParsedText.delete(id);
      S.mdLastAt.delete(id);
      S.items.delete(id);
      const n = S.nodes.get(id);
      if (n) {
        n.remove();
        S.nodes.delete(id);
      }
    }
    S.order = S.order.filter((id) => keepIds.has(id));
    upsertItems(incoming, false, true);
    const { mergedAttachIds } = reconcileWorkflowAttachments();
    const freshCount = incoming.filter((it) => !prevIds.has(it.item_id) && !mergedAttachIds.has(it.item_id) && chatShows(it)).length;
    if (freshCount > 0) {
      S.unseen += freshCount;
      syncNewPill();
    }
  }
  function chatShows(it) {
    if (!it)
      return false;
    if (!isPhone())
      return true;
    if (it.kind === "update")
      return false;
    if (it.kind === "notice")
      return !!(it.data && it.data.level === "error");
    return true;
  }
  function refilterChat() {
    if (!relayoutRows())
      return;
    if (S.ready && S.pinned)
      scrollBottom(true);
  }
  function refreshWorkflowCards() {
    const stick = nearBottom() && !loadingOlder;
    const byMsg = relayoutRows();
    if (!byMsg)
      return;
    const runs = window.grimmRuns;
    if (runs && typeof runs.syncMessageActions === "function") {
      for (const id of S.order) {
        const it = S.items.get(id);
        const node = S.nodes.get(id);
        if (it && node && it.kind === "assistant_message")
          runs.syncMessageActions(node, it.body || "", id);
      }
    }
    if (S.ready && stick)
      scrollBottom(true);
  }
  function relayoutRows() {
    const box = $("#g-items");
    if (!box)
      return null;
    const last = lastAssistantID();
    const { mergedAttachIds, byMsg } = reconcileWorkflowAttachments();
    for (const id of S.order) {
      const it = S.items.get(id);
      if (!it)
        continue;
      const node = S.nodes.get(id);
      const show = chatShows(it) && !mergedAttachIds.has(id);
      if (!show && node) {
        node.remove();
        S.nodes.delete(id);
      } else if (show && !node) {
        const fresh = renderItem(it, id === last);
        box.append(fresh);
        S.nodes.set(id, fresh);
      }
    }
    groupWorkedRuns();
    markSupersededReasoning();
    return byMsg;
  }
  function rerenderNamedItems() {
    for (const it of S.items.values()) {
      if (it.kind !== "assistant_message" && it.kind !== "tool_call" && it.kind !== "update" && it.kind !== "notice")
        continue;
      const node = S.nodes.get(it.item_id);
      if (node) {
        const fresh = renderItem(it, it.item_id === lastAssistantID());
        node.replaceWith(fresh);
        S.nodes.set(it.item_id, fresh);
      }
    }
  }
  async function fetchThreadPage(params) {
    const parts = [];
    if (params?.before)
      parts.push(`before=${encodeURIComponent(params.before)}`);
    if (params?.around)
      parts.push(`around=${encodeURIComponent(params.around)}`);
    if (params?.limit)
      parts.push(`limit=${encodeURIComponent(String(params.limit))}`);
    const suffix = parts.length ? `?${parts.join("&")}` : "";
    const res = await fetch(`/api/grimm/sessions/${encodeURIComponent(S.id)}/thread${suffix}`, {
      headers: { Accept: "application/json" }
    });
    if (!res.ok) {
      let msg = `HTTP ${res.status}`;
      try {
        const errBody = await res.json();
        if (errBody?.error || errBody?.message)
          msg = String(errBody.error || errBody.message);
      } catch {}
      throw new Error(msg);
    }
    return await res.json();
  }
  function captureThreadAnchor() {
    const t = $("#g-thread");
    if (!t)
      return null;
    const box = $("#g-items");
    const hasRect = typeof t.getBoundingClientRect === "function";
    const tTop = hasRect ? t.getBoundingClientRect().top : 0;
    let anchor = null;
    if (hasRect && box) {
      for (const ch of box.children) {
        if (ch.getBoundingClientRect().bottom > tTop) {
          anchor = ch;
          break;
        }
      }
      if (!anchor)
        anchor = box.firstElementChild;
    }
    const anchorEl = anchor;
    return {
      anchor,
      anchorId: anchorEl?.dataset?.id || "",
      anchorWorkedKey: anchorEl?.dataset?.workedKey || "",
      anchorOffset: anchor ? anchor.getBoundingClientRect().top - tTop : 0,
      tTop,
      fromBottom: t.scrollHeight - t.scrollTop
    };
  }
  function restoreThreadAnchor(snap, fallbackFromBottom) {
    const t = $("#g-thread");
    if (!t || !snap)
      return;
    let target = snap.anchor && snap.anchor.isConnected ? snap.anchor : null;
    if (!target) {
      const box = $("#g-items");
      if (box) {
        for (const ch of box.children) {
          const node = ch;
          if (snap.anchorId && node.dataset?.id === snap.anchorId || snap.anchorWorkedKey && node.dataset?.workedKey === snap.anchorWorkedKey) {
            target = ch;
            break;
          }
        }
      }
    }
    if (target && typeof target.getBoundingClientRect === "function") {
      t.scrollTop += target.getBoundingClientRect().top - snap.tTop - snap.anchorOffset;
    } else if (fallbackFromBottom) {
      t.scrollTop = t.scrollHeight - snap.fromBottom;
    }
    lastScrollTop = t.scrollTop;
  }
  var loadingOlder = false;
  async function loadOlder() {
    if (loadingOlder || !S.older || !S.beforeCursor || !S.id)
      return;
    loadingOlder = true;
    const btn = $("#g-older");
    if (btn) {
      btn.disabled = true;
      btn.textContent = "Loading…";
    }
    try {
      const data = await fetchThreadPage({ before: S.beforeCursor });
      const items = data.items || [];
      const snap = captureThreadAnchor();
      S.older = !!data.more;
      S.beforeCursor = data.before || "";
      if (btn)
        btn.hidden = !S.older;
      if (items.length)
        upsertItems(items, false);
      restoreThreadAnchor(snap, items.length > 0);
    } catch (e) {
      toast("Could not load older messages: " + errMsg(e), true);
    } finally {
      loadingOlder = false;
      if (btn) {
        btn.disabled = false;
        btn.textContent = "Load older messages";
        btn.hidden = !S.older;
      }
    }
  }
  var jumpingToLatest = false;
  async function jumpToLatest() {
    if (!S.detached) {
      pinToBottom();
      return;
    }
    if (jumpingToLatest || !S.id)
      return;
    jumpingToLatest = true;
    try {
      const data = await fetchThreadPage();
      S.detached = false;
      S.older = !!data.more;
      S.beforeCursor = data.before || "";
      const btn = $("#g-older");
      if (btn)
        btn.hidden = !S.older;
      upsertItems(data.items || [], true);
      pinToBottom();
    } catch (e) {
      toast("Could not load latest messages: " + errMsg(e), true);
    } finally {
      jumpingToLatest = false;
    }
  }
  var reconcileInFlight = false;
  var reconcileQueued = false;
  async function reconcileThread() {
    if (!S.id || S.detached)
      return;
    if (reconcileInFlight) {
      reconcileQueued = true;
      return;
    }
    reconcileInFlight = true;
    try {
      const sid = sqlText(S.id);
      const assistantIds = [];
      for (const [id, it] of S.items) {
        if (it && it.kind === "assistant_message" && /^[mt][0-9.]+$/.test(id)) {
          assistantIds.push(id);
        }
      }
      const idClause = assistantIds.length ? ` OR (t.kind = 'assistant_message' AND t.item_id IN (${assistantIds.map(sqlText).join(",")}))` : "";
      const q = `SELECT to_jsonb(t) FROM grimm_thread t WHERE t.session_id = ${sid} AND (` + `(t.kind = 'assistant_message' AND t.at >= coalesce((SELECT max(h.at) FROM grimm_thread h WHERE h.session_id = ${sid} AND h.kind = 'human'), '-infinity'::timestamptz))` + idClause + ` OR t.item_id IN (SELECT r.item_id FROM grimm_thread r WHERE r.session_id = ${sid} ORDER BY r.at DESC, r.item_id DESC LIMIT 50)` + `) ORDER BY t.at, t.item_id`;
      const rows = await sql(q);
      if (rows && rows.length) {
        const items = rows.map((r) => r[0]).filter((x) => Boolean(x));
        upsertItems(items, false);
        if (!managerWorking())
          flushAllMarkdown();
      }
    } catch (_) {} finally {
      reconcileInFlight = false;
      if (reconcileQueued) {
        reconcileQueued = false;
        reconcileThread();
      }
    }
  }
  function focusHashNode(node, h) {
    const grp = typeof node.closest === "function" ? node.closest("details.g-worked") : null;
    if (grp && !grp.open)
      grp.open = true;
    jumpedHash = h;
    S.pinned = false;
    requestAnimationFrame(() => {
      node.scrollIntoView({ block: "center" });
      node.classList.add("g-jump-highlight");
      setTimeout(() => node.classList.remove("g-jump-highlight"), 2500);
    });
  }
  function scrollToHashTarget() {
    const h = typeof location !== "undefined" && location.hash || "";
    if (!h.startsWith("#item-") || jumpedHash === h)
      return false;
    const targetId = decodeURIComponent(h.slice("#item-".length));
    const node = S.nodes.get(targetId);
    if (!node)
      return false;
    focusHashNode(node, h);
    return true;
  }
  async function jumpToHashTarget() {
    const h = typeof location !== "undefined" && location.hash || "";
    if (!h.startsWith("#item-") || jumpedHash === h)
      return false;
    if (scrollToHashTarget())
      return true;
    if (S.jumpingToHash || fetchedHash === h || !S.id)
      return false;
    const targetId = decodeURIComponent(h.slice("#item-".length));
    fetchedHash = h;
    S.jumpingToHash = true;
    try {
      const data = await fetchThreadPage({ around: targetId });
      const items = data.items || [];
      const contiguous = !data.more_after || S.items.size === 0 || items.some((it) => S.items.has(it.item_id));
      if (contiguous) {
        S.detached = false;
        const curOldestId = S.order[0];
        const curOldest = curOldestId ? S.items.get(curOldestId) : undefined;
        if (items.length && (!curOldest || compareThreadItem(items[0], curOldest) <= 0)) {
          S.older = !!data.more;
          S.beforeCursor = data.before || "";
        }
        if (items.length)
          upsertItems(items, false, true);
      } else {
        S.detached = true;
        S.unseen = 0;
        S.older = !!data.more;
        S.beforeCursor = data.before || "";
        upsertItems(items, true, true);
      }
      const olderBtn = $("#g-older");
      if (olderBtn)
        olderBtn.hidden = !S.older;
      S.pinned = false;
      syncNewPill();
      const node = S.nodes.get(targetId);
      if (node)
        focusHashNode(node, h);
      if (!S.ready) {
        S.ready = true;
        $("#g-thread")?.classList.remove("g-loading");
      }
      return Boolean(node);
    } catch {
      if (!S.ready) {
        S.ready = true;
        pinToBottom();
        $("#g-thread")?.classList.remove("g-loading");
      }
      return false;
    } finally {
      S.jumpingToHash = false;
    }
  }
  var jumpedHash = "";
  var fetchedHash = "";
  if (typeof window !== "undefined" && window.addEventListener) {
    window.addEventListener("hashchange", () => {
      jumpedHash = "";
      fetchedHash = "";
      if (!scrollToHashTarget())
        jumpToHashTarget();
    });
  }
  function bindThread() {
    const thread = $("#g-thread");
    if (thread) {
      thread.classList.add("g-loading");
      const olderBtn = $("#g-older");
      const sentinel = el("div", "g-older-sentinel");
      sentinel.setAttribute("aria-hidden", "true");
      if (typeof thread.insertBefore === "function") {
        thread.insertBefore(sentinel, olderBtn && olderBtn.parentNode === thread ? olderBtn : thread.firstChild);
      }
      newPillEl = el("button", "g-new-pill");
      newPillEl.id = "g-new-pill";
      newPillEl.type = "button";
      newPillEl.hidden = true;
      newPillEl.setAttribute("aria-live", "polite");
      newPillEl.addEventListener("click", () => {
        jumpToLatest();
      });
      if (typeof thread.append === "function")
        thread.append(newPillEl);
      olderBtn?.addEventListener("click", () => {
        loadOlder();
      });
      thread.addEventListener("scroll", () => {
        if (!S.ready || loadingOlder) {
          lastScrollTop = thread.scrollTop;
          return;
        }
        const cur = thread.scrollTop;
        const dist = thread.scrollHeight - cur - thread.clientHeight;
        if (cur < lastScrollTop && dist > 40) {
          S.pinned = false;
        } else if (!S.detached && !S.pinned && dist <= 40) {
          S.pinned = true;
          S.unseen = 0;
          syncNewPill();
        }
        lastScrollTop = cur;
      }, { passive: true });
      if (typeof ResizeObserver === "function") {
        const ro = new ResizeObserver(() => {
          if (S.ready && S.pinned && !loadingOlder)
            pinToBottom();
        });
        const itemsEl = $("#g-items");
        const typingEl = $("#g-typing");
        if (itemsEl)
          ro.observe(itemsEl);
        if (typingEl)
          ro.observe(typingEl);
        ro.observe(thread);
      }
      if (typeof IntersectionObserver === "function") {
        const io = new IntersectionObserver((entries) => {
          if (entries.some((e) => e.isIntersecting) && S.ready && !S.pinned && S.older && !loadingOlder) {
            loadOlder();
          }
        }, { root: thread, rootMargin: "120px 0px 0px 0px" });
        io.observe(sentinel);
      }
    }
  }

  // internal/web/ts/api/sse.ts
  function openSSEStream(url, opts) {
    const es = new EventSource(url);
    if (opts.onOpen) {
      es.onopen = () => {
        opts.onOpen?.();
      };
    }
    if (opts.onError) {
      es.onerror = (ev) => {
        opts.onError?.(ev);
      };
    }
    for (const eventName of opts.events) {
      es.addEventListener(eventName, (ev) => {
        const me = ev;
        const lastEventId = me?.lastEventId || "";
        const handler = opts.on?.[eventName];
        if (!opts.onEvent && !handler)
          return;
        const data = JSON.parse(me.data);
        if (opts.onEvent) {
          opts.onEvent({ type: eventName, data, lastEventId });
        }
        if (handler) {
          handler(data, lastEventId);
        }
      });
    }
    return {
      get raw() {
        return es;
      },
      get readyState() {
        return es.readyState;
      },
      close() {
        es.close();
      }
    };
  }

  // internal/web/ts/api/grimm.ts
  var GRIMM_OPTS = { redirectOnUnauthorized: true };
  function createGrimmSession(req) {
    return fetchJSON("POST", "/api/grimm/sessions", req, GRIMM_OPTS);
  }
  async function updateGrimmSession(sessionId, req) {
    await fetchJSON("PUT", `/api/grimm/sessions/${sessionId}`, req, GRIMM_OPTS);
  }
  function archiveGrimmSession(sessionId, req) {
    return fetchJSON("POST", `/api/grimm/sessions/${sessionId}/archive`, req, GRIMM_OPTS);
  }
  function archiveGrimmWorkers(sessionId) {
    return fetchJSON("POST", `/api/grimm/sessions/${sessionId}/archive-workers`, {}, GRIMM_OPTS);
  }
  function postGrimmMessage(sessionId, req) {
    return fetchJSON("POST", `/api/grimm/sessions/${sessionId}/messages`, req, GRIMM_OPTS);
  }
  async function interruptGrimmManager(sessionId) {
    await fetchJSON("POST", `/api/grimm/sessions/${sessionId}/manager/interrupt`, {}, GRIMM_OPTS);
  }
  function addGrimmDirective(sessionId, text) {
    return fetchJSON("POST", `/api/grimm/sessions/${sessionId}/directives`, { text }, GRIMM_OPTS);
  }
  async function removeGrimmDirective(sessionId, seq) {
    await fetchJSON("DELETE", `/api/grimm/sessions/${sessionId}/directives/${seq}`, undefined, GRIMM_OPTS);
  }
  function messageGrimmWorker(sessionId, workerName, text) {
    return fetchJSON("POST", `/api/grimm/sessions/${sessionId}/workers/${encodeURIComponent(workerName)}/message`, { text }, GRIMM_OPTS);
  }
  function stopGrimmWorker(sessionId, workerName) {
    return fetchJSON("POST", `/api/grimm/sessions/${sessionId}/workers/${encodeURIComponent(workerName)}/stop`, {}, GRIMM_OPTS);
  }
  function archiveGrimmWorker(sessionId, workerName) {
    return fetchJSON("POST", `/api/grimm/sessions/${sessionId}/workers/${encodeURIComponent(workerName)}/archive`, {}, GRIMM_OPTS);
  }
  function requestGrimmWorktreeDiff(sessionId) {
    return fetchJSON("POST", `/api/grimm/sessions/${sessionId}/worktree-diff`, {}, GRIMM_OPTS);
  }
  function requestGrimmReadFile(sessionId, path) {
    return fetchJSON("POST", `/api/grimm/sessions/${encodeURIComponent(sessionId)}/read-file`, { path }, GRIMM_OPTS);
  }
  async function sendGrimmPresence(sessionId, req, keepalive = false) {
    await fetchJSON("POST", `/api/grimm/sessions/${sessionId}/presence`, req, { keepalive });
  }
  var GRIMM_SESSION_EVENTS = [
    "state",
    "thread",
    "bus",
    "activity",
    "workflow_runs",
    "devbox_proposals",
    "hosts",
    "host_resources",
    "now"
  ];
  var GRIMM_WORKER_EVENTS = [
    "worker",
    "entries"
  ];
  function openGrimmSessionStream(sessionId, opts) {
    const qs = opts.lastEventId ? `?lastEventId=${encodeURIComponent(opts.lastEventId)}` : "";
    return openSSEStream(`/api/grimm/sessions/${sessionId}/stream${qs}`, {
      events: GRIMM_SESSION_EVENTS,
      onEvent: opts.onEvent,
      on: opts.on,
      onOpen: opts.onOpen,
      onError: opts.onError
    });
  }
  function openGrimmWorkerStream(sessionId, workerName, opts) {
    return openSSEStream(`/api/grimm/sessions/${sessionId}/workers/${encodeURIComponent(workerName)}/stream`, {
      events: GRIMM_WORKER_EVENTS,
      onEvent: opts.onEvent,
      on: opts.on,
      onOpen: opts.onOpen,
      onError: opts.onError
    });
  }

  // internal/web/ts/grimm/tabs.ts
  function openSheet(which) {
    if (!root)
      return;
    root.dataset.sheet = which;
    const bd = $("#g-sheet-backdrop");
    if (bd)
      bd.hidden = false;
    const title = $("#g-sheet-title");
    if (title)
      title.textContent = which === "directives" ? "Standing directives" : "Plans & Quota";
    const closeBtn = $("#g-sheet-close");
    if (closeBtn)
      closeBtn.focus();
  }
  function closeSheet() {
    if (!root || !root.dataset.sheet)
      return;
    delete root.dataset.sheet;
    const bd = $("#g-sheet-backdrop");
    if (bd)
      bd.hidden = true;
  }
  var TAB_SCROLLERS = { chat: "#g-thread", fleet: "#g-fleet", needs: "#g-needs-tray" };
  var tabScroll = new Map;
  function tabScroller(tab) {
    const sel = TAB_SCROLLERS[tab];
    return sel ? $(sel) : null;
  }
  function restoreTabScroll(tab) {
    if (tab === "chat" && S.pinned) {
      pinToBottom();
      return;
    }
    const el = tabScroller(tab);
    const top = tabScroll.get(tab);
    if (el && top !== undefined && el.scrollTop !== top)
      el.scrollTop = top;
  }
  function setTab(tab) {
    const prev = root ? root.dataset.tab || "" : "";
    if (prev && prev !== tab) {
      const out = tabScroller(prev);
      if (out)
        tabScroll.set(prev, out.scrollTop);
    }
    if (root)
      root.dataset.tab = tab;
    $$("#g-tabs button").forEach((b) => {
      b.classList.toggle("active", b.dataset.tab === tab);
      b.setAttribute("aria-selected", b.dataset.tab === tab ? "true" : "false");
    });
    if (tab === "needs" || prev === "needs")
      window.grimmRuns?.renderTray();
    restoreTabScroll(tab);
    if (typeof requestAnimationFrame === "function")
      requestAnimationFrame(() => {
        if (root?.dataset.tab === tab)
          restoreTabScroll(tab);
      });
  }
  function bindTabs() {
    const sheetClose = $("#g-sheet-close"), sheetBackdrop = $("#g-sheet-backdrop");
    if (sheetClose)
      sheetClose.addEventListener("click", closeSheet);
    if (sheetBackdrop)
      sheetBackdrop.addEventListener("click", closeSheet);
    $("#g-tabs")?.addEventListener("click", (e) => {
      const target = e.target;
      const b = target && typeof target.closest === "function" ? target.closest("button") : null;
      if (b && b.dataset.tab)
        setTab(b.dataset.tab);
    });
  }

  // internal/web/ts/grimm/rename.ts
  var renameMaxBytes = 200;
  function renameProblem(raw) {
    const t = raw.trim();
    if (!t)
      return "Enter a name.";
    if (new TextEncoder().encode(t).length > renameMaxBytes)
      return `Keep the name to ${renameMaxBytes} bytes or fewer.`;
    return "";
  }

  // internal/web/ts/grimm/header.ts
  function renderSession() {
    const s = S.session;
    if (!s.id)
      return;
    const archived = s.status === "archived";
    if (root)
      root.dataset.status = s.status || "active";
    const repoEl = $("#g-repo");
    if (repoEl)
      repoEl.textContent = s.title || s.repo || "";
    const branchEl = $("#g-branch");
    if (branchEl)
      branchEl.textContent = s.branch || "";
    const pickerLabel = $("#g-picker-label");
    if (pickerLabel)
      pickerLabel.textContent = s.title || s.repo || "";
    setCurrentPickerName(s.title || s.repo || "");
    const moreRename = $("#g-more-rename");
    if (moreRename)
      moreRename.hidden = archived;
    const pickerRename = $("#g-picker-rename");
    if (pickerRename)
      pickerRename.hidden = archived;
    if (archived)
      closeRename(false);
    const chipEl = $("#g-chip");
    if (chipEl)
      chipEl.title = `${s.repo} on ${s.host}
branch ${s.branch}${s.workspace_error ? `
worktree failed: ` + s.workspace_error : ""}`;
    const capLiveEl = $("#g-cap-live");
    if (capLiveEl)
      capLiveEl.textContent = String(s.live_workers ?? 0);
    const capMaxEl = $("#g-cap-max");
    if (capMaxEl)
      capMaxEl.textContent = String(s.max_workers ?? "");
    const capBtn = $("#g-cap");
    if (capBtn) {
      capBtn.classList.toggle("full", !archived && (s.live_workers || 0) >= (s.max_workers ?? 0));
      capBtn.disabled = archived;
      capBtn.title = archived ? `${s.live_workers || 0} live workers of ${s.max_workers} (session ended).` : `${s.live_workers || 0} live workers of this session's cap of ${s.max_workers}. Click to change the cap.`;
    }
    const moreCap = $("#g-more-cap");
    if (moreCap)
      moreCap.hidden = archived;
    const moreCapVal = $("#g-more-cap-val");
    if (moreCapVal)
      moreCapVal.textContent = `${s.live_workers ?? 0} / ${s.max_workers}`;
    const endSessionBtn = $("#g-end-session");
    if (endSessionBtn)
      endSessionBtn.hidden = archived;
    const archAllBtn = $("#g-archive-all");
    if (archAllBtn)
      archAllBtn.hidden = archived;
    const moreSep = $(".g-more-sep");
    if (moreSep)
      moreSep.hidden = archived;
    const composerEl = $("#g-composer");
    if (composerEl)
      composerEl.hidden = archived;
    const endedBanner = $("#g-ended-banner");
    if (endedBanner)
      endedBanner.hidden = !archived;
    const dirForm = $("#g-directive-form");
    if (dirForm)
      dirForm.hidden = archived;
    const branchNote = $("#g-ended-branch-note");
    if (branchNote)
      branchNote.innerHTML = s.branch ? ` Branch <code>${esc(s.branch)}</code> was kept.` : "";
    const sbxEl = $("#g-sandbox");
    const moreSbx = $("#g-more-sandbox");
    const moreSbxVal = $("#g-more-sandbox-val");
    if (sbxEl) {
      const isSbx = !!s.container;
      sbxEl.hidden = !isSbx;
      if (moreSbx)
        moreSbx.hidden = !isSbx;
      const sbxLabel = $("#g-sandbox-label");
      if (isSbx) {
        const cs = s.container_status || "pending";
        sbxEl.dataset.status = cs;
        const labels = {
          pending: "Starting sandbox…",
          creating: "Starting sandbox…",
          running: "Sandboxed",
          failed: "Sandbox failed",
          removing: "Removing sandbox…",
          removed: "Sandbox removed",
          remove_failed: "Sandbox cleanup failed"
        };
        if (sbxLabel)
          sbxLabel.textContent = labels[cs] || "Sandboxed";
        const parts = [labels[cs] || "Docker sandbox"];
        if (s.container_image)
          parts.push(`image: ${s.container_image}`);
        if (s.container_id)
          parts.push(`container: ${String(s.container_id).slice(0, 12)}`);
        if (s.container_error)
          parts.push(`error: ${s.container_error}`);
        sbxEl.title = parts.join(" · ");
        if (moreSbxVal)
          moreSbxVal.textContent = labels[cs] || cs;
      } else {
        sbxEl.dataset.status = "";
        if (sbxLabel)
          sbxLabel.textContent = "";
        sbxEl.title = "";
        if (moreSbxVal)
          moreSbxVal.textContent = "";
      }
    }
    const endSbxNote = $("#g-end-sandbox-note");
    if (endSbxNote)
      endSbxNote.hidden = !s.container;
    const mgrProv = s.manager_provider || "claude";
    const mgrModel = s.manager_model || "claude-opus-5-5";
    const mgrThinking = s.manager_thinking ? ` (${s.manager_thinking})` : "";
    const mgrSpeed = s.manager_service_tier ? ` · ${s.manager_service_tier}` : "";
    const moreModelVal = $("#g-more-model-val");
    if (moreModelVal)
      moreModelVal.textContent = `${mgrModel}${mgrThinking}${mgrSpeed}`;
    const modelEl = $("#g-model");
    const pickerDot = $("#g-picker-dot");
    const pickerBtn = $("#g-picker-btn");
    const pill = $("#g-pill");
    const pillLabel = $("#g-pill-label");
    const typingEl = $("#g-typing");
    const stopBtn = $("#g-stop");
    if (archived) {
      closeCapPopover(false);
      document.title = `Grimm · ${s.title || s.repo} (ended)`;
      if (pill) {
        pill.dataset.state = "offline";
        pill.title = "This session has ended. Transcripts and roster are read-only.";
      }
      if (pickerDot)
        pickerDot.dataset.state = "offline";
      if (pickerBtn)
        pickerBtn.title = "Switch session · Ended";
      if (pillLabel)
        pillLabel.textContent = "Ended";
      if (modelEl)
        modelEl.textContent = "";
      if (typingEl)
        typingEl.hidden = true;
      if (stopBtn)
        stopBtn.hidden = true;
      const cur = $(`#g-items [data-id="${CSS.escape(lastAssistantID())}"] .g-md`);
      if (cur)
        cur.classList.remove("cursor");
      return;
    }
    document.title = `Grimm · ${s.title || s.repo}`;
    const rawState = s.manager_state || "offline";
    const st = S.optimisticWorking && rawState !== "working" ? "working" : rawState;
    if (pill)
      pill.dataset.state = st;
    if (pickerDot)
      pickerDot.dataset.state = st;
    const working = st === "working" || st === "starting";
    if (modelEl) {
      modelEl.textContent = ` · ${shortModelName(mgrModel, s.manager_thinking)}${mgrSpeed}`;
    }
    const stateLabels = {
      idle: "Idle",
      working: "Working",
      starting: s.workspace_id ? "Warming up…" : "Worktree…",
      offline: s.manager_error ? "Error" : "Ready"
    };
    let label = stateLabels[st] || st;
    if (s.container && (s.container_status === "pending" || s.container_status === "creating"))
      label = "Starting sandbox…";
    if (st === "offline" && !s.workspace_id && !s.workspace_error)
      label = "Worktree…";
    if (s.workspace_error)
      label = "Worktree failed";
    if (s.container && s.container_status === "failed")
      label = "Sandbox failed";
    if (st === "working" && s.manager_turn_at)
      label += " · " + since(s.manager_turn_at);
    if (s.pending_updates && !working)
      label += ` · ${s.pending_updates} queued`;
    if (s.host_online === false)
      label += ` · ${s.host} offline`;
    if (pillLabel)
      pillLabel.textContent = label;
    if (pickerBtn)
      pickerBtn.title = `Switch session · ${label}`;
    const mgrAgent = s.manager_agent_id ? " · agent " + String(s.manager_agent_id).slice(0, 8) : "";
    const mgrTurns = s.manager_turns != null ? ` · ${s.manager_turns} turns` : "";
    if (pill)
      pill.title = `Manager: ${mgrProv}/${mgrModel}${mgrThinking}${mgrSpeed}${s.manager_login ? " on " + s.manager_login : ""}${mgrAgent}${mgrTurns}${s.manager_error ? `
` + s.manager_error : ""}`;
    if (typingEl)
      typingEl.hidden = !working;
    const typingLabel = $("#g-typing-label");
    if (typingLabel)
      typingLabel.textContent = st === "starting" ? "Warming up Grimm…" : "Grimm is working" + (s.manager_turn_at ? " · " + since(s.manager_turn_at) : "");
    if (stopBtn)
      stopBtn.hidden = st !== "working";
    const lastID = lastAssistantID();
    const curNode = lastID ? S.nodes.get(lastID) : null;
    const cur = curNode ? $(".g-md", curNode) : null;
    if (cur)
      cur.classList.toggle("cursor", st === "working");
    if (!working)
      flushAllMarkdown();
  }
  function openPicker() {
    const pop = $("#g-picker-pop"), btn = $("#g-picker-btn");
    if (!pop || !btn)
      return;
    closeCapPopover(false);
    pop.hidden = false;
    btn.setAttribute("aria-expanded", "true");
    if (matchMedia("(max-width: 780px)").matches) {
      const r = btn.getBoundingClientRect();
      const anchor = r.height > 0 ? r.bottom : $(".g-bar")?.getBoundingClientRect().bottom || 40;
      pop.style.top = Math.round(anchor + 6) + "px";
    } else {
      pop.style.top = "";
    }
  }
  function closePicker(refocusBtn) {
    const pop = $("#g-picker-pop"), btn = $("#g-picker-btn");
    if (!pop || pop.hidden)
      return;
    pop.hidden = true;
    if (btn) {
      btn.setAttribute("aria-expanded", "false");
      if (refocusBtn)
        btn.focus();
    }
  }
  function setCurrentPickerName(name) {
    const el = $(".g-picker-list a.is-current .g-picker-name");
    if (!el || !name)
      return;
    const first = el.firstChild;
    const text = first && first.nodeType === 3 ? first : null;
    const want = name + ((text ? text.nextSibling : first) ? " " : "");
    if (text) {
      if (text.textContent !== want)
        text.textContent = want;
    } else {
      el.insertBefore(document.createTextNode(want), first);
    }
  }
  var renameSaving = false;
  function openRename() {
    const pop = $("#g-rename-pop"), inp = $("#g-rename-input"), err = $("#g-rename-error");
    if (!pop || !inp || S.session.status === "archived")
      return;
    closePicker(false);
    closeCapPopover(false);
    setBarExpanded(false);
    if (err)
      err.textContent = "";
    inp.value = S.session.title || S.session.repo || "";
    pop.hidden = false;
    if (matchMedia("(max-width: 780px)").matches) {
      const btn = $("#g-picker-btn");
      const r = btn ? btn.getBoundingClientRect() : null;
      const anchor = r && r.height > 0 ? r.bottom : $(".g-bar")?.getBoundingClientRect().bottom || 40;
      pop.style.top = Math.round(anchor + 6) + "px";
    } else {
      pop.style.top = "";
    }
    inp.focus();
    inp.select();
  }
  function closeRename(refocus) {
    const pop = $("#g-rename-pop");
    if (!pop || pop.hidden)
      return;
    pop.hidden = true;
    const err = $("#g-rename-error");
    if (err)
      err.textContent = "";
    if (refocus)
      $("#g-picker-btn")?.focus();
  }
  async function saveRename() {
    if (renameSaving)
      return;
    const pop = $("#g-rename-pop"), inp = $("#g-rename-input"), err = $("#g-rename-error"), saveBtn = $("#g-rename-save");
    if (!pop || pop.hidden || !inp)
      return;
    const problem = renameProblem(inp.value);
    if (problem) {
      if (err)
        err.textContent = problem;
      inp.focus();
      return;
    }
    const title = inp.value.trim();
    if (title === (S.session.title || "")) {
      closeRename(true);
      return;
    }
    if (err)
      err.textContent = "";
    renameSaving = true;
    if (saveBtn)
      saveBtn.disabled = true;
    inp.readOnly = true;
    try {
      await updateGrimmSession(S.id, { title });
      S.session.title = title;
      renderSession();
      closeRename(true);
      toast(`Renamed to “${title}”.`);
    } catch (e) {
      if (err)
        err.textContent = `Could not rename: ${errMsg(e)}`;
      inp.focus();
    } finally {
      renameSaving = false;
      if (saveBtn)
        saveBtn.disabled = false;
      inp.readOnly = false;
    }
  }
  var capSaving = false;
  function capLimit() {
    return +(root?.dataset.capLimit || 0) || 100;
  }
  function openCapPopover() {
    const pop = $("#g-cap-pop"), btn = $("#g-cap"), inp = $("#g-cap-input"), err = $("#g-cap-error");
    if (!pop || !btn || !inp)
      return;
    if (err)
      err.textContent = "";
    inp.value = String(S.session.max_workers || 20);
    pop.hidden = false;
    btn.setAttribute("aria-expanded", "true");
    if (matchMedia("(max-width: 780px)").matches) {
      const r = btn.getBoundingClientRect();
      const anchor = r.height > 0 ? r.bottom : $(".g-bar")?.getBoundingClientRect().bottom || 40;
      pop.style.top = Math.round(anchor + 6) + "px";
    } else {
      pop.style.top = "";
    }
    inp.focus();
    inp.select();
  }
  function closeCapPopover(refocusBtn) {
    const pop = $("#g-cap-pop"), btn = $("#g-cap");
    if (!pop || pop.hidden)
      return;
    pop.hidden = true;
    if (btn)
      btn.setAttribute("aria-expanded", "false");
    const errEl = $("#g-cap-error");
    if (errEl)
      errEl.textContent = "";
    if (refocusBtn && btn)
      btn.focus();
  }
  async function saveCapPopover() {
    if (capSaving)
      return;
    const pop = $("#g-cap-pop"), inp = $("#g-cap-input"), err = $("#g-cap-error"), saveBtn = $("#g-cap-save");
    if (!pop || pop.hidden || !inp)
      return;
    const limit = capLimit();
    const raw = inp.value.trim();
    const n = Number(raw);
    if (!raw || !Number.isInteger(n) || n < 1 || n > limit) {
      if (err)
        err.textContent = `Enter a whole number from 1 to ${limit}.`;
      return;
    }
    if (err)
      err.textContent = "";
    if (n === Number(S.session.max_workers)) {
      closeCapPopover(false);
      return;
    }
    capSaving = true;
    if (saveBtn)
      saveBtn.disabled = true;
    try {
      await updateGrimmSession(S.id, { maxWorkers: n });
      S.session.max_workers = n;
      renderSession();
      closeCapPopover(false);
      toast(`Worker cap set to ${n}.`);
    } catch (e) {
      if (err)
        err.textContent = errMsg(e);
    } finally {
      capSaving = false;
      if (saveBtn)
        saveBtn.disabled = false;
    }
  }
  function setBarExpanded(open) {
    const bar = $(".g-bar"), barToggle = $("#g-bar-toggle"), morePop = $("#g-more-pop");
    if (!bar || !barToggle)
      return;
    bar.classList.toggle("is-expanded", open);
    barToggle.setAttribute("aria-expanded", open ? "true" : "false");
    if (morePop)
      morePop.hidden = !open;
  }
  function bindHeader() {
    $("#g-archive-all")?.addEventListener("click", async () => {
      setBarExpanded(false);
      const live = S.workers.filter((w) => w.status !== "archived");
      if (!live.length)
        return toast("No workers to archive.");
      if (!confirm(`Archive all ${live.length} worker(s)? Files in the worktree stay.`))
        return;
      toast("Archiving… (this takes ~20 s per agent, in parallel)");
      try {
        const r = await archiveGrimmWorkers(S.id);
        const archived = Array.isArray(r.archived) ? r.archived : [];
        toast(`Archived ${archived.length}: ${archived.join(", ") || "none"}`);
      } catch (e) {
        toast(errMsg(e), true);
      }
    });
    $("#g-cap")?.addEventListener("click", () => {
      const pop = $("#g-cap-pop");
      if (pop && pop.hidden)
        openCapPopover();
      else
        closeCapPopover(false);
    });
    $("#g-cap-dec")?.addEventListener("click", () => {
      const inp = $("#g-cap-input");
      if (!inp)
        return;
      const cur = parseInt(inp.value, 10) || S.session.max_workers || 20;
      inp.value = String(Math.max(1, cur - 1));
      const err = $("#g-cap-error");
      if (err)
        err.textContent = "";
      inp.focus();
    });
    $("#g-cap-inc")?.addEventListener("click", () => {
      const inp = $("#g-cap-input");
      if (!inp)
        return;
      const cur = parseInt(inp.value, 10) || S.session.max_workers || 20;
      inp.value = String(Math.min(capLimit(), cur + 1));
      const err = $("#g-cap-error");
      if (err)
        err.textContent = "";
      inp.focus();
    });
    $("#g-cap-save")?.addEventListener("click", () => {
      saveCapPopover();
    });
    $("#g-cap-input")?.addEventListener("keydown", (e) => {
      if (e.key === "Enter") {
        e.preventDefault();
        saveCapPopover();
      } else if (e.key === "Escape") {
        e.preventDefault();
        closeCapPopover(true);
      }
    });
    $("#g-cap-input")?.addEventListener("input", () => {
      const err = $("#g-cap-error");
      if (err)
        err.textContent = "";
    });
    $("#g-cap-pop")?.addEventListener("focusout", (e) => {
      const pop = $("#g-cap-pop");
      if (!pop || pop.hidden)
        return;
      const next = e.relatedTarget;
      if (next && $("#g-cap-wrap")?.contains(next))
        return;
      setTimeout(() => {
        const p = $("#g-cap-pop");
        if (!p || p.hidden)
          return;
        if ($("#g-cap-wrap")?.contains(document.activeElement))
          return;
        saveCapPopover();
      }, 0);
    });
    document.addEventListener("mousedown", (e) => {
      const pop = $("#g-cap-pop");
      if (!pop || pop.hidden)
        return;
      if (!$("#g-cap-wrap")?.contains(e.target))
        saveCapPopover();
    });
    $("#g-more-rename")?.addEventListener("click", (e) => {
      e.stopPropagation();
      openRename();
    });
    $("#g-picker-rename")?.addEventListener("click", (e) => {
      e.stopPropagation();
      openRename();
    });
    $("#g-rename-pop")?.addEventListener("submit", (e) => {
      e.preventDefault();
      saveRename();
    });
    $("#g-rename-cancel")?.addEventListener("click", () => closeRename(true));
    $("#g-rename-input")?.addEventListener("keydown", (e) => {
      if (e.key === "Escape") {
        e.preventDefault();
        e.stopPropagation();
        closeRename(true);
      }
    });
    $("#g-rename-input")?.addEventListener("input", () => {
      const err = $("#g-rename-error");
      if (err)
        err.textContent = "";
    });
    document.addEventListener("mousedown", (e) => {
      const pop = $("#g-rename-pop");
      if (pop && !pop.hidden && !pop.contains(e.target))
        closeRename(false);
    });
    $("#g-picker-btn")?.addEventListener("click", () => {
      const pop = $("#g-picker-pop");
      if (pop && pop.hidden)
        openPicker();
      else
        closePicker(false);
    });
    document.addEventListener("mousedown", (e) => {
      const pop = $("#g-picker-pop");
      if (pop && !pop.hidden && !$("#g-picker-wrap")?.contains(e.target))
        closePicker(false);
    });
    const bar = $(".g-bar"), barToggle = $("#g-bar-toggle"), morePop = $("#g-more-pop"), moreWrap = $("#g-more-wrap");
    if (barToggle) {
      barToggle.addEventListener("click", (e) => {
        e.stopPropagation();
        setBarExpanded(morePop ? Boolean(morePop.hidden) : !(bar && bar.classList.contains("is-expanded")));
      });
      const moreQuotaBtn = $("#g-more-quota");
      if (moreQuotaBtn) {
        moreQuotaBtn.addEventListener("click", (e) => {
          e.stopPropagation();
          setBarExpanded(false);
          openSheet("quota");
        });
      }
      const moreDirBtn = $("#g-more-directives");
      if (moreDirBtn) {
        moreDirBtn.addEventListener("click", (e) => {
          e.stopPropagation();
          setBarExpanded(false);
          openSheet("directives");
        });
      }
      const moreCapBtn = $("#g-more-cap");
      if (moreCapBtn) {
        moreCapBtn.addEventListener("click", (e) => {
          e.stopPropagation();
          setBarExpanded(false);
          openCapPopover();
        });
      }
      document.addEventListener("click", (e) => {
        if (morePop && morePop.hidden)
          return;
        if (!morePop && !(bar && bar.classList.contains("is-expanded")))
          return;
        if (moreWrap && moreWrap.contains(e.target))
          return;
        setBarExpanded(false);
      });
      document.addEventListener("keydown", (e) => {
        if (e.key === "Escape" && morePop && !morePop.hidden) {
          e.preventDefault();
          setBarExpanded(false);
          barToggle.focus();
        }
      });
    }
  }

  // internal/web/ts/grimm/enddialog.ts
  var endingSession = false;
  var endCheckToken = 0;
  var endWtTouched = false;
  var endDiffFiles = [];
  function renderEndDiffFile(idx) {
    const view = $("#g-end-diff-view");
    const filesBox = $("#g-end-diff-files");
    if (!view || !filesBox)
      return;
    const f = endDiffFiles[idx];
    if (!f) {
      view.innerHTML = "";
      return;
    }
    $$(".g-end-diff-file", filesBox).forEach((b, i) => {
      b.classList.toggle("active", i === idx);
      b.setAttribute("aria-selected", i === idx ? "true" : "false");
    });
    const stats = f.binary ? '<span class="muted">binary</span>' : `${f.additions ? `<span class="g-stat-add">+${f.additions}</span>` : ""}${f.deletions ? `<span class="g-stat-del">−${f.deletions}</span>` : ""}`;
    let body = "";
    if (f.binary) {
      body = '<p class="muted small g-diff-note">Binary file — text diff not shown.</p>';
    } else if (f.diff) {
      body = `<pre class="g-diff-pre">${formatUnifiedDiff(f.diff)}</pre>${f.truncated ? '<p class="muted small g-diff-note">Diff truncated for preview.</p>' : ""}`;
    } else if (f.truncated) {
      body = '<p class="muted small g-diff-note">Diff omitted (preview size limit reached).</p>';
    } else {
      body = '<p class="muted small g-diff-note">Empty file or mode-only change.</p>';
    }
    view.innerHTML = `<div class="g-diff-head"><span class="g-dst st-${esc(f.status === "?" ? "u" : (f.status || "m").toLowerCase())}">${esc(f.status || "M")}</span><code class="g-diff-path">${esc(f.path)}</code><span class="g-diff-stats">${stats}</span></div>${body}`;
  }
  function renderEndDiff(files) {
    endDiffFiles = files || [];
    const box = $("#g-end-diff");
    const list = $("#g-end-diff-files");
    const modal = $("#g-end-modal");
    if (!box || !list)
      return;
    list.innerHTML = "";
    if (!endDiffFiles.length) {
      box.hidden = true;
      modal?.classList.remove("has-diff");
      return;
    }
    endDiffFiles.forEach((f, i) => {
      const stCls = f.status === "?" ? "u" : (f.status || "m").toLowerCase();
      const counts = f.binary ? '<span class="muted">bin</span>' : `${f.additions ? `<span class="g-stat-add">+${f.additions}</span>` : ""}${f.deletions ? `<span class="g-stat-del">−${f.deletions}</span>` : ""}`;
      const btn = el("button", "g-end-diff-file", `<span class="g-dst st-${esc(stCls)}">${esc(f.status || "M")}</span><span class="g-df-path">${esc(f.path)}</span><span class="g-df-counts">${counts}</span>`);
      btn.type = "button";
      btn.setAttribute("role", "tab");
      btn.setAttribute("aria-selected", i === 0 ? "true" : "false");
      btn.addEventListener("click", () => renderEndDiffFile(i));
      list.append(btn);
    });
    box.hidden = false;
    modal?.classList.add("has-diff");
    renderEndDiffFile(0);
  }
  function setEndWtStatus(state, text) {
    const st = $("#g-end-wt-status");
    if (!st)
      return;
    st.dataset.state = state;
    st.textContent = text;
  }
  async function loadWorktreeDiff(token) {
    const chk = $("#g-end-delete-wt");
    const box = $("#g-end-diff");
    const modal = $("#g-end-modal");
    if (box)
      box.hidden = true;
    modal?.classList.remove("has-diff");
    endDiffFiles = [];
    if (chk) {
      chk.checked = false;
      chk.disabled = false;
    }
    setEndWtStatus("checking", "Checking worktree for uncommitted changes…");
    let req;
    try {
      req = await requestGrimmWorktreeDiff(S.id);
    } catch (e) {
      if (token !== endCheckToken)
        return;
      setEndWtStatus("warn", `Could not inspect worktree: ${errMsg(e)}. You can still end the session.`);
      return;
    }
    if (token !== endCheckToken)
      return;
    const cmdId = typeof req.commandId === "string" ? req.commandId : "";
    if (req.noWorkspace || !cmdId || !/^[0-9a-f-]{36}$/.test(cmdId)) {
      setEndWtStatus("none", "No git worktree has been created for this session yet.");
      if (chk)
        chk.disabled = true;
      return;
    }
    const deadline = Date.now() + 15000;
    while (Date.now() < deadline) {
      if (token !== endCheckToken)
        return;
      try {
        const rows = await sql(`SELECT status, result, error FROM commands WHERE id = '${cmdId}'`);
        if (token !== endCheckToken)
          return;
        const firstRow = rows[0] || [];
        const status = firstRow[0];
        const result = firstRow[1];
        const cmdErr = firstRow[2];
        if (status === "succeeded") {
          const wt = result && result.worktreeDiff || {};
          if (wt.error) {
            setEndWtStatus("warn", `Could not inspect worktree: ${wt.error}. You can still end the session.`);
            return;
          }
          if (wt.clean) {
            setEndWtStatus("clean", "Worktree is clean (no uncommitted changes).");
            if (chk && !endWtTouched)
              chk.checked = true;
            return;
          }
          const files = Array.isArray(wt.files) ? wt.files : [];
          const n = files.length;
          setEndWtStatus("dirty", `Worktree has ${n} uncommitted ${n === 1 ? "file" : "files"}${wt.truncated ? " (preview truncated)" : ""}.`);
          renderEndDiff(files);
          return;
        }
        if (status === "failed" || status === "expired") {
          setEndWtStatus("warn", `Could not inspect worktree (${String(cmdErr || status)}). You can still end the session.`);
          return;
        }
      } catch (e) {
        if (token !== endCheckToken)
          return;
        setEndWtStatus("warn", `Could not read worktree status: ${errMsg(e)}. You can still end the session.`);
        return;
      }
      await new Promise((ok) => setTimeout(ok, 350));
    }
    if (token !== endCheckToken)
      return;
    setEndWtStatus("warn", "Worktree check timed out (host may be offline). You can still end the session.");
  }
  function openEndDialog() {
    if (isArchived())
      return;
    const dlg = $("#g-end-dialog");
    if (!dlg)
      return;
    closePicker(false);
    closeCapPopover(false);
    const live = S.session.live_workers ?? 0;
    const lead = $("#g-end-lead");
    if (lead) {
      lead.textContent = live === 0 ? "Stops Grimm's turn (0 live workers), archives its Paseo agent, and removes this session from the active picker." : `Stops Grimm's turn and ${live} live ${live === 1 ? "worker" : "workers"}, archives their Paseo agents, and removes this session from the active picker.`;
    }
    const br = $("#g-end-branch");
    if (br)
      br.textContent = S.session.branch || "grimm/…";
    const errEl = $("#g-end-error");
    if (errEl)
      errEl.textContent = "";
    endWtTouched = false;
    const token = ++endCheckToken;
    dlg.hidden = false;
    $("#g-end-cancel")?.focus();
    loadWorktreeDiff(token);
  }
  function closeEndDialog(refocusBtn) {
    if (endingSession)
      return;
    const dlg = $("#g-end-dialog");
    if (!dlg || dlg.hidden)
      return;
    endCheckToken++;
    dlg.hidden = true;
    const errEl = $("#g-end-error");
    if (errEl)
      errEl.textContent = "";
    if (refocusBtn)
      $("#g-end-session")?.focus();
  }
  async function confirmEndSession() {
    if (endingSession)
      return;
    const err = $("#g-end-error");
    const confirmBtn = $("#g-end-confirm");
    const cancelBtn = $("#g-end-cancel");
    const chk = $("#g-end-delete-wt");
    if (err)
      err.textContent = "";
    endingSession = true;
    endCheckToken++;
    if (confirmBtn) {
      confirmBtn.disabled = true;
      confirmBtn.textContent = "Ending session…";
    }
    if (cancelBtn)
      cancelBtn.disabled = true;
    if (chk)
      chk.disabled = true;
    try {
      const r = await archiveGrimmSession(S.id, { deleteWorktree: !!(chk && chk.checked) });
      location.href = r.nextUrl || "/";
    } catch (e) {
      if (err)
        err.textContent = errMsg(e);
      endingSession = false;
      if (confirmBtn) {
        confirmBtn.disabled = false;
        confirmBtn.textContent = "End session";
      }
      if (cancelBtn)
        cancelBtn.disabled = false;
      if (chk && S.session.workspace_id)
        chk.disabled = false;
    }
  }
  function bindEndDialog() {
    $("#g-end-session")?.addEventListener("click", () => {
      setBarExpanded(false);
      openEndDialog();
    });
    $("#g-end-cancel")?.addEventListener("click", () => closeEndDialog(true));
    $("#g-end-confirm")?.addEventListener("click", () => {
      confirmEndSession();
    });
    $("#g-end-delete-wt")?.addEventListener("change", () => {
      endWtTouched = true;
    });
    $("#g-end-dialog")?.addEventListener("click", (e) => {
      if (e.target === $("#g-end-dialog"))
        closeEndDialog(true);
    });
  }

  // internal/web/ts/grimm/bus.ts
  function busLi(m, openSet) {
    const raw = String(m.body || "");
    const isLong = raw.length > 320 || raw.split(`
`).length > 6;
    const isOpen = !!(isLong && openSet && openSet.has(m.id));
    const senderHTML = workerByName(m.sender) ? chipHTML(m.sender) : `<b>${esc(m.sender)}</b>`;
    const recipHTML = workerByName(m.recipient) ? chipHTML(m.recipient) : `<b>${esc(m.recipient)}</b>`;
    const li = el("li", `k-${esc(m.kind)}${isLong ? " is-clamped" : ""}${isOpen ? " open" : ""}`, `<div class="route">${senderHTML} <span class="g-bus-arrow" aria-hidden="true">→</span> ${recipHTML}<span class="kind">${esc(m.kind)}</span><time class="g-bus-time">${shortTime(m.created_at)}</time></div>` + `<div class="body g-md g-md-compact">${md(raw, knownNames())}</div>` + (isLong ? `<button type="button" class="g-bus-more">${isOpen ? "Show less" : "Show more"}</button>` : ""));
    const syncMore = () => {
      const btn = $(".g-bus-more", li);
      if (btn)
        btn.textContent = li.classList.contains("open") ? "Show less" : "Show more";
    };
    li.addEventListener("click", (e) => {
      const target = e.target;
      if (target && typeof target.closest === "function") {
        if (target.closest("a, pre, code, .g-wchip"))
          return;
        if (target.closest("button") && !target.closest(".g-bus-more"))
          return;
      }
      if (!isLong)
        return;
      const nowOpen = li.classList.toggle("open");
      if (openSet) {
        if (nowOpen)
          openSet.add(m.id);
        else
          openSet.delete(m.id);
      }
      syncMore();
    });
    return li;
  }
  function syncBusSysToggle() {
    const ul = $("#g-bus");
    const btn = $("#g-bus-sys-toggle");
    if (!ul || !btn)
      return;
    const sysCount = S.bus.filter((m) => m.kind === "system").length;
    btn.hidden = sysCount === 0;
    const showing = ul.classList.contains("show-system");
    btn.setAttribute("aria-pressed", showing ? "true" : "false");
    btn.textContent = showing ? `Hide system (${sysCount})` : `Show system (${sysCount})`;
  }
  function addBus(items) {
    const ul = $("#g-bus");
    if (!ul)
      return;
    const stick = ul.scrollHeight - ul.scrollTop - ul.clientHeight < 60;
    for (const m of items) {
      if (S.bus.some((x) => x.id === m.id))
        continue;
      S.bus.push(m);
      ul.append(busLi(m));
    }
    while (S.bus.length > 300) {
      S.bus.shift();
      ul.firstChild?.remove();
    }
    syncBusSysToggle();
    if (stick)
      ul.scrollTop = ul.scrollHeight;
    if (S.focus && S.focusTab === "updates")
      renderFocusBody();
  }
  function bindBus() {
    const busSysToggle = $("#g-bus-sys-toggle");
    if (busSysToggle) {
      busSysToggle.addEventListener("click", () => {
        const ul = $("#g-bus");
        if (!ul)
          return;
        ul.classList.toggle("show-system");
        syncBusSysToggle();
      });
    }
  }
  function rerenderBus() {
    const ul = $("#g-bus");
    if (!ul)
      return;
    ul.innerHTML = "";
    S.bus.forEach((m) => ul.append(busLi(m)));
  }

  // internal/web/ts/grimm/focus.ts
  function closeFocusMenu() {
    const pop = $("#g-focus-more-pop"), btn = $("#g-focus-more-btn");
    if (pop)
      pop.hidden = true;
    if (btn)
      btn.setAttribute("aria-expanded", "false");
  }
  function openFocus(name) {
    if (!workerByName(name))
      return;
    if (S.focus !== name) {
      S.focusEntries = new Map;
      S.focusWorker = null;
    }
    S.focus = name;
    const focusEl = $("#g-focus");
    if (focusEl)
      focusEl.hidden = false;
    closeFocusMenu();
    if (root)
      root.dataset.focus = name;
    if (isPhone())
      setTab("fleet");
    setFocusTab("updates");
    renderFocusHead();
    if (S.focusReconnectTimer) {
      clearTimeout(S.focusReconnectTimer);
      S.focusReconnectTimer = null;
    }
    if (S.focusES)
      S.focusES.close();
    const es = openGrimmWorkerStream(S.id, name, {
      onOpen: () => {
        S.focusReconnectDelay = 1000;
      },
      onError: () => {
        if (S.focusES !== es || S.focus !== name)
          return;
        if (es.readyState === 2) {
          const delay = S.focusReconnectDelay;
          S.focusReconnectDelay = Math.min(S.focusReconnectDelay * 2, 15000);
          if (S.focusReconnectTimer)
            clearTimeout(S.focusReconnectTimer);
          S.focusReconnectTimer = setTimeout(() => {
            S.focusReconnectTimer = null;
            if (S.focus === name)
              openFocus(name);
          }, delay);
        }
      },
      on: {
        worker: (w) => {
          S.focusWorker = w;
          if (S.focusTab !== "log")
            renderFocusBody();
        },
        entries: (d) => {
          if (d.reset)
            S.focusEntries = new Map;
          for (const x of d.items)
            S.focusEntries.set(x.seq_start, x);
          if (S.focusTab === "log")
            renderFocusBody();
        }
      }
    });
    S.focusES = es;
    const card = document.querySelector(`.g-card[data-worker="${CSS.escape(name)}"]`);
    if (card) {
      card.classList.remove("flash");
      card.offsetWidth;
      card.classList.add("flash");
    }
    if (!matchMedia("(pointer: coarse)").matches)
      $("#g-focus-input")?.focus({ preventScroll: true });
  }
  function closeFocus() {
    S.focus = null;
    if (root)
      delete root.dataset.focus;
    const focusEl = $("#g-focus");
    if (focusEl)
      focusEl.hidden = true;
    if (S.focusReconnectTimer) {
      clearTimeout(S.focusReconnectTimer);
      S.focusReconnectTimer = null;
    }
    closeFocusMenu();
    if (S.focusES) {
      S.focusES.close();
      S.focusES = null;
    }
  }
  function renderFocusHead() {
    const w = workerByName(S.focus);
    if (!w)
      return;
    const archived = isArchived();
    const focusName = $("#g-focus-name");
    if (focusName)
      focusName.textContent = w.name;
    const focusSub = $("#g-focus-sub");
    if (focusSub)
      focusSub.textContent = `${w.role} · ${PROVIDER[w.provider] || w.provider} ${w.model} · ${w.login}`;
    const pill = $("#g-focus-status");
    if (pill) {
      pill.className = `g-status ${w.status}`;
      pill.textContent = w.status;
    }
    const focusId = $("#g-focus-id");
    if (focusId)
      focusId.textContent = w.agent_id ? w.agent_id.slice(0, 8) : "—";
    const focusForm = $("#g-focus-form");
    if (focusForm)
      focusForm.hidden = archived;
    const focusStop = $("#g-focus-stop");
    if (focusStop) {
      focusStop.hidden = archived;
      focusStop.disabled = archived || w.status !== "running";
    }
    const focusArchive = $("#g-focus-archive");
    if (focusArchive) {
      focusArchive.hidden = archived;
      focusArchive.disabled = archived || w.status === "archived";
    }
  }
  function setFocusTab(tab) {
    S.focusTab = tab;
    $$("#g-focus-tabs button").forEach((b) => b.classList.toggle("active", b.dataset.ftab === tab));
    renderFocusBody(true);
  }
  function logEntryNode(e, focusName) {
    const it = e.item || {};
    const names = knownNames();
    const logKey = `${focusName || ""}:${e.seq_start}`;
    if (e.kind === "assistant_message") {
      return el("div", "g-log-entry g-log-msg g-md g-md-compact", md(e.text || "", names));
    }
    if (e.kind === "user_message") {
      return el("div", "g-log-entry g-log-user", `<div class="g-log-tag">Message</div><div class="g-md g-md-compact">${md(e.text || "", names)}</div>`);
    }
    if (e.kind === "tool_call") {
      const d = describeTool(it);
      const what = d.info.command || d.info.detail.filePath || d.info.detail.query || "";
      const failed = d.info.status === "failed";
      const summary = `${failed ? "✕ " : ""}${d.label || d.info.name}`;
      const det = el("details", `g-log-entry g-log-tool${failed ? " is-err" : ""}`, `<summary><span class="g-log-tool-name">${esc(summary)}</span></summary>` + `<div class="g-log-tool-body">${what ? `<pre class="cmd">${esc(what)}</pre>` : ""}${d.info.output ? `<pre>${esc(d.info.output)}</pre>` : ""}</div>`);
      if (S.focusLogOpen.has(logKey))
        det.open = true;
      det.addEventListener("toggle", () => {
        if (det.open)
          S.focusLogOpen.add(logKey);
        else
          S.focusLogOpen.delete(logKey);
      });
      return det;
    }
    if (e.kind === "reasoning") {
      const full = String(e.text || "").trim();
      const first = (full.split(`
`)[0] ?? "").slice(0, 120) || "…";
      const det = el("details", "g-log-entry g-log-think", `<summary>Thinking: ${esc(first)}</summary><pre>${esc(full)}</pre>`);
      if (S.focusLogOpen.has(logKey))
        det.open = true;
      det.addEventListener("toggle", () => {
        if (det.open)
          S.focusLogOpen.add(logKey);
        else
          S.focusLogOpen.delete(logKey);
      });
      return det;
    }
    return el("div", "g-log-entry g-log-think", `[${esc(e.kind)}]`);
  }
  function renderFocusBody(jump) {
    const body = $("#g-focus-body");
    if (!body)
      return;
    const w = S.focusWorker || workerByName(S.focus) || {};
    const stick = jump || body.scrollHeight - body.scrollTop - body.clientHeight < 80;
    if (S.focusTab === "log") {
      const entries = [...S.focusEntries.values()].sort((a, b) => a.seq_start - b.seq_start);
      body.innerHTML = "";
      if (!entries.length) {
        body.append(el("p", "muted", w.agent_id ? "No activity yet." : "Starting…"));
      } else {
        const list = el("div", "g-log-list");
        entries.forEach((e) => list.append(logEntryNode(e, S.focus)));
        body.append(list);
      }
      if (stick)
        body.scrollTop = body.scrollHeight;
      return;
    }
    body.innerHTML = "";
    const taskDet = el("details", "g-focus-task", `<summary>Task &amp; plan</summary><div class="g-focus-task-body"><div class="g-md g-md-compact">${md(w.task || "No task recorded.", knownNames())}</div>` + `<p class="muted small">Hired ${esc(shortTime(w.created_at))} · ${esc(w.provider || "")}/${esc(w.model || "")} · plan ${esc(w.login || "")} (${esc(w.long_window || "")})${w.score == null ? "" : ` · score ${(+w.score).toFixed(1)}`}</p></div>`);
    const wName = w.name || "";
    if (S.focusTaskOpen.get(wName))
      taskDet.open = true;
    taskDet.addEventListener("toggle", () => S.focusTaskOpen.set(wName, taskDet.open));
    body.append(taskDet);
    if (w.last_response) {
      const replyBox = el("div", "g-focus-reply", `<div class="g-focus-sec-label">Latest reply</div><div class="g-md g-md-compact">${md(w.last_response, knownNames())}</div>`);
      body.append(replyBox);
    }
    const mine = S.bus.filter((m) => (m.sender === w.name || m.recipient === w.name || m.recipient === "all") && m.kind !== "system");
    if (mine.length) {
      const sec = el("div", "g-focus-bus-sec", `<div class="g-focus-sec-label">Updates (${mine.length})</div>`);
      const ul = el("ul", "g-bus");
      mine.forEach((m) => ul.append(busLi(m, S.focusBusOpen)));
      sec.append(ul);
      body.append(sec);
    } else if (!w.last_response) {
      body.append(el("p", "muted small", "No updates or final reply yet. Switch to Log for live activity."));
    }
    if (jump)
      body.scrollTop = 0;
  }
  function bindFocus() {
    $("#g-focus-close")?.addEventListener("click", closeFocus);
    $("#g-focus-tabs")?.addEventListener("click", (e) => {
      const target = e.target;
      const b = target && typeof target.closest === "function" ? target.closest("button") : null;
      if (b && b.dataset.ftab)
        setFocusTab(b.dataset.ftab);
    });
    $("#g-focus-form")?.addEventListener("submit", async (e) => {
      e.preventDefault();
      const box = $("#g-focus-input");
      if (!box)
        return;
      const v = box.value.trim();
      if (!v || !S.focus)
        return;
      try {
        await messageGrimmWorker(S.id, S.focus, v);
        box.value = "";
        toast(`Sent to ${S.focus}.`);
      } catch (err) {
        toast(errMsg(err), true);
      }
    });
    $("#g-focus-stop")?.addEventListener("click", async () => {
      closeFocusMenu();
      if (!S.focus)
        return;
      try {
        const r = await stopGrimmWorker(S.id, S.focus);
        toast(r.message ?? "");
      } catch (e) {
        toast(errMsg(e), true);
      }
    });
    $("#g-focus-archive")?.addEventListener("click", async () => {
      closeFocusMenu();
      const below = S.focus ? liveDescendants(S.focus).length : 0;
      const name = S.focus;
      if (!name || !confirm(below ? `Archive ${name}? This also archives its ${below} sub-worker${below === 1 ? "" : "s"}. Files stay.` : `Archive ${name}? Its files stay.`))
        return;
      toast(`Archiving ${name}…`);
      try {
        await archiveGrimmWorker(S.id, name);
        toast(`Archived ${name}.`);
      } catch (e) {
        toast(errMsg(e), true);
      }
    });
    const focusMoreBtn = $("#g-focus-more-btn"), focusMorePop = $("#g-focus-more-pop"), focusMoreWrap = $("#g-focus-more-wrap");
    if (focusMoreBtn && focusMorePop) {
      focusMoreBtn.addEventListener("click", (e) => {
        e.stopPropagation();
        const open = focusMorePop.hidden;
        focusMorePop.hidden = !open;
        focusMoreBtn.setAttribute("aria-expanded", open ? "true" : "false");
      });
      document.addEventListener("click", (e) => {
        if (!focusMorePop.hidden && focusMoreWrap && !focusMoreWrap.contains(e.target))
          closeFocusMenu();
      });
    }
  }

  // internal/web/ts/grimm/team.ts
  function activityLine(w) {
    return workerActivity(w);
  }
  function workerCardHTML(w) {
    const status = w.status;
    const running = status === "running";
    const act = running ? activityLine(w) : "";
    const tree = treeLine(w, S.workers);
    return `<div class="g-card-top"><span class="g-card-name">${esc(w.name)}</span><span class="g-card-role">${esc(w.role)}</span><span class="g-status ${esc(status)}">${esc(status)}</span></div>
    <div class="g-card-spec"><span class="g-dot ${provClass(w.provider)}"></span>${esc(PROVIDER[w.provider] || w.provider)} · ${esc(w.model)} · ${esc(String(w.login || "").split("@")[0])}${running && w.turn_at ? ` · <span class="g-since" data-since="${esc(w.turn_at)}">${since(w.turn_at)}</span>` : ""}</div>
    ${tree ? `<div class="g-card-tree">${esc(tree)}</div>` : ""}${act ? `<div class="g-card-act">${esc(act)}</div>` : ""}${w.task ? `<div class="g-card-task">${esc(w.task.replace(/\s+/g, " ").slice(0, 220))}</div>` : ""}`;
  }
  function workerCardSig(w) {
    return JSON.stringify([w.name, w.role, w.status, w.provider, w.model, w.login, w.turn_at, w.task, w.status === "running" ? activityLine(w) : "", treeLine(w, S.workers)]);
  }
  function fillWorkerCard(node, w) {
    node.className = `g-card ${provClass(w.provider)}`;
    node.innerHTML = workerCardHTML(w);
    node.dataset.worker = w.name;
    node.tabIndex = 0;
    node.setAttribute("role", "button");
    node.setAttribute("aria-label", `${w.name}, ${w.role}, ${w.status}`);
  }
  function workerCard(w) {
    const node = el("div");
    fillWorkerCard(node, w);
    return node;
  }
  var collapsedTrees = new Set;
  function liveChildrenOf(live) {
    const names = new Set(live.map((w) => w.name));
    const kids = new Map;
    for (const w of live) {
      const p = w.parent && names.has(w.parent) ? w.parent : "";
      let arr = kids.get(p);
      if (!arr) {
        arr = [];
        kids.set(p, arr);
      }
      arr.push(w);
    }
    return kids;
  }
  function subtreeOf(kids, name) {
    const out = [];
    const walk = (n) => {
      for (const c of kids.get(n) || []) {
        out.push(c);
        walk(c.name);
      }
    };
    walk(name);
    return out;
  }
  function liveDescendants(name) {
    return subtreeOf(liveChildrenOf(S.workers.filter((w) => w.status !== "archived")), name);
  }
  function subtreeToggleText(kids, name, open) {
    const live = subtreeOf(kids, name);
    const c = countTree(live);
    const archived = allDescendants(name, S.workers).filter((w) => w.status === "archived").length;
    const parts = [`${open ? "▾" : "▸"} ${live.length} sub-worker${live.length === 1 ? "" : "s"}`, `${c.working} working`];
    if (c.idle)
      parts.push(`${c.idle} idle`);
    if (c.failed)
      parts.push(`${c.failed} failed`);
    if (archived)
      parts.push(`${archived} archived`);
    if (c.attention)
      parts.push(`${c.attention} needs you`);
    return parts.join(" · ");
  }
  function toggleTree(name) {
    if (collapsedTrees.has(name))
      collapsedTrees.delete(name);
    else
      collapsedTrees.add(name);
    renderTeam();
  }
  function workerNode(w, kids) {
    const node = el("div", "g-node");
    node.append(workerCard(w));
    const children = kids.get(w.name) || [];
    if (!children.length)
      return node;
    const open = !collapsedTrees.has(w.name);
    const btn = el("button", "g-subtree-toggle", subtreeToggleText(kids, w.name, open));
    btn.type = "button";
    btn.setAttribute("aria-expanded", String(open));
    btn.addEventListener("click", (e) => {
      e.stopPropagation();
      toggleTree(w.name);
    });
    node.append(btn);
    const sub = el("div", "g-subtree");
    sub.dataset.parent = w.name;
    sub.hidden = !open;
    for (const c of children)
      sub.append(workerNode(c, kids));
    node.append(sub);
    return node;
  }
  var teamParts = new WeakMap;
  var livePool = new KeyedPool({
    key: (w) => w.name,
    sig: workerCardSig,
    create: () => {
      const node = el("div", "g-node");
      const card = el("div");
      node.append(card);
      teamParts.set(node, { card, toggle: null, sub: null });
      return node;
    },
    update: (node, w) => {
      const parts = teamParts.get(node);
      if (parts)
        fillWorkerCard(parts.card, w);
    }
  });
  var archivedPool = new KeyedPool({
    key: (w) => w.name,
    sig: workerCardSig,
    create: (w) => workerCard(w),
    update: (node, w) => fillWorkerCard(node, w)
  });
  function placeTree(container, list, kids) {
    livePool.place(container, list);
    for (const w of list) {
      const node = livePool.node(w.name);
      const parts = node ? teamParts.get(node) : undefined;
      if (!node || !parts)
        continue;
      const children = kids.get(w.name) || [];
      if (!children.length) {
        if (parts.toggle) {
          parts.toggle.remove();
          parts.toggle = null;
        }
        if (parts.sub) {
          parts.sub.remove();
          parts.sub = null;
        }
        continue;
      }
      const open = !collapsedTrees.has(w.name);
      if (!parts.toggle) {
        const btn = el("button", "g-subtree-toggle");
        btn.type = "button";
        const name = w.name;
        btn.addEventListener("click", (e) => {
          e.stopPropagation();
          toggleTree(name);
        });
        parts.toggle = btn;
        node.append(btn);
      }
      const text = subtreeToggleText(kids, w.name, open);
      if (parts.toggle.textContent !== text)
        parts.toggle.textContent = text;
      if (parts.toggle.getAttribute("aria-expanded") !== String(open))
        parts.toggle.setAttribute("aria-expanded", String(open));
      if (!parts.sub) {
        const sub = el("div", "g-subtree");
        sub.dataset.parent = w.name;
        parts.sub = sub;
        node.append(sub);
      }
      if (parts.sub.hidden !== !open)
        parts.sub.hidden = !open;
      placeTree(parts.sub, children, kids);
    }
  }
  function renderTeam() {
    const live = S.workers.filter((w) => w.status !== "archived");
    const arch = S.workers.filter((w) => w.status === "archived");
    const r = $("#g-roster");
    if (r) {
      const kids = liveChildrenOf(live);
      livePool.begin();
      placeTree(r, kids.get("") || [], kids);
      livePool.end();
      if (!live.length)
        r.append(el("p", "muted small", arch.length ? "No active workers. Archived ones are below." : "No workers yet. Grimm hires them when it needs them."));
    }
    const archWrap = $("#g-archived");
    if (archWrap)
      archWrap.hidden = !arch.length;
    const archCount = $("#g-archived-count");
    if (archCount)
      archCount.textContent = `(${arch.length})`;
    const ra = $("#g-roster-archived");
    if (ra) {
      archivedPool.begin();
      archivedPool.place(ra, arch);
      archivedPool.end();
    }
    const working = live.filter((w) => w.status === "running" || w.status === "starting").length;
    const nested = live.filter((w) => w.parent && live.some((p) => p.name === w.parent)).length;
    const teamSummary = $("#g-team-summary");
    if (teamSummary)
      teamSummary.textContent = live.length ? `${working} working · ${live.length - working} idle${nested ? ` · ${nested} sub-worker${nested === 1 ? "" : "s"}` : ""}` : "";
    if (S.focus)
      renderFocusHead();
  }

  // internal/web/ts/grimm/panels.ts
  function renderQuota() {
    const list = $("#g-quota");
    if (!list)
      return;
    const cands = S.quota || [];
    if (!cands.length) {
      list.innerHTML = '<p class="muted small">No plans on this host: add models to a model group on <a href="/usage">Plans</a>.</p>';
      return;
    }
    list.innerHTML = "";
    let shown = false;
    for (const c of cands) {
      const next = !!(c.eligible && !shown);
      if (next)
        shown = true;
      const rem = c.remaining_pct == null ? null : +c.remaining_pct;
      const exp = c.expected_remaining_pct == null ? null : +c.expected_remaining_pct;
      const prov = PROVIDER[c.provider] || c.provider;
      const mod = shortModelName(c.model, "").replace(/-(medium|high|low|max|minimal)$/i, "");
      const acctShort = String(c.login || "").split("@")[0] ?? "";
      const scorePart = c.eligible ? `score ${c.score == null ? "n/a" : (c.score >= 0 ? "+" : "") + (+c.score).toFixed(1)}${c.spread_penalty ? ` (−${(+c.spread_penalty).toFixed(0)} spread)` : ""}${c.live_workers ? ` · ${c.live_workers} hired` : ""}` : c.reason || "ineligible";
      const tip = `${prov} · ${c.model}${c.thinking ? " (" + c.thinking + ")" : ""} · ${c.login} · ${c.long_window}
Remaining ${rem == null ? "n/a" : rem.toFixed(0) + "%"}${exp == null ? "" : " (pace " + exp.toFixed(0) + "%)"} · ${scorePart}`;
      const tail = c.eligible ? acctShort ? ` <span class="g-q-sub">${esc(acctShort)}</span>` : "" : ` <span class="why">${esc(shortPlanReason(c.reason))}</span>`;
      const node = el("div", `g-q g-qrow ${provClass(c.provider)}${next ? " next" : ""}${c.eligible ? "" : " skip"}`, `<span class="g-dot"></span>` + `<span class="g-q-nm">${esc(prov)} · ${esc(mod)}${next ? '<span class="g-next">NEXT</span>' : ""}${tail}</span>` + `<span class="g-bar-meter"><i style="width:${Math.max(0, Math.min(100, rem ?? 0))}%"></i>${exp == null ? "" : `<b style="left:calc(${Math.max(0, Math.min(100, exp))}% - 1px)"></b>`}</span>` + `<span class="g-pct">${rem == null ? "n/a" : rem.toFixed(0) + "%"}</span>`);
      node.title = tip;
      list.append(node);
    }
    const topElig = cands.find((c) => c.eligible && c.remaining_pct != null);
    const moreQuotaVal = $("#g-more-quota-val");
    if (moreQuotaVal)
      moreQuotaVal.textContent = topElig ? `${Number(topElig.remaining_pct).toFixed(0)}% rem` : "";
    const quotaMeta = $("#g-quota-meta");
    if (quotaMeta)
      quotaMeta.textContent = `${S.session.host || "host"} · ${shortTime(new Date().toISOString())} · hover a row for score and account`;
  }
  function renderDirectives() {
    const ol = $("#g-directives");
    if (!ol)
      return;
    ol.innerHTML = "";
    const moreDirVal = $("#g-more-directives-val");
    if (moreDirVal)
      moreDirVal.textContent = S.directives.length ? String(S.directives.length) : "";
    const archived = isArchived();
    for (const d of S.directives) {
      const li = el("li");
      li.value = d.seq;
      li.textContent = d.text;
      if (!archived) {
        const b = el("button", "", "×");
        b.type = "button";
        b.title = `Remove directive ${d.seq}`;
        b.setAttribute("aria-label", `Remove directive ${d.seq}`);
        b.addEventListener("click", async () => {
          if (!confirm(`Remove directive ${d.seq}?

${d.text}`))
            return;
          try {
            await removeGrimmDirective(S.id, d.seq);
          } catch (e) {
            toast(errMsg(e), true);
          }
        });
        li.append(b);
      }
      ol.append(li);
    }
  }
  function bindPanels() {
    $("#g-quota-refresh")?.addEventListener("click", async () => {
      const meta = $("#g-quota-meta");
      if (meta)
        meta.textContent = "Refreshing…";
      try {
        const rows = await sql(`SELECT to_jsonb(q) FROM grimm_quota q WHERE session_id = '${S.id}' ORDER BY eligible DESC, score DESC NULLS LAST, provider, model, login`);
        S.quota = rows.map((r) => r[0]);
        renderQuota();
      } catch (e) {
        toast(errMsg(e), true);
      }
    });
    $("#g-directive-form")?.addEventListener("submit", async (e) => {
      e.preventDefault();
      const box = $("#g-directive-input");
      if (!box)
        return;
      const v = box.value.trim();
      if (!v)
        return;
      try {
        await addGrimmDirective(S.id, v);
        box.value = "";
      } catch (err) {
        toast(errMsg(err), true);
      }
    });
  }

  // internal/web/ts/grimm/push.ts
  var pushState = {
    subId: (() => {
      try {
        return localStorage.getItem("intelligence.pushSubId") || "";
      } catch {
        return "";
      }
    })(),
    timer: null,
    bound: false
  };
  function getDeviceID() {
    try {
      let id = localStorage.getItem("intelligence.deviceId");
      if (!id) {
        id = crypto?.randomUUID ? crypto.randomUUID() : "dev-" + Math.random().toString(36).slice(2) + Date.now().toString(36);
        localStorage.setItem("intelligence.deviceId", id);
      }
      return id;
    } catch {
      return "";
    }
  }
  function isIOSPhone() {
    const ua = typeof navigator !== "undefined" && navigator.userAgent || "";
    return /iPhone|iPod/i.test(ua);
  }
  function isStandalonePWA() {
    try {
      return typeof window !== "undefined" && !!window.matchMedia && window.matchMedia("(display-mode: standalone)").matches || typeof navigator !== "undefined" && navigator.standalone === true;
    } catch {
      return false;
    }
  }
  function isPhoneClient() {
    const ua = typeof navigator !== "undefined" && navigator.userAgent || "";
    if (/iPad/i.test(ua))
      return false;
    if (/iPhone|iPod/i.test(ua))
      return true;
    if (/Android/i.test(ua) && /Mobile/i.test(ua))
      return true;
    if (isStandalonePWA() && typeof window !== "undefined" && window.innerWidth <= 640)
      return true;
    return false;
  }
  function b64ToBytes(str) {
    const pad = "=".repeat((4 - str.length % 4) % 4);
    const bin = atob((str + pad).replace(/-/g, "+").replace(/_/g, "/"));
    const bytes = new Uint8Array(new ArrayBuffer(bin.length));
    for (let i = 0;i < bin.length; i++)
      bytes[i] = bin.charCodeAt(i);
    return bytes;
  }
  function sendPresence(visible, focused, keepalive) {
    if (!S.id || !pushState.subId)
      return;
    sendGrimmPresence(S.id, { subscriptionId: pushState.subId, visible: !!visible, focused: !!focused }, !!keepalive).catch(() => {});
  }
  function startPresenceHeartbeat() {
    if (!S.id || !pushState.subId)
      return;
    if (pushState.timer)
      clearInterval(pushState.timer);
    const report = (keepalive) => {
      const vis = document.visibilityState === "visible";
      sendPresence(vis, vis && document.hasFocus(), keepalive);
    };
    report(false);
    pushState.timer = setInterval(() => {
      if (document.visibilityState === "visible")
        report(false);
    }, 15000);
    if (!pushState.bound) {
      pushState.bound = true;
      document.addEventListener("visibilitychange", () => report(document.visibilityState !== "visible"));
      window.addEventListener("focus", () => report(false));
      window.addEventListener("blur", () => report(false));
      window.addEventListener("pagehide", () => sendPresence(false, false, true));
    }
  }
  async function syncPushSubscription(sub) {
    if (!sub)
      return "";
    const payload = sub.toJSON();
    if (!payload || !payload.endpoint || !payload.keys)
      return "";
    try {
      const data = await savePushSubscription({
        endpoint: payload.endpoint,
        keys: { p256dh: payload.keys.p256dh || "", auth: payload.keys.auth || "" }
      });
      if (data && data.id) {
        pushState.subId = data.id;
        try {
          localStorage.setItem("intelligence.pushSubId", data.id);
        } catch {}
        startPresenceHeartbeat();
        return data.id;
      }
    } catch {}
    return "";
  }
  function renderPhonePushPrompt(mode, vapidKey) {
    const center = $("#g-center");
    if (!center)
      return;
    let banner = $("#g-push-prompt");
    if (!banner) {
      banner = el("div", "g-push-prompt");
      banner.id = "g-push-prompt";
      center.prepend(banner);
    }
    banner.hidden = false;
    if (mode === "ios-a2hs") {
      banner.innerHTML = `<div class="g-push-prompt-text"><strong>Get notified when Grimm replies</strong><span>On iPhone, tap Share → <b>Add to Home Screen</b> first, then open Intelligence from your Home Screen to enable notifications.</span></div><div class="g-push-prompt-actions"><button type="button" class="btn sm ghost" id="g-push-dismiss">Dismiss</button></div>`;
    } else {
      banner.innerHTML = `<div class="g-push-prompt-text"><strong>Get notified when Grimm replies</strong><span>Notify this phone when Grimm finishes a reply or needs your approval for chats you start here.</span></div><div class="g-push-prompt-actions"><button type="button" class="btn sm primary" id="g-push-enable">Enable notifications</button><button type="button" class="btn sm ghost" id="g-push-dismiss">Dismiss</button></div>`;
    }
    $("#g-push-dismiss", banner)?.addEventListener("click", () => {
      if (banner)
        banner.hidden = true;
      try {
        sessionStorage.setItem("intelligence.pushPromptDismissed", "1");
      } catch {}
    });
    const enableBtn = $("#g-push-enable", banner);
    if (enableBtn) {
      enableBtn.addEventListener("click", async () => {
        enableBtn.disabled = true;
        enableBtn.textContent = "Enabling…";
        try {
          const perm = await Notification.requestPermission();
          if (perm !== "granted") {
            enableBtn.disabled = false;
            enableBtn.textContent = "Enable notifications";
            toast("Notification permission was not granted.", true);
            return;
          }
          const reg = await navigator.serviceWorker.register("/sw.js", { scope: "/" });
          await navigator.serviceWorker.ready;
          const sub = await reg.pushManager.subscribe({ userVisibleOnly: true, applicationServerKey: b64ToBytes(vapidKey) });
          const id = await syncPushSubscription(sub);
          if (!id)
            throw new Error("Could not save push subscription.");
          if (banner)
            banner.hidden = true;
          toast("Notifications enabled for this phone.");
        } catch (err) {
          enableBtn.disabled = false;
          enableBtn.textContent = "Enable notifications";
          toast("Could not enable notifications: " + errMsg(err), true);
        }
      });
    }
  }
  function isAndroidNativeApp() {
    const ua = typeof navigator !== "undefined" && navigator.userAgent || "";
    return /IntelligenceAndroid\//i.test(ua);
  }
  async function initGrimmPush() {
    if (!root || !S.id || typeof navigator === "undefined" || typeof window === "undefined")
      return;
    if (isAndroidNativeApp())
      return;
    const vapidKey = root.dataset?.vapid || "";
    const phoneNotifyOn = root.dataset?.phoneNotify !== "false";
    const dismissed = (() => {
      try {
        return sessionStorage.getItem("intelligence.pushPromptDismissed") === "1";
      } catch {
        return false;
      }
    })();
    if ("serviceWorker" in navigator && "PushManager" in window && vapidKey) {
      try {
        const reg = await navigator.serviceWorker.register("/sw.js", { scope: "/" });
        await navigator.serviceWorker.ready;
        const existing = await reg.pushManager.getSubscription();
        if (existing) {
          await syncPushSubscription(existing);
          return;
        }
        if (isPhoneClient() && phoneNotifyOn && !dismissed && "Notification" in window && Notification.permission !== "denied") {
          renderPhonePushPrompt("enable", vapidKey);
        }
        return;
      } catch {}
    }
    if (isPhoneClient() && isIOSPhone() && !isStandalonePWA() && vapidKey && phoneNotifyOn && !dismissed) {
      renderPhonePushPrompt("ios-a2hs", vapidKey);
    }
  }

  // internal/web/ts/grimm/fileviewer.ts
  var fileReqSeq = 0;
  var fileBlobURLs = [];
  function revokeFileBlobURLs() {
    for (const u of fileBlobURLs) {
      try {
        URL.revokeObjectURL(u);
      } catch (_) {}
    }
    fileBlobURLs = [];
  }
  function closeFileViewer() {
    fileReqSeq++;
    revokeFileBlobURLs();
    $("#g-file-modal")?.remove();
  }
  function fileResultToBytes(res) {
    if (res.encoding === "base64") {
      const bin = atob(res.content || "");
      const out = new Uint8Array(new ArrayBuffer(bin.length));
      for (let i = 0;i < bin.length; i++)
        out[i] = bin.charCodeAt(i);
      return out;
    }
    const encoded = new TextEncoder().encode(res.content || "");
    const out = new Uint8Array(new ArrayBuffer(encoded.byteLength));
    out.set(encoded);
    return out;
  }
  function makeFileBlobURL(bytes, type) {
    const u = URL.createObjectURL(new Blob([bytes], { type }));
    fileBlobURLs.push(u);
    return u;
  }
  async function pollReadFileCommand(cmdID, seq, modal) {
    const deadline = Date.now() + 15000;
    while (Date.now() < deadline) {
      if (seq !== fileReqSeq || !document.body.contains(modal))
        return null;
      const rows = await sql(`SELECT status, result, error FROM commands WHERE id = '${cmdID}'`);
      if (seq !== fileReqSeq || !document.body.contains(modal))
        return null;
      const firstRow = rows[0] || [];
      const status = firstRow[0];
      const result = firstRow[1];
      const cmdErr = firstRow[2];
      if (status === "succeeded")
        return result || {};
      if (status === "failed" || status === "expired") {
        const msg = String(cmdErr || status).trim();
        if (/unknown command kind/i.test(msg))
          throw new Error("this host needs an updated intelligence agent to open files");
        throw new Error(msg || "could not read file");
      }
      await new Promise((r) => setTimeout(r, 150));
    }
    throw new Error(`timed out waiting for ${S.session.host || "the host"} to read the file`);
  }
  async function openFileViewer(filePath, hash) {
    closeFileViewer();
    const seq = fileReqSeq;
    const name = filePath.split("/").pop() || filePath;
    const modal = el("div", "g-file-modal", `
    <div class="g-file-dialog" role="dialog" aria-modal="true" aria-label="${esc(name)}">
      <div class="g-file-head">
        <div class="g-file-title">
          <div class="g-file-name">${esc(name)}</div>
          <div class="g-file-path" title="${esc(filePath)}">${esc(filePath)}</div>
        </div>
        <div class="g-file-tools">
          <span class="g-file-meta" id="g-file-meta"></span>
          <button type="button" class="btn sm ghost" id="g-file-toggle" hidden>Raw</button>
          <button type="button" class="btn sm ghost" id="g-file-copy" title="Copy full path">Copy path</button>
          <a class="btn sm ghost" id="g-file-raw" target="_blank" rel="noopener noreferrer" hidden>Open raw</a>
          <a class="btn sm ghost" id="g-file-dl" download="${esc(name)}" hidden>Download</a>
          <button type="button" class="g-icon" id="g-file-close" aria-label="Close file viewer" title="Close (Esc)">×</button>
        </div>
      </div>
      <div class="g-file-body" id="g-file-body"><p class="muted">Loading ${esc(name)}…</p></div>
    </div>`);
    modal.id = "g-file-modal";
    modal.addEventListener("click", (e) => {
      if (e.target === modal)
        closeFileViewer();
    });
    $("#g-file-close", modal)?.addEventListener("click", closeFileViewer);
    $("#g-file-copy", modal)?.addEventListener("click", async () => {
      try {
        await navigator.clipboard.writeText(filePath);
        toast("Copied file path.");
      } catch (_) {
        toast("Could not copy path.", true);
      }
    });
    document.body.append(modal);
    $("#g-file-close", modal)?.focus();
    const body = $("#g-file-body", modal);
    const meta = $("#g-file-meta", modal);
    const toggle = $("#g-file-toggle", modal);
    const rawLink = $("#g-file-raw", modal);
    const dlLink = $("#g-file-dl", modal);
    if (!body)
      return;
    try {
      const req = await requestGrimmReadFile(S.id, filePath);
      if (seq !== fileReqSeq || !document.body.contains(modal))
        return;
      const cmdId = typeof req.commandId === "string" ? req.commandId : "";
      if (!cmdId || !/^[0-9a-f-]{36}$/.test(cmdId))
        throw new Error("unexpected response from server");
      const res = await pollReadFileCommand(cmdId, seq, modal);
      if (!res || seq !== fileReqSeq || !document.body.contains(modal))
        return;
      const fileName = typeof req.name === "string" && req.name || name;
      if (meta)
        meta.textContent = formatBytes(res.size);
      const mt = String(res.mediaType || "").toLowerCase();
      const isMD = mt.startsWith("text/markdown") || /\.(md|markdown|mdx)$/i.test(fileName);
      const isRasterImg = /^image\/(png|jpeg|gif|webp)\b/.test(mt) && res.encoding === "base64";
      const range = parseLineRange(hash);
      const bytes = fileResultToBytes(res);
      const rawURL = makeFileBlobURL(bytes, safeRawBlobType(res.mediaType));
      const dlURL = makeFileBlobURL(bytes, "application/octet-stream");
      if (rawLink) {
        rawLink.href = rawURL;
        rawLink.hidden = false;
      }
      if (dlLink) {
        dlLink.href = dlURL;
        dlLink.download = fileName;
        dlLink.hidden = false;
      }
      if (isRasterImg) {
        const img = el("img", "g-file-img");
        img.src = rawURL;
        img.alt = fileName;
        body.innerHTML = "";
        body.append(img);
      } else if (res.encoding === "utf-8") {
        if (isMD && toggle) {
          let showRaw = !!range;
          const draw = () => {
            toggle.textContent = showRaw ? "Rendered" : "Raw";
            body.innerHTML = showRaw ? renderCodeLines(res.content, range) : `<div class="g-md g-file-md">${md(res.content, knownNames())}</div>`;
          };
          toggle.hidden = false;
          toggle.addEventListener("click", () => {
            showRaw = !showRaw;
            draw();
          });
          draw();
        } else {
          body.innerHTML = renderCodeLines(res.content, range);
        }
        if (range) {
          const target = body.querySelector(`.g-fline[data-line="${range.start}"]`);
          if (target)
            target.scrollIntoView({ block: "center" });
        }
      } else {
        body.innerHTML = `<div class="g-file-binary"><p>Binary file (${esc(res.mediaType || "application/octet-stream")}, ${esc(formatBytes(res.size))}).</p><p><a class="btn sm primary" href="${esc(dlURL)}" download="${esc(fileName)}">Download ${esc(fileName)}</a> <a class="btn sm ghost" href="${esc(rawURL)}" target="_blank" rel="noopener noreferrer">Open in new tab</a></p></div>`;
      }
    } catch (err) {
      if (seq !== fileReqSeq || !document.body.contains(modal))
        return;
      body.innerHTML = `<div class="g-file-err" role="alert"><p><b>Could not open file:</b> ${esc(errMsg(err))}</p><p class="muted small"><code>${esc(filePath)}</code></p></div>`;
    }
  }

  // internal/web/ts/grimm/composer.ts
  var MAX_ATTACHMENTS = 8;
  var MAX_FILE_BYTES = 4 * 1024 * 1024;
  var MAX_TOTAL_BYTES = 8 * 1024 * 1024;
  var drafts = [];
  var checking = 0;
  var sending = false;
  var nextClientId = 0;
  function isSending() {
    return sending;
  }
  function draftStorageKey() {
    return S.id ? `grimm:draft:${S.id}` : "";
  }
  function saveTextDraft(val) {
    try {
      const k = draftStorageKey();
      if (!k)
        return;
      if (val)
        sessionStorage.setItem(k, val);
      else
        sessionStorage.removeItem(k);
    } catch (_) {}
  }
  function loadTextDraft() {
    try {
      const k = draftStorageKey();
      return k ? sessionStorage.getItem(k) || "" : "";
    } catch (_) {
      return "";
    }
  }
  function attachStatus(msg, isError) {
    const s = $("#g-attach-status");
    if (!s)
      return;
    s.textContent = msg || "";
    s.classList.toggle("is-error", !!isError);
  }
  function showAttachCount() {
    const n = drafts.length;
    if (!n) {
      attachStatus("");
      return;
    }
    const noun = drafts.every((d) => d.isImage) ? n === 1 ? "image" : "images" : n === 1 ? "file" : "files";
    attachStatus(`${n} ${noun} ready · ${MAX_ATTACHMENTS} max per message`);
  }
  function fileBadge(name) {
    const dot = name.lastIndexOf(".");
    const ext = dot > 0 ? name.slice(dot + 1).replace(/[^a-zA-Z0-9]/g, "").toUpperCase().slice(0, 4) : "";
    return ext || "FILE";
  }
  function fileLabel(file, detectedType) {
    const raw = (file.name || "").trim();
    if (raw)
      return raw;
    const extMap = { "image/png": "png", "image/jpeg": "jpg", "image/gif": "gif", "image/webp": "webp" };
    const ext = extMap[detectedType || file.type];
    return ext ? `pasted-image.${ext}` : "pasted-file";
  }
  async function detectImageType(file) {
    try {
      const header = new Uint8Array(await file.slice(0, 12).arrayBuffer());
      const at = (off, ...bytes) => bytes.every((b, i) => header[off + i] === b);
      if (at(0, 137, 80, 78, 71, 13, 10, 26, 10))
        return "image/png";
      if (at(0, 255, 216, 255))
        return "image/jpeg";
      if (at(0, 71, 73, 70, 56) && (header[4] === 55 || header[4] === 57) && header[5] === 97)
        return "image/gif";
      if (at(0, 82, 73, 70, 70) && at(8, 87, 69, 66, 80))
        return "image/webp";
    } catch (_) {}
    return "";
  }
  function renderDrafts() {
    const list = $("#g-attach-drafts");
    if (!list)
      return;
    list.hidden = !drafts.length;
    list.replaceChildren();
    drafts.forEach((d, i) => {
      const li = el("li", "g-attach-draft");
      li.title = d.name;
      if (d.isImage && d.preview) {
        const img = el("img");
        img.src = d.preview;
        img.alt = d.name;
        li.append(img);
      } else {
        const box = el("div", "g-attach-draft-file", `<b>${esc(fileBadge(d.name))}</b><span>${esc(d.name)}</span>`);
        li.append(box);
      }
      const rm = el("button", "g-draft-remove", "×");
      rm.type = "button";
      rm.disabled = sending;
      rm.setAttribute("aria-label", `Remove ${d.name}`);
      rm.addEventListener("click", () => {
        if (sending)
          return;
        if (d.preview)
          URL.revokeObjectURL(d.preview);
        drafts.splice(i, 1);
        renderDrafts();
        showAttachCount();
        const buttons = $$(".g-draft-remove", list);
        (buttons[Math.min(i, buttons.length - 1)] || $("#g-attach-btn"))?.focus();
      });
      li.append(rm);
      list.append(li);
    });
    syncComposerState();
  }
  async function addFiles(fileList) {
    const incoming = Array.from(fileList || []);
    if (sending || !incoming.length)
      return;
    checking++;
    const sendBtn = $("#g-send");
    if (sendBtn)
      sendBtn.disabled = true;
    const errors = new Set;
    try {
      for (const file of incoming) {
        if (drafts.length >= MAX_ATTACHMENTS) {
          errors.add(`Attach at most ${MAX_ATTACHMENTS} files per message.`);
          break;
        }
        if (!file.size || file.size > MAX_FILE_BYTES) {
          errors.add("Files must be nonempty and 4 MiB or smaller.");
          continue;
        }
        const total = drafts.reduce((sum, d) => sum + d.file.size, 0);
        if (total + file.size > MAX_TOTAL_BYTES) {
          errors.add("Total attachments must be 8 MiB or smaller.");
          continue;
        }
        const imgType = await detectImageType(file);
        const isImage = !!imgType;
        const name = fileLabel(file, imgType);
        const preview = isImage ? URL.createObjectURL(file.type === imgType ? file : file.slice(0, file.size, imgType)) : "";
        drafts.push({ file, name, isImage, preview, reference: null });
      }
      renderDrafts();
      if (errors.size)
        attachStatus(`${drafts.length} ready. ${[...errors].join(" ")}`, true);
      else
        showAttachCount();
    } finally {
      if (sendBtn)
        sendBtn.disabled = --checking > 0;
      else
        checking--;
    }
  }
  function readFileBase64(file) {
    return new Promise((resolve, reject) => {
      const reader = new FileReader;
      reader.onerror = () => reject(new Error("Could not read file."));
      reader.onload = () => resolve(String(reader.result || "").split(",")[1] || "");
      reader.readAsDataURL(file);
    });
  }
  async function uploadDrafts(rawText, list) {
    if (!list.length)
      return rawText;
    const todo = list.filter((d) => !d.reference);
    if (todo.length) {
      attachStatus(todo.length === 1 ? `Uploading ${todo[0]?.isImage ? "image" : "file"}…` : `Uploading ${todo.length} files…`);
      await Promise.all(todo.map(async (d) => {
        const data = await readFileBase64(d.file);
        const res = await uploadAttachment({ name: d.name, data }, { redirectOnUnauthorized: true });
        d.reference = res.reference || "";
      }));
    }
    const heading = list.every((d) => d.isImage) ? "Attached images:" : "Attached files:";
    return (rawText ? rawText + `

` : "") + heading + `
` + list.map((d) => d.reference).join(`
`);
  }
  function setSending(active) {
    sending = active;
    const sendBtn = $("#g-send");
    if (sendBtn)
      sendBtn.disabled = active || checking > 0;
    const attachBtn = $("#g-attach-btn");
    if (attachBtn)
      attachBtn.disabled = active;
    const mic = $("#dictate");
    if (mic)
      mic.disabled = active;
    const input = $("#g-input");
    if (input)
      input.readOnly = active;
    const draftsList = $("#g-attach-drafts");
    if (draftsList)
      $$(".g-draft-remove", draftsList).forEach((b) => {
        b.disabled = active;
      });
  }
  function syncComposerState() {
    const composer = $("#g-composer");
    const input = $("#g-input");
    if (!composer || !input)
      return;
    const has = input.value.trim().length > 0 || drafts.length > 0;
    composer.classList.toggle("has-draft", has);
  }
  function autosize() {
    const t = $("#g-input");
    if (!t)
      return;
    t.style.height = "auto";
    t.style.height = Math.min(216, t.scrollHeight) + "px";
    syncComposerState();
  }
  function dropOptimistic(cid) {
    if (!cid)
      return;
    S.optimistic.delete(cid);
    S.items.delete(cid);
    const idx = S.order.indexOf(cid);
    if (idx >= 0)
      S.order.splice(idx, 1);
    const oldNode = S.nodes.get(cid);
    if (oldNode) {
      oldNode.remove();
      S.nodes.delete(cid);
    }
    const emptyEl = $("#g-empty");
    if (emptyEl)
      emptyEl.hidden = S.items.size > 0;
  }
  function addOptimistic(raw) {
    const cid = `pending-${++nextClientId}`;
    const item = { item_id: cid, at: new Date().toISOString(), kind: "human", sender: "human", body: raw, data: { clientId: cid }, delivered_at: null };
    S.optimistic.set(cid, item);
    if (S.session.manager_state !== "working" && S.session.manager_state !== "starting")
      S.optimisticWorking = true;
    upsertItems([item], false);
    renderSession();
    return cid;
  }
  function reconcileSentMessage(clientId, res, text) {
    const messageId = res && res.messageId ? res.messageId : undefined;
    if (!clientId || !S.optimistic.has(clientId) || !messageId)
      return;
    if (S.items.has("m" + messageId))
      reconcileOptimistic([{ kind: "human", item_id: "m" + messageId, body: text }]);
    else {
      const pending = S.optimistic.get(clientId);
      if (pending)
        pending.messageId = messageId;
    }
  }
  async function send() {
    const input = $("#g-input");
    if (!input)
      return;
    const raw = input.value.trim();
    if (sending || checking || !raw && !drafts.length)
      return;
    const refocus = document.activeElement === input || document.activeElement === $("#g-send");
    const sentDrafts = drafts.slice();
    const isLocalCmd = !sentDrafts.length && (raw.startsWith("/") || raw.startsWith("@"));
    if (S.detached)
      await jumpToLatest();
    input.value = "";
    saveTextDraft("");
    autosize();
    const clientId = isLocalCmd ? "" : addOptimistic(raw);
    if (sentDrafts.length) {
      drafts.length = 0;
      renderDrafts();
    }
    setSending(true);
    try {
      const text = await uploadDrafts(raw, sentDrafts);
      if (sentDrafts.length)
        attachStatus("Sending message…");
      const res = await postGrimmMessage(S.id, {
        text,
        deviceId: getDeviceID(),
        subscriptionId: pushState.subId || "",
        isPhone: isPhoneClient()
      });
      reconcileSentMessage(clientId, res, text);
      for (const d of sentDrafts)
        if (d.preview)
          URL.revokeObjectURL(d.preview);
      attachStatus("");
      scrollBottom(true);
    } catch (e) {
      dropOptimistic(clientId);
      S.optimisticWorking = false;
      renderSession();
      if (!input.value) {
        input.value = raw;
        saveTextDraft(raw);
        autosize();
      }
      if (sentDrafts.length) {
        drafts.push(...sentDrafts);
        renderDrafts();
        attachStatus(errMsg(e), true);
      } else
        toast(errMsg(e), true);
    } finally {
      setSending(false);
      if (refocus && (document.activeElement === document.body || document.activeElement === input))
        input.focus();
    }
  }
  function bindComposer(composer, input, picker) {
    const saved = loadTextDraft();
    if (saved) {
      input.value = saved;
      autosize();
    }
    composer.addEventListener("submit", (e) => {
      e.preventDefault();
      send();
    });
    input.addEventListener("keydown", (e) => {
      if (e.key === "Enter" && !e.shiftKey && !e.isComposing && !matchMedia("(pointer: coarse)").matches) {
        e.preventDefault();
        send();
      }
    });
    input.addEventListener("input", () => {
      autosize();
      saveTextDraft(input.value);
    });
    $("#g-attach-btn")?.addEventListener("click", () => {
      if (!sending)
        picker.click();
    });
    picker.addEventListener("change", () => {
      addFiles(picker.files);
      picker.value = "";
    });
    composer.addEventListener("paste", (e) => {
      const cb = e.clipboardData;
      if (!cb)
        return;
      let files = Array.from(cb.items || []).filter((it) => it.kind === "file").map((it) => it.getAsFile()).filter((f) => Boolean(f));
      if (!files.length && cb.files && cb.files.length)
        files = Array.from(cb.files);
      if (!files.length)
        return;
      e.preventDefault();
      addFiles(files);
    });
    let dragDepth = 0;
    composer.addEventListener("dragenter", (e) => {
      const dt = e.dataTransfer;
      if (!dt?.types.includes("Files"))
        return;
      e.preventDefault();
      dragDepth++;
      if (!sending)
        composer.classList.add("is-dragging");
    });
    composer.addEventListener("dragover", (e) => {
      const dt = e.dataTransfer;
      if (!dt?.types.includes("Files"))
        return;
      e.preventDefault();
      dt.dropEffect = sending ? "none" : "copy";
    });
    composer.addEventListener("dragleave", () => {
      dragDepth = Math.max(0, dragDepth - 1);
      if (!dragDepth)
        composer.classList.remove("is-dragging");
    });
    composer.addEventListener("drop", (e) => {
      const dt = e.dataTransfer;
      if (!dt?.types.includes("Files"))
        return;
      e.preventDefault();
      dragDepth = 0;
      composer.classList.remove("is-dragging");
      addFiles(dt.files);
    });
    window.addEventListener("pagehide", () => {
      for (const d of drafts)
        if (d.preview)
          URL.revokeObjectURL(d.preview);
      revokeFileBlobURLs();
    });
    $("#g-stop")?.addEventListener("click", async () => {
      try {
        await interruptGrimmManager(S.id);
      } catch (e) {
        toast(errMsg(e), true);
      }
    });
    $("#g-suggest")?.addEventListener("click", (e) => {
      const target = e.target;
      const b = target && typeof target.closest === "function" ? target.closest("button") : null;
      if (b && !sending) {
        input.value = b.textContent || "";
        saveTextDraft(input.value);
        autosize();
        input.focus();
      }
    });
  }

  // internal/web/ts/grimm/hosts.ts
  var STATES = new Set(["ok", "near", "full", "unavailable"]);
  var NO_LIMITS = { cpu_pct: 0, mem_pct: 0, mem_peak_pct: 0, load_per_cpu: 0 };
  function num(v) {
    return typeof v === "number" && Number.isFinite(v) ? v : null;
  }
  function pct(v) {
    return v === null ? "–" : `${Math.round(v)}%`;
  }
  function gb(bytes) {
    const b = num(bytes);
    if (b === null || b < 0)
      return "–";
    if (b >= 1024 ** 4)
      return `${(b / 1024 ** 4).toFixed(2)} TB`;
    if (b >= 1024 ** 3)
      return `${(b / 1024 ** 3).toFixed(1)} GB`;
    if (b >= 1024 ** 2)
      return `${Math.round(b / 1024 ** 2)} MB`;
    return `${Math.round(b / 1024)} KB`;
  }
  function stateOf(h) {
    return STATES.has(h.admission_state) ? h.admission_state : "ok";
  }
  function flagsOf(h) {
    return Array.isArray(h.admission_flags) ? h.admission_flags : [];
  }
  function ageText(iso, now = Date.now()) {
    if (!iso)
      return "no reading";
    const t = Date.parse(iso);
    if (!Number.isFinite(t))
      return "no reading";
    const s = Math.max(0, Math.floor((now - t) / 1000));
    if (s < 60)
      return `${s}s ago`;
    if (s < 3600)
      return `${Math.floor(s / 60)}m ago`;
    if (s < 86400)
      return `${Math.floor(s / 3600)}h ago`;
    return `${Math.floor(s / 86400)}d ago`;
  }
  function unavailableWhy(h) {
    const flags = flagsOf(h);
    if (!h.available) {
      const a = h.availability && h.availability !== "available" ? h.availability : "offline";
      if (a === "away")
        return `${h.host} is away: it is not reporting and runs wait for it to return`;
      if (a === "returning")
        return `${h.host} is returning: it reports again but is not yet taking new work`;
      return `${h.host} is offline`;
    }
    if (flags.includes("stale"))
      return `${h.host} has not reported resources since ${ageText(h.minute)}`;
    return "";
  }
  function unavailableWord(h) {
    if (!h.available)
      return h.availability && h.availability !== "available" ? h.availability : "offline";
    if (flagsOf(h).includes("stale"))
      return "stale";
    return "unavailable";
  }
  function metric(name, label, flags) {
    return `<span class="g-hchip-m${flags.includes(name) ? " is-flag" : ""}" data-metric="${name}">${esc(label)}</span>`;
  }
  function chipHTML2(h) {
    const state = stateOf(h);
    const flags = flagsOf(h);
    const mgr = h.is_manager ? `<span class="g-hchip-mgr" title="Grimm's manager runs here">mgr</span>` : "";
    let line2;
    if (state === "unavailable") {
      line2 = `<span class="g-hchip-m is-flag">${esc(unavailableWord(h))}</span>`;
    } else if (!h.has_reading) {
      line2 = `<span class="g-hchip-m">no reading</span>`;
    } else {
      const parts = [
        metric("cpu", `CPU ${pct(num(h.cpu_avg_pct))}`, flags),
        metric("mem", `MEM ${pct(num(h.mem_used_pct))}`, flags)
      ];
      const ld = num(h.load1_per_cpu);
      if (ld !== null && ld >= 1)
        parts.push(metric("load", `LD ${ld.toFixed(1)}`, flags));
      parts.push(`<span class="g-hchip-m" title="Workflow runs running on ${esc(h.host)}">${h.running_runs || 0}▶</span>`);
      line2 = parts.join(`<span class="g-hchip-sep" aria-hidden="true">·</span>`);
    }
    const q = h.queued_runs > 0 ? `<span class="g-hchip-q" title="${h.queued_runs} queued">Q${h.queued_runs}</span>` : "";
    return `<button type="button" class="g-hchip" data-host="${esc(h.host)}" data-state="${state}" aria-haspopup="dialog" aria-controls="g-host-sheet" aria-expanded="false" title="${esc(h.host)}: tap for details">` + `<span class="g-hchip-l1"><span class="g-hdot" data-state="${state}" aria-hidden="true"></span><span class="g-hchip-name">${esc(h.host)}</span>${mgr}</span>` + `<span class="g-hchip-l2">${line2}${q}</span></button>`;
  }
  function tileLevel(name, value, limit, flags) {
    if (!flags.includes(name))
      return "ok";
    return limit > 0 && value !== null && value >= limit ? "full" : "near";
  }
  function bar(fillPct, tickPct, tickTitle) {
    const w = Math.max(0, Math.min(100, fillPct ?? 0));
    const tick = tickPct !== null && tickPct > 0 ? `<b class="g-hs-tick" style="left:${Math.round(Math.min(100, tickPct))}%" title="${esc(tickTitle)}"></b>` : "";
    return `<span class="g-hs-bar"><i style="width:${w.toFixed(0)}%"></i>${tick}</span>`;
  }
  function plural(n, one, many = one + "s") {
    return `${n} ${n === 1 ? one : many}`;
  }
  function agePillText(h, now) {
    const age = h.has_reading ? ageText(h.minute, now) : "no reading";
    return stateOf(h) === "unavailable" ? `${unavailableWord(h)} · ${age}` : age;
  }
  function summaryHTML(h, limits, now) {
    const state = stateOf(h);
    const flags = flagsOf(h);
    const href = `/resources#${encodeURIComponent(h.host)}`;
    const agePill = `<span class="g-hs-pill g-hs-age" data-state="${state === "unavailable" ? "unavailable" : "ok"}">${esc(agePillText(h, now))}</span>`;
    const head = `<div class="g-hs-head">` + `<div class="g-hs-title"><span class="g-hdot" data-state="${state}" aria-hidden="true"></span><strong id="g-hs-name">${esc(h.host)}</strong>` + `${h.is_manager ? `<span class="g-hs-pill g-hs-mgr">Manager host</span>` : ""}${agePill}</div>` + `<div class="g-hs-actions"><a class="g-hs-link" href="${href}">Full charts →</a>` + `<button type="button" class="g-icon g-hs-close" aria-label="Close host details" title="Close (Esc)">×</button></div></div>`;
    let banner = "";
    if (state === "unavailable") {
      banner = unavailableWhy(h) || h.queue_head_reason;
    } else if (state === "full") {
      banner = h.queue_head_reason || "At its admission limits: new runs queue until it frees up.";
    }
    const bannerHTML = banner ? `<p class="g-hs-banner" data-state="${state}" role="status">${esc(banner)}</p>` : "";
    const cpu = num(h.cpu_avg_pct);
    const cpuMax = num(h.cpu_max_pct);
    const mem = num(h.mem_used_pct);
    const ld = num(h.load1_per_cpu);
    const memUsed = Math.max(0, (h.mem_total || 0) - (h.mem_available_min || 0));
    const loadScale = limits.load_per_cpu > 0 ? limits.load_per_cpu * 2 : 2;
    const loads = [num(h.load1), num(h.load5), num(h.load15)].map((v) => v === null ? "–" : v.toFixed(1)).join(" / ");
    const tiles = `<div class="g-hs-tiles">` + `<div class="g-hs-tile" data-tile="cpu" data-level="${tileLevel("cpu", cpu, limits.cpu_pct, flags)}">` + `<div class="g-hs-k">CPU${h.cpus ? ` <span>${h.cpus} cores</span>` : ""}</div>` + `<div class="g-hs-v">${pct(cpu)} <span>avg · ${pct(cpuMax)} peak</span></div>` + bar(cpu, limits.cpu_pct || null, `queues at ${limits.cpu_pct}%`) + `</div>` + `<div class="g-hs-tile" data-tile="mem" data-level="${tileLevel("mem", mem, limits.mem_pct, flags)}">` + `<div class="g-hs-k">Memory</div>` + `<div class="g-hs-v">${pct(mem)} <span>${esc(gb(memUsed))} / ${esc(gb(h.mem_total || 0))}</span></div>` + bar(mem, limits.mem_pct || null, `queues at ${limits.mem_pct}%`) + `</div>` + `<div class="g-hs-tile" data-tile="load" data-level="${tileLevel("load", ld, limits.load_per_cpu, flags)}">` + `<div class="g-hs-k">Load <span>1 / 5 / 15m</span></div>` + `<div class="g-hs-v">${ld === null ? "–" : ld.toFixed(2)}<span>/CPU · ${esc(loads)}</span></div>` + bar(ld === null ? null : ld / loadScale * 100, limits.load_per_cpu > 0 ? 50 : null, `queues at ${limits.load_per_cpu}/CPU`) + `</div>` + `<div class="g-hs-tile" data-tile="runs" data-level="${h.queued_runs > 0 ? "full" : "ok"}">` + `<div class="g-hs-k">Runs &amp; queue</div>` + `<div class="g-hs-v g-hs-runs">${h.running_runs || 0} running · ${h.waiting_runs || 0} waiting · ${h.queued_runs || 0} queued</div>` + `<div class="g-hs-sub">this session: ${plural(h.session_workers || 0, "worker")}, ${plural(h.session_running_runs || 0, "run")}, ${h.session_pending_proposals || 0} pending</div></div>` + `</div>`;
    return head + bannerHTML + tiles;
  }
  function detailHTML(d, now) {
    const queued = Array.isArray(d.queued_list) ? d.queued_list : [];
    const fses = Array.isArray(d.filesystems) ? d.filesystems : [];
    const ooms = Array.isArray(d.recent_ooms) ? d.recent_ooms : [];
    const agents = Array.isArray(d.session_agents) ? d.session_agents : [];
    const out = [];
    if (queued.length) {
      out.push(`<section class="g-hs-sec g-hs-queued"><h3>Queued here</h3>` + queued.map((q) => `<div class="g-hs-row${q.is_session_run ? " is-session" : ""}"><span class="g-hs-pos">#${q.position}</span>` + `<span class="g-hs-qt"><b>${esc(q.title || q.run_id)}</b>${q.is_session_run ? ` <span class="g-hs-pill">this session</span>` : ""}` + `${q.queue_reason ? `<span class="g-hs-sub">${esc(q.queue_reason)}</span>` : ""}</span></div>`).join("") + `</section>`);
    }
    const psi = [["CPU", d.psi_cpu_some], ["Mem", d.psi_mem_some], ["I/O", d.psi_io_some]];
    const psiText = psi.map(([k, v]) => `${k} ${num(v) === null ? "–" : v.toFixed(1) + "%"}`).join(" · ");
    out.push(`<section class="g-hs-sec"><h3>Disk &amp; pressure</h3>` + (fses.length ? fses.map((f) => {
      const used = num(f.used_frac) !== null ? f.used_frac * 100 : f.total > 0 ? (f.total - f.available) / f.total * 100 : null;
      return `<div class="g-hs-row g-hs-fs"><span class="g-hs-mount" title="${esc(f.device || f.mount)}">${esc(f.mount)}${f.fs_type ? ` <i>${esc(f.fs_type)}</i>` : ""}</span>` + `<span class="g-hs-sub">${esc(gb(f.available))} free / ${esc(gb(f.total))}</span><b>${pct(used)}</b></div>`;
    }).join("") : `<div class="g-hs-sub">No filesystem data.</div>`) + `<div class="g-hs-row"><span>PSI</span><span class="g-hs-sub">${esc(psiText)}</span></div></section>`);
    out.push(ooms.length ? `<section class="g-hs-sec g-hs-oom"><h3>OOM kills (24h)</h3>` + ooms.map((o) => `<div class="g-hs-row"><span class="mono">${esc(o.comm || "process")} (${esc(o.pid)})</span><span class="g-hs-sub">${esc(gb(o.anon_rss))} · ${esc(ageText(o.at, now))}</span></div>`).join("") + `</section>` : `<section class="g-hs-sec g-hs-oom-ok"><span class="g-hs-sub">0 OOM kills in 24h</span></section>`);
    out.push(`<section class="g-hs-sec"><h3>This session's agents here <span>(15m)</span></h3>` + (agents.length ? agents.map((a) => `<div class="g-hs-row"><span><b>${esc(a.name)}</b> <span class="g-hs-pill">${esc(a.role)}</span></span>` + `<span class="g-hs-sub">${esc(gb(a.mem_max))} · ${Math.round(a.cpu_seconds || 0)} CPU-s${a.processes_max ? ` · ${a.processes_max}p` : ""}</span></div>`).join("") : `<div class="g-hs-sub">No agent readings in the last 15 minutes.</div>`) + `</section>`);
    return out.join("");
  }
  var mounted = null;
  function bindHosts(sessionId) {
    mounted = mountHosts({ sessionId });
  }
  function hostsUpdate(p) {
    if (mounted)
      mounted.update(p);
  }
  function hostsTick() {
    if (mounted)
      mounted.tick();
  }
  function mountHosts(opts) {
    const badge = $("#g-mgr-host");
    const strips = [$("#g-hosts-strip"), $("#g-fleet-hosts")].filter((x) => x !== null);
    const sheet = $("#g-host-sheet");
    let payload = null;
    let openHost = "";
    let opener = null;
    let detail = null;
    let detailFor = "";
    let detailErr = "";
    let loading = "";
    const hosts = () => payload && Array.isArray(payload.hosts) ? payload.hosts : [];
    const find = (name) => hosts().find((h) => h.host === name);
    function renderBadge() {
      if (!badge)
        return;
      const mgr = payload ? find(payload.manager_host) ?? hosts().find((h) => h.is_manager) : undefined;
      if (!mgr) {
        badge.hidden = true;
        badge.innerHTML = "";
        return;
      }
      const state = stateOf(mgr);
      badge.hidden = false;
      badge.dataset.state = state;
      badge.dataset.host = mgr.host;
      badge.setAttribute("aria-haspopup", "dialog");
      badge.setAttribute("aria-controls", "g-host-sheet");
      badge.setAttribute("aria-expanded", openHost === mgr.host ? "true" : "false");
      const metrics = state === "unavailable" ? unavailableWord(mgr) : mgr.has_reading ? `CPU ${pct(num(mgr.cpu_avg_pct))}, memory ${pct(num(mgr.mem_used_pct))}` : "no reading";
      badge.title = `Manager host ${mgr.host}: ${metrics}${mgr.queued_runs > 0 ? `, ${mgr.queued_runs} queued` : ""}. Tap for details.`;
      badge.setAttribute("aria-label", badge.title);
      badge.innerHTML = `<span class="g-hdot" data-state="${state}" aria-hidden="true"></span><span class="g-mh-name">${esc(mgr.host)}</span>` + (mgr.queued_runs > 0 ? `<sup class="g-mh-q">Q${mgr.queued_runs}</sup>` : "");
    }
    function renderStrip(strip) {
      const list = hosts();
      if (!list.length) {
        strip.hidden = true;
        strip.innerHTML = "";
        return;
      }
      const active = document.activeElement;
      const focused = active && strip.contains(active) ? active.dataset.host || "" : "";
      const head = strip.id === "g-hosts-strip" ? `<div class="g-panel-head"><h2>Hosts</h2><span class="muted small">${list.length}</span></div>` : "";
      strip.hidden = false;
      strip.innerHTML = head + `<div class="g-hosts-list">${list.map(chipHTML2).join("")}</div>`;
      for (const c of Array.from(strip.querySelectorAll(".g-hchip"))) {
        c.setAttribute("aria-expanded", c.dataset.host === openHost ? "true" : "false");
        if (focused && c.dataset.host === focused)
          c.focus();
      }
    }
    function renderSheet() {
      if (!sheet)
        return;
      const h = openHost ? find(openHost) : undefined;
      if (!h) {
        sheet.hidden = true;
        return;
      }
      const now = Date.now();
      const limits = payload && payload.limits || NO_LIMITS;
      let det;
      if (detail && detailFor === h.host)
        det = detailHTML(detail, now);
      else if (detailErr)
        det = `<p class="g-hs-sub">Could not load details: ${esc(detailErr)}</p>`;
      else
        det = `<p class="g-hs-sub">Loading details…</p>`;
      sheet.hidden = false;
      sheet.dataset.host = h.host;
      sheet.innerHTML = `<div class="g-hs-panel" role="dialog" aria-modal="false" aria-labelledby="g-hs-name">` + summaryHTML(h, limits, now) + `<div class="g-hs-detail">${det}</div></div>`;
    }
    function render() {
      renderBadge();
      strips.forEach(renderStrip);
      renderSheet();
    }
    async function loadDetail(name) {
      if (loading === name)
        return;
      loading = name;
      try {
        const r = await fetch(`/api/grimm/sessions/${encodeURIComponent(opts.sessionId)}/hosts/${encodeURIComponent(name)}`);
        const text = await r.text();
        const body = text ? JSON.parse(text) : null;
        if (!r.ok || !body)
          throw new Error(body && body.error || `HTTP ${r.status}`);
        if (openHost !== name)
          return;
        detail = body;
        detailFor = name;
        detailErr = "";
      } catch (e) {
        if (openHost !== name)
          return;
        detailErr = e instanceof Error ? e.message : String(e);
      } finally {
        if (loading === name)
          loading = "";
      }
      renderSheet();
    }
    function open(name, from) {
      if (!find(name))
        return;
      if (openHost !== name) {
        detail = null;
        detailFor = "";
        detailErr = "";
      }
      openHost = name;
      opener = from ?? null;
      render();
      const closeBtn = sheet ? sheet.querySelector(".g-hs-close") : null;
      if (closeBtn)
        closeBtn.focus();
      loadDetail(name);
    }
    function close() {
      if (!openHost)
        return;
      openHost = "";
      detail = null;
      detailFor = "";
      detailErr = "";
      render();
      if (opener && typeof opener.focus === "function")
        opener.focus();
      opener = null;
    }
    if (!badge && !strips.length && !sheet) {
      return { update: () => {}, tick: () => {}, open: () => {}, close: () => {} };
    }
    if (badge) {
      badge.addEventListener("click", (e) => {
        e.stopPropagation();
        const name = badge.dataset.host || "";
        if (openHost === name)
          close();
        else
          open(name, badge);
      });
    }
    for (const strip of strips) {
      strip.addEventListener("click", (e) => {
        const t = e.target;
        const chip = t && typeof t.closest === "function" ? t.closest(".g-hchip") : null;
        if (!chip || !chip.dataset.host)
          return;
        e.stopPropagation();
        if (openHost === chip.dataset.host)
          close();
        else
          open(chip.dataset.host, chip);
      });
    }
    if (sheet) {
      sheet.addEventListener("click", (e) => {
        const t = e.target;
        if (t === sheet) {
          close();
          return;
        }
        if (t && typeof t.closest === "function" && t.closest(".g-hs-close"))
          close();
      });
    }
    document.addEventListener("keydown", (e) => {
      if (e.key === "Escape" && openHost) {
        e.preventDefault();
        close();
      }
    });
    return {
      update(p) {
        const prev = openHost ? JSON.stringify(find(openHost) ?? null) : "";
        payload = p ?? null;
        if (openHost && !find(openHost)) {
          close();
          return;
        }
        render();
        if (openHost && prev !== JSON.stringify(find(openHost) ?? null))
          loadDetail(openHost);
      },
      tick() {
        const h = openHost ? find(openHost) : undefined;
        const pill = h && sheet ? sheet.querySelector(".g-hs-age") : null;
        if (h && pill)
          pill.textContent = agePillText(h, Date.now());
      },
      open,
      close
    };
  }

  // internal/web/ts/grimm/nowbar.ts
  var COLLAPSE_KEY = "grimm-now-collapsed";
  var N = { items: [], connection: null, needs: 0, streamDown: false, bound: false };
  var escMap2 = { "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" };
  function esc2(s) {
    return String(s ?? "").replace(/[&<>"']/g, (c) => escMap2[c] || c);
  }
  function shortElapsed(fromIso, nowMs) {
    if (!fromIso)
      return "";
    const s = Math.max(0, Math.floor((nowMs - new Date(fromIso).getTime()) / 1000));
    if (s < 60)
      return `${s}s`;
    const m = Math.floor(s / 60);
    if (m < 60)
      return `${m}m`;
    const h = Math.floor(m / 60);
    return m % 60 ? `${h}h ${m % 60}m` : `${h}h`;
  }
  function etaIn(etaIso, nowMs) {
    if (!etaIso)
      return "";
    const ms = new Date(etaIso).getTime() - nowMs;
    if (!(ms > 0))
      return "";
    const m = Math.max(1, Math.round(ms / 60000));
    if (m < 60)
      return `~${m}m`;
    const h = Math.floor(m / 60);
    return m % 60 ? `~${h}h ${m % 60}m` : `~${h}h`;
  }
  var WAIT_LABEL = {
    queued: "queued",
    waiting_dependency: "waiting on a dependency",
    dependency_blocked: "dependency blocked",
    waiting: "waiting on you",
    stalled: "stalled",
    finding_project: "finding its project"
  };
  function itemParts(it, nowMs) {
    const meta = [];
    if (it.kind === "worker") {
      if (it.role && it.role !== "worker")
        meta.push(it.role);
      meta.push(it.status === "starting" ? "starting" : shortElapsed(it.since, nowMs));
      return { title: it.title, meta: meta.filter(Boolean), wait: "" };
    }
    if (it.step && it.step_count && (it.step_since || !it.wait_kind))
      meta.push(`${it.step}/${it.step_count}` + (it.step_title ? ` ${it.step_title}` : ""));
    const elapsed = shortElapsed(it.since, nowMs);
    if (elapsed)
      meta.push(elapsed);
    const eta = etaIn(it.eta, nowMs);
    if (eta)
      meta.push(`ETA ${eta}${it.eta_estimated ? " (est.)" : ""}`);
    let wait = "";
    if (it.wait_kind) {
      wait = WAIT_LABEL[it.wait_kind] || it.wait_kind.replace(/_/g, " ");
      if (it.wait_reason && it.wait_kind !== "waiting") {
        wait = /^waiting on /i.test(it.wait_reason) ? it.wait_reason : wait + ": " + it.wait_reason;
      }
    } else if (it.wait_reason) {
      wait = "waiting on " + it.wait_reason;
    }
    return { title: it.title, meta, wait };
  }
  function nowSummary(items, nowMs) {
    const workers = items.filter((i) => i.kind === "worker").length;
    const runs = items.filter((i) => i.kind === "run");
    const parts = [];
    if (workers)
      parts.push(`${workers} worker${workers === 1 ? "" : "s"}`);
    if (runs.length) {
      const waiting = runs.filter((r) => ["queued", "waiting_dependency", "dependency_blocked"].includes(r.wait_kind)).length;
      parts.push(`${runs.length} run${runs.length === 1 ? "" : "s"}` + (waiting ? ` (${waiting} waiting)` : ""));
      let soonest = "";
      let soonestMs = Infinity;
      for (const r of runs) {
        const ms = r.eta ? new Date(r.eta).getTime() : NaN;
        if (ms > nowMs && ms < soonestMs) {
          soonestMs = ms;
          soonest = r.eta || "";
        }
      }
      const eta = etaIn(soonest, nowMs);
      if (eta)
        parts.push(`next ETA ${eta}`);
    }
    return parts.join(" · ");
  }
  function connectionText(c, streamDown) {
    if (streamDown)
      return "Reconnecting to Intelligence… what you send now is kept and sent when it is back.";
    if (!c || !c.state || c.state === "ok")
      return "";
    const queued = c.queued_messages > 0;
    const tail = queued ? ` — your message${c.queued_messages > 1 ? "s are" : " is"} queued, no need to send again.` : " — anything you send now is queued until it is back.";
    const host = c.host || "the host";
    switch (c.state) {
      case "host_offline":
        return `Reconnecting to ${host}` + tail;
      case "paseo_down":
        return `Reconnecting to Paseo on ${host}` + tail;
      case "reconnecting":
        return "Reconnecting to Grimm" + tail;
      case "restarting":
        return "Grimm failed to start and is starting again" + tail;
      case "retrying":
        return "A message did not reach Grimm, resending it" + tail;
      default:
        return "";
    }
  }
  function phone() {
    return typeof matchMedia === "function" && matchMedia("(max-width: 780px)").matches;
  }
  function collapsed() {
    try {
      const v = localStorage.getItem(COLLAPSE_KEY);
      if (v === "1")
        return true;
      if (v === "0")
        return false;
    } catch {}
    return phone();
  }
  function setCollapsed(on) {
    try {
      localStorage.setItem(COLLAPSE_KEY, on ? "1" : "0");
    } catch {}
    render();
  }
  function itemHTML(it, nowMs) {
    const p = itemParts(it, nowMs);
    const attr = it.kind === "worker" ? `data-worker="${esc2(it.title)}"` : `data-run="${esc2(it.run_id)}"`;
    const cls = "g-now-item g-now-" + esc2(it.kind) + (it.wait_kind ? " is-" + esc2(it.wait_kind) : "");
    const label = it.kind === "worker" ? `Open ${it.title}` : `Open run ${it.title}`;
    return `<li class="${cls}"><button type="button" ${attr} title="${esc2(label)}"><span class="g-now-dot" aria-hidden="true"></span>` + `<span class="g-now-title">${esc2(p.title)}</span>` + (p.meta.length ? `<span class="g-now-meta" data-since="${esc2(it.since || "")}">${esc2(p.meta.join(" · "))}</span>` : "") + (p.wait ? `<span class="g-now-wait">${esc2(p.wait)}</span>` : "") + `</button></li>`;
  }
  function render(nowMs = Date.now()) {
    const conn = document.getElementById("g-reconnect");
    if (conn) {
      const text = connectionText(N.connection, N.streamDown);
      if (conn.textContent !== text)
        conn.textContent = text;
      conn.hidden = !text;
      conn.dataset.state = N.streamDown ? "stream" : N.connection?.state || "ok";
    }
    const bar = document.getElementById("g-now");
    if (!bar)
      return;
    const empty = N.items.length === 0 && N.needs === 0;
    bar.hidden = empty;
    if (empty)
      return;
    const fold = collapsed();
    bar.classList.toggle("is-collapsed", fold);
    const toggle = document.getElementById("g-now-toggle");
    if (toggle)
      toggle.setAttribute("aria-expanded", fold ? "false" : "true");
    const summary = document.getElementById("g-now-summary");
    if (summary) {
      const s = nowSummary(N.items, nowMs) || "Nothing running";
      if (summary.textContent !== s)
        summary.textContent = s;
    }
    const needs = document.getElementById("g-now-needs");
    if (needs) {
      needs.hidden = N.needs === 0;
      const n = document.getElementById("g-now-needs-n");
      if (n && n.textContent !== String(N.needs))
        n.textContent = String(N.needs);
      needs.setAttribute("aria-label", `Needs you: ${N.needs}`);
    }
    const list = document.getElementById("g-now-list");
    if (list) {
      list.hidden = fold || N.items.length === 0;
      const html = N.items.map((it) => itemHTML(it, nowMs)).join("");
      if (list.dataset.html !== html) {
        list.innerHTML = html;
        list.dataset.html = html;
      }
    }
  }
  function nowUpdate(d) {
    N.items = d.items || [];
    N.connection = d.connection || null;
    render();
  }
  function nowSetNeeds(n) {
    if (N.needs === n)
      return;
    N.needs = n;
    render();
  }
  function nowSetStreamDown(down) {
    if (N.streamDown === down)
      return;
    N.streamDown = down;
    render();
  }
  function nowTick() {
    if (N.items.length)
      render();
  }
  function bindNow(handlers) {
    if (N.bound)
      return;
    N.bound = true;
    document.getElementById("g-now-toggle")?.addEventListener("click", () => setCollapsed(!collapsed()));
    document.getElementById("g-now-needs")?.addEventListener("click", () => handlers.openNeeds());
    document.getElementById("g-now-list")?.addEventListener("click", (e) => {
      const target = e.target;
      const btn = target && typeof target.closest === "function" ? target.closest("button") : null;
      if (!btn)
        return;
      if (btn.dataset.worker)
        handlers.openWorker(btn.dataset.worker);
      else if (btn.dataset.run)
        window.location.assign("/workflow-runs/" + encodeURIComponent(btn.dataset.run));
    });
    document.addEventListener("grimm-needs", (e) => {
      const n = e.detail;
      nowSetNeeds(typeof n === "number" ? n : 0);
    });
  }

  // internal/web/ts/grimm/stream.ts
  function scheduleReconnect() {
    if (S.reconnectTimer)
      return;
    const delay = S.reconnectDelay;
    S.reconnectDelay = Math.min(S.reconnectDelay * 2, 15000);
    S.reconnectTimer = setTimeout(() => {
      S.reconnectTimer = null;
      connect(S.lastEventId);
    }, delay);
  }
  function connect(resumeId) {
    if (S.reconnectTimer) {
      clearTimeout(S.reconnectTimer);
      S.reconnectTimer = null;
    }
    if (S.es) {
      S.es.close();
      S.es = null;
    }
    const hdrBar = $(".g-bar");
    const track = (lastEventId) => {
      if (lastEventId)
        S.lastEventId = lastEventId;
    };
    let openedOnce = false;
    const es = openGrimmSessionStream(S.id, {
      lastEventId: resumeId,
      onOpen: () => {
        S.reconnectDelay = 1000;
        if (hdrBar)
          hdrBar.classList.remove("is-disconnected");
        nowSetStreamDown(false);
        if (openedOnce || resumeId && S.items.size > 0) {
          reconcileThread();
        }
        openedOnce = true;
      },
      onError: () => {
        if (S.es !== es)
          return;
        if (hdrBar)
          hdrBar.classList.add("is-disconnected");
        nowSetStreamDown(true);
        if (es.readyState === 2) {
          scheduleReconnect();
        }
      },
      on: {
        state: (d, lastEventId) => {
          track(lastEventId);
          const was = S.session.manager_state;
          const wasWorking = was === "working" || was === "starting" || S.optimisticWorking;
          const before = knownNames().join(",");
          const beforeBase = S.session.worktree || S.session.repo || "";
          S.session = d.session;
          S.workers = d.workers;
          S.directives = d.directives;
          S.quota = d.quota;
          const afterBase = S.session.worktree || S.session.repo || "";
          if (S.optimisticWorking) {
            if (S.session.manager_state === "working" || S.session.manager_state === "starting" || !isSending() && S.optimistic.size === 0) {
              S.optimisticWorking = false;
            }
          }
          if (knownNames().join(",") !== before || afterBase !== beforeBase) {
            rerenderNamedItems();
            if (afterBase !== beforeBase && S.bus.length)
              rerenderBus();
          }
          renderSession();
          renderTeam();
          renderQuota();
          renderDirectives();
          renderFleet();
          if (was !== S.session.manager_state)
            upsertItems([], false);
          if (wasWorking && !managerWorking()) {
            flushAllMarkdown();
            reconcileThread();
          }
          S.gotState = true;
          finishInitialPin();
        },
        thread: (d, lastEventId) => {
          track(lastEventId);
          if (S.detached) {
            if (!d.reset && d.items && d.items.length) {
              S.unseen += d.items.length;
              syncNewPill();
            }
            S.gotThread = true;
            finishInitialPin();
            return;
          }
          if (d.items && d.items.length || d.reset) {
            if (d.reset && S.ready && !S.pinned && S.items.size > 0) {
              const incoming = d.items || [];
              const snap = captureThreadAnchor();
              const prevIds = new Set(S.items.keys());
              const earliest = incoming.length ? incoming.reduce((min, cur) => compareThreadItem(cur, min) < 0 ? cur : min, incoming[0]) : null;
              const kept = [];
              if (earliest) {
                for (const id of S.order) {
                  if (S.optimistic.has(id))
                    continue;
                  const it = S.items.get(id);
                  if (it && compareThreadItem(it, earliest) < 0)
                    kept.push(it);
                }
              }
              if (kept.length === 0) {
                S.older = !!d.more;
                S.beforeCursor = d.before || "";
                const olderBtn = $("#g-older");
                if (olderBtn)
                  olderBtn.hidden = !S.older;
              }
              applyResetKeepingPlace(kept, incoming, prevIds);
              restoreThreadAnchor(snap, true);
            } else {
              upsertItems(d.items || [], d.reset);
              if (d.reset) {
                S.older = !!d.more;
                S.beforeCursor = d.before || "";
                const olderBtn = $("#g-older");
                if (olderBtn)
                  olderBtn.hidden = !S.older;
              }
            }
          }
          if (d.deltas && d.deltas.length) {
            applyDeltas(d.deltas);
          }
          S.gotThread = true;
          finishInitialPin();
        },
        bus: (d, lastEventId) => {
          track(lastEventId);
          addBus(d.items || []);
        },
        activity: (_d, lastEventId) => {
          track(lastEventId);
        },
        workflow_runs: (d, lastEventId) => {
          track(lastEventId);
          const runs = d.items || [];
          if (window.grimmRuns)
            window.grimmRuns.update(runs);
          refreshWorkflowCards();
          fleetSetRuns(runs);
        },
        devbox_proposals: (d, lastEventId) => {
          track(lastEventId);
          if (window.grimmRuns && typeof window.grimmRuns.updateDevboxProposals === "function") {
            window.grimmRuns.updateDevboxProposals(d.items || []);
          }
        },
        hosts: (d, lastEventId) => {
          track(lastEventId);
          hostsUpdate(d);
        },
        now: (d, lastEventId) => {
          track(lastEventId);
          nowUpdate(d);
        },
        host_resources: (_d, lastEventId) => {
          track(lastEventId);
        }
      }
    });
    S.es = es;
  }

  // internal/web/ts/grimm/newsession.ts
  function bindNew() {
    const form = $("#g-new");
    if (!form)
      return;
    const host = $("#g-new-host");
    const list = $("#g-new-repos");
    const repo = $("#g-new-repo");
    if (!host || !list || !repo)
      return;
    const modelSel = $("#g-new-model");
    const thinkWrap = $("#g-new-thinking-wrap");
    const thinkSel = $("#g-new-thinking");
    const speedWrap = $("#g-new-speed-wrap");
    const speedSel = $("#g-new-speed");
    const syncSpeed = () => {
      if (!speedWrap || !speedSel)
        return;
      const codex = !!modelSel && modelSel.value.startsWith("codex/");
      if (!codex)
        speedSel.value = "";
      speedWrap.hidden = !codex;
    };
    const sbxCheck = $("#g-new-sandbox");
    const sbxHint = $("#g-new-sandbox-hint");
    const sbxImgWrap = $("#g-new-sandbox-image-wrap");
    const sbxImg = $("#g-new-sandbox-image");
    const syncSandbox = () => {
      if (!sbxCheck)
        return;
      const opt = host.selectedOptions[0];
      const avail = opt?.dataset.sandbox === "1";
      const defImg = opt?.dataset.sandboxImage || "intelligence-sandbox:latest";
      const sbxErr = opt?.dataset.sandboxError || "";
      sbxCheck.disabled = !avail;
      if (!avail)
        sbxCheck.checked = false;
      if (sbxImg)
        sbxImg.placeholder = defImg;
      if (sbxImgWrap)
        sbxImgWrap.hidden = !sbxCheck.checked;
      if (sbxHint) {
        if (avail) {
          sbxHint.hidden = true;
          sbxHint.textContent = "";
        } else {
          sbxHint.hidden = false;
          sbxHint.textContent = sbxErr ? `Docker sandbox unavailable on this host (${sbxErr}).` : "Docker sandbox unavailable on this host.";
        }
      }
    };
    if (sbxCheck)
      sbxCheck.addEventListener("change", () => {
        if (sbxImgWrap)
          sbxImgWrap.hidden = !sbxCheck.checked;
      });
    let auto = "";
    let currentModels = [];
    const DEFAULT_THINKING = ["low", "medium", "high", "xhigh", "max"];
    const fillThinking = () => {
      if (!modelSel || !thinkWrap || !thinkSel)
        return;
      const val = modelSel.value;
      const prev = thinkSel.value;
      const picked = val ? currentModels.find((m) => `${m.provider}/${m.model}` === val) : currentModels.find((m) => m.provider === "claude" && m.model === "claude-opus-5-5");
      let levels = [];
      let defThinking = "";
      if (!val) {
        levels = picked && Array.isArray(picked.thinking) && picked.thinking.length ? picked.thinking : DEFAULT_THINKING;
        defThinking = picked?.defaultThinking || "";
      } else if (picked && picked.provider !== "antigravity" && Array.isArray(picked.thinking) && picked.thinking.length) {
        levels = picked.thinking;
        defThinking = picked.defaultThinking || "";
      }
      thinkSel.innerHTML = "";
      if (!levels.length) {
        thinkWrap.hidden = true;
        return;
      }
      const defOpt = document.createElement("option");
      defOpt.value = "";
      defOpt.textContent = defThinking ? `Default (${defThinking})` : "Default";
      thinkSel.append(defOpt);
      for (const lv of levels) {
        const o = document.createElement("option");
        o.value = lv;
        o.textContent = lv;
        thinkSel.append(o);
      }
      thinkSel.value = levels.includes(prev) ? prev : "";
      thinkWrap.hidden = false;
    };
    const fill = () => {
      const opt = host.selectedOptions[0];
      list.innerHTML = "";
      for (const r of (opt?.dataset.repos || "").split(`
`).filter(Boolean)) {
        const o = document.createElement("option");
        o.value = r;
        list.append(o);
      }
      const desk = opt?.dataset.desk || "";
      if (repo.value === auto) {
        repo.value = desk;
        auto = desk;
      }
      repo.placeholder = desk ? desk : "/path/to/repo";
      if (modelSel) {
        try {
          currentModels = JSON.parse(opt?.dataset.models || "[]");
        } catch (_) {
          currentModels = [];
        }
        modelSel.innerHTML = "";
        const def = document.createElement("option");
        def.value = "";
        def.textContent = "Default (Claude Opus 5.5)";
        modelSel.append(def);
        for (const m of currentModels) {
          const o = document.createElement("option");
          o.value = `${m.provider}/${m.model}`;
          o.textContent = `${PROVIDER[m.provider] || m.provider} · ${m.label || m.model}`;
          modelSel.append(o);
        }
        fillThinking();
      }
      syncSpeed();
      syncSandbox();
    };
    host.addEventListener("change", fill);
    if (modelSel)
      modelSel.addEventListener("change", () => {
        fillThinking();
        syncSpeed();
      });
    fill();
    form.addEventListener("submit", async (e) => {
      e.preventDefault();
      const errEl = $("#g-new-error");
      const startBtn = $("#g-new-start");
      if (errEl)
        errEl.textContent = "";
      if (startBtn)
        startBtn.disabled = true;
      try {
        let managerProvider = "", managerModel = "", managerThinking = "";
        if (modelSel && modelSel.value) {
          const slash = modelSel.value.indexOf("/");
          if (slash > 0) {
            managerProvider = modelSel.value.slice(0, slash);
            managerModel = modelSel.value.slice(slash + 1);
          }
        }
        if (thinkWrap && !thinkWrap.hidden && thinkSel)
          managerThinking = thinkSel.value;
        const managerServiceTier = speedWrap && !speedWrap.hidden && speedSel ? speedSel.value : "";
        const sandbox = !!(sbxCheck && sbxCheck.checked);
        const sandboxImage = sandbox && sbxImg ? sbxImg.value.trim() : "";
        const titleInput = $("#g-new-title");
        const baseInput = $("#g-new-base");
        const capInput = $("#g-new-cap");
        const r = await createGrimmSession({
          host: host.value,
          repo: repo.value.trim(),
          title: titleInput ? titleInput.value.trim() : "",
          base: baseInput ? baseInput.value.trim() : "",
          maxWorkers: capInput ? parseInt(capInput.value, 10) || 0 : 0,
          managerProvider,
          managerModel,
          managerThinking,
          managerServiceTier,
          sandbox,
          sandboxImage
        });
        if (r.url)
          location.href = r.url;
      } catch (err) {
        if (errEl)
          errEl.textContent = errMsg(err);
        if (startBtn)
          startBtn.disabled = false;
      }
    });
  }

  // internal/web/ts/grimm/sessionlist.ts
  function closeRow(row, refocus) {
    row.querySelector(".g-sl-form")?.remove();
    const main = row.querySelector(".g-sl-main");
    const btn = row.querySelector(".g-sl-rename");
    if (main)
      main.hidden = false;
    if (btn) {
      btn.hidden = false;
      if (refocus)
        btn.focus();
    }
  }
  function openRow(row) {
    const id = row.dataset.session || "";
    const link = row.querySelector(".g-sl-link");
    const main = row.querySelector(".g-sl-main");
    const btn = row.querySelector(".g-sl-rename");
    if (!id || !link || !main || !btn || row.querySelector(".g-sl-form"))
      return;
    for (const other of $$(".g-sl-row"))
      if (other !== row && other.querySelector(".g-sl-form"))
        closeRow(other, false);
    const current = (link.textContent || "").trim();
    const form = el("form", "g-sl-form");
    form.setAttribute("autocomplete", "off");
    const input = el("input", "g-sl-input");
    input.type = "text";
    input.maxLength = renameMaxBytes;
    input.value = current;
    input.spellcheck = false;
    input.setAttribute("aria-label", `New name for ${current}`);
    const save = el("button", "btn sm primary g-sl-save", "Save");
    save.type = "submit";
    const cancel = el("button", "btn sm ghost g-sl-cancel", "Cancel");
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
      if (e.key === "Escape") {
        e.preventDefault();
        e.stopPropagation();
        closeRow(row, true);
      }
    });
    input.addEventListener("input", () => {
      err.textContent = "";
    });
    form.addEventListener("submit", async (e) => {
      e.preventDefault();
      if (saving)
        return;
      const problem = renameProblem(input.value);
      if (problem) {
        err.textContent = problem;
        input.focus();
        return;
      }
      const title = input.value.trim();
      if (title === current) {
        closeRow(row, true);
        return;
      }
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
  function bindSessionList() {
    for (const row of $$(".g-sl-row")) {
      const btn = $(".g-sl-rename", row);
      btn?.addEventListener("click", () => openRow(row));
    }
  }

  // internal/web/ts/grimm.ts
  window.grimmMd = md;
  function tickTimes() {
    renderSession();
    fleetTick();
    nowTick();
    const roster = $("#g-roster");
    if (!roster)
      return;
    for (const span of $$(".g-since[data-since]", roster)) {
      const t = since(span.dataset.since);
      if (span.textContent !== t)
        span.textContent = t;
    }
  }
  function bindSession() {
    const composer = $("#g-composer");
    const input = $("#g-input");
    const picker = $("#g-attach-picker");
    if (!composer || !input || !picker)
      return;
    bindComposer(composer, input, picker);
    bindThread();
    bindHeader();
    bindEndDialog();
    bindPanels();
    bindFocus();
    bindBus();
    bindTabs();
    bindFleet(() => openSheet("quota"));
    bindNow({ openWorker: (name) => openFocus(name), openNeeds: () => window.grimmRuns?.openNeedsYou?.() });
    const phoneMQ = matchMedia(PHONE_MQ);
    if (phoneMQ && typeof phoneMQ.addEventListener === "function")
      phoneMQ.addEventListener("change", () => refilterChat());
    document.addEventListener("click", (e) => {
      const target = e.target;
      if (!target || typeof target.closest !== "function")
        return;
      const fileLink = target.closest("a.g-file-link");
      if (fileLink && fileLink.dataset.filePath) {
        e.preventDefault();
        openFileViewer(fileLink.dataset.filePath, fileLink.dataset.fileHash || "");
        return;
      }
      const chip = target.closest(".g-wchip, .g-card, .g-fl-open");
      if (chip && chip.dataset.worker) {
        e.preventDefault();
        openFocus(chip.dataset.worker);
      }
    });
    document.addEventListener("keydown", (e) => {
      const target = e.target;
      const card = target && typeof target.closest === "function" ? target.closest(".g-card") : null;
      if (card && card.dataset.worker && (e.key === "Enter" || e.key === " ")) {
        e.preventDefault();
        openFocus(card.dataset.worker);
      }
    });
    const mobileMQ = matchMedia(PHONE_MQ);
    let baselineHeight = window.innerHeight;
    let lastWidth = window.innerWidth;
    function syncMobileViewport() {
      if (!mobileMQ.matches) {
        document.body.style.removeProperty("--g-vh");
        document.body.classList.remove("g-kbd");
        setBarExpanded(false);
        return;
      }
      const vv = window.visualViewport;
      const h = vv ? Math.round(vv.height) : window.innerHeight;
      if (window.innerWidth !== lastWidth) {
        lastWidth = window.innerWidth;
        baselineHeight = h;
      } else if (h > baselineHeight) {
        baselineHeight = h;
      }
      document.body.style.setProperty("--g-vh", h + "px");
      const focused = document.activeElement === input;
      const kbdOpen = focused && (baselineHeight - h > 120 || window.innerHeight - h > 120 || h <= 500);
      const wasOpen = document.body.classList.contains("g-kbd");
      document.body.classList.toggle("g-kbd", kbdOpen);
      if (kbdOpen) {
        setBarExpanded(false);
        if (vv && vv.offsetTop > 0)
          window.scrollTo(0, 0);
        if (!wasOpen)
          scrollBottom(true);
      }
    }
    if (window.visualViewport) {
      window.visualViewport.addEventListener("resize", syncMobileViewport);
      window.visualViewport.addEventListener("scroll", syncMobileViewport);
    }
    window.addEventListener("resize", syncMobileViewport);
    input.addEventListener("focus", () => {
      if (mobileMQ.matches) {
        const stick = nearBottom();
        setTimeout(() => {
          syncMobileViewport();
          if (stick)
            scrollBottom(true);
        }, 80);
      }
    });
    input.addEventListener("blur", () => {
      if (mobileMQ.matches)
        setTimeout(syncMobileViewport, 120);
    });
    syncMobileViewport();
    const mic = $("#dictate");
    if (composer.dataset.dictation && mic && window.dictation) {
      window.dictation({
        text: input,
        tokenPath: composer.dataset.dictation,
        mic,
        row: $("#g-actions"),
        label: () => "Send",
        large: true,
        send: () => send(),
        warn: (msg) => toast(msg, true),
        active: () => !isSending() && ($("#g-cap-pop")?.hidden ?? true) && ($("#g-rename-pop")?.hidden ?? true) && !S.focus && !$(".g-lightbox") && root?.dataset.tab === "chat"
      });
    }
    document.addEventListener("keydown", (e) => {
      if (e.key === "Escape") {
        if ($("#g-file-modal")) {
          closeFileViewer();
          return;
        }
        const lb = $(".g-lightbox");
        if (lb) {
          lb.remove();
          return;
        }
        if (root && root.dataset.sheet) {
          closeSheet();
          return;
        }
        const endDlg = $("#g-end-dialog");
        if (endDlg && !endDlg.hidden) {
          closeEndDialog(true);
          return;
        }
        const pickerPop = $("#g-picker-pop");
        if (pickerPop && !pickerPop.hidden) {
          closePicker(true);
          return;
        }
        const capPop = $("#g-cap-pop");
        if (capPop && !capPop.hidden) {
          closeCapPopover(true);
          return;
        }
        const renamePop = $("#g-rename-pop");
        if (renamePop && !renamePop.hidden) {
          closeRename(true);
          return;
        }
        const fPop = $("#g-focus-more-pop");
        if (fPop && !fPop.hidden) {
          closeFocusMenu();
          return;
        }
        const target = e.target;
        if (S.focus && !(target && typeof target.closest === "function" && target.closest(".g-box"))) {
          closeFocus();
          return;
        }
      }
      if (e.key === "/" && !isArchived() && (document.activeElement === document.body || !document.activeElement)) {
        e.preventDefault();
        input.focus();
      }
    });
    setInterval(tickTimes, 1000);
    bindHosts(S.id);
    setInterval(hostsTick, 1e4);
    document.addEventListener("visibilitychange", () => {
      if (document.visibilityState === "hidden") {
        S.hiddenAt = Date.now();
        return;
      }
      const stale = S.hiddenAt && Date.now() - S.hiddenAt > 1e4;
      S.hiddenAt = 0;
      if (!S.es || S.es.readyState === 2 || stale) {
        connect(S.lastEventId);
      }
      reconcileThread();
    });
    window.addEventListener("online", () => {
      if (!S.es || S.es.readyState === 2) {
        S.reconnectDelay = 1000;
        connect(S.lastEventId);
      }
    });
    window.addEventListener("pageshow", (e) => {
      if (e && e.persisted) {
        connect(S.lastEventId);
        reconcileThread();
      }
    });
    if (matchMedia("(max-width: 780px)").matches)
      input.placeholder = "Message Grimm…";
    syncComposerState();
    connect();
    if (!matchMedia("(pointer: coarse)").matches && !isArchived())
      input.focus();
  }
  if (root) {
    bindSession();
    initGrimmPush();
  } else {
    bindNew();
    bindSessionList();
  }
  window.grimmLabels = { describeTool, grimmCalls, md, statusHTML, parseFileURL, resolveRelativePath, cleanUpdateBody, safeRawBlobType, isPhoneClient, isIOSPhone, isStandalonePWA, openFocus, setFocusTab, liveChildrenOf, subtreeOf, workerNode, setTab };
})();
