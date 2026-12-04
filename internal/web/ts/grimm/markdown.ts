// Safe Markdown subset and file:// / worktree-relative link resolution for Grimm.

import { esc } from "./dom";
import type { GrimmFileRef } from "./types";

const LIST_RE = /^\s*([-*+]|\d+[.)])\s+/;
const REL_PATH_EXT = /\.(?:md|markdown|mdx|go|js|mjs|cjs|ts|tsx|jsx|css|scss|html|htm|json|ya?ml|sql|py|sh|bash|zsh|txt|toml|rs|rb|kt|java|swift|c|h|cpp|hpp|csv|png|jpe?g|gif|webp|svg|pdf)$/i;

export function unescAttr(s: unknown): string {
  return String(s ?? "").replace(/&amp;/g, "&").replace(/&#39;/g, "'").replace(/&quot;/g, '"');
}

export function parseFileURL(raw: unknown): GrimmFileRef | null {
  const s = unescAttr(raw);
  let rest: string;
  if (s.startsWith("file:///")) rest = s.slice(7); // keep leading "/"
  else if (/^file:\/\/localhost\//i.test(s)) rest = s.slice(16); // keep leading "/"
  else return null;
  let hash = "";
  const hashIdx = rest.indexOf("#");
  if (hashIdx >= 0) {
    const frag = rest.slice(hashIdx);
    rest = rest.slice(0, hashIdx);
    if (/^#L\d+(-L?\d+)?$/i.test(frag)) hash = frag;
  }
  let filePath = rest;
  try { filePath = decodeURIComponent(rest); } catch (_) { /* keep raw if malformed % */ }
  if (!filePath.startsWith("/") || filePath.length < 2 || filePath.includes("\u0000")) return null;
  return { path: filePath, hash };
}

function fileAnchorHTML(labelHTML: string, info: GrimmFileRef | null): string | null {
  if (!info) return null;
  const href = `#file-${encodeURIComponent(info.path)}${info.hash || ""}`;
  return `<a class="g-file-link" href="${esc(href)}" data-file-path="${esc(info.path)}"${info.hash ? ` data-file-hash="${esc(info.hash)}"` : ""} title="${esc(info.path)}"><span class="g-file-ico" aria-hidden="true">📄</span>${labelHTML}</a>`;
}

function fileLinkHTML(labelHTML: string, rawURL: string): string | null {
  return fileAnchorHTML(labelHTML, parseFileURL(rawURL));
}

export function resolveRelativePath(raw: unknown, baseDir: string | undefined): GrimmFileRef | null {
  const base = String(baseDir || "").replace(/\/+$/, "");
  if (!base || !base.startsWith("/")) return null;
  let s = unescAttr(raw).trim();
  if (!s || s.startsWith("/") || s.includes("://") || s.includes("\u0000")) return null;
  let hash = "";
  const hashIdx = s.indexOf("#");
  if (hashIdx >= 0) {
    const frag = s.slice(hashIdx);
    s = s.slice(0, hashIdx);
    if (/^#L\d+(-L?\d+)?$/i.test(frag)) hash = frag;
    else return null;
  }
  if (!s.includes("/") || !REL_PATH_EXT.test(s)) return null;
  const parts = s.split("/");
  if (parts.some((p) => !p || p === "." || p === ".." || /[\s<>"'`]/.test(p))) return null;
  return { path: `${base}/${s}`, hash };
}

function relFileLinkHTML(labelHTML: string, rawPath: string, baseDir: string): string | null {
  return fileAnchorHTML(labelHTML, resolveRelativePath(rawPath, baseDir));
}

export function cleanUpdateBody(body: unknown): string {
  let s = String(body || "").trim();
  if (!s) return "";
  s = s.replace(/^\[Grimm update\][^\n]*\n*/i, "");
  s = s.replace(/\n+(?:Review the update|Decide whether|Respond to the human|Report back to)[^\n]*(?:\n[^\n]*)?$/i, "");
  return s.trim();
}

function renderList(lines: string[], inline: (s: string) => string): string {
  const indent = (l: string): number => (l.match(/^\s*/)?.[0] ?? "").length;
  const first = lines[0] ?? "";
  const base = indent(first);
  const ordered = /^\s*\d+[.)]\s+/.test(first);
  const items: { text: string; sub: string[] }[] = [];
  for (const l of lines) {
    if (LIST_RE.test(l) && indent(l) <= base + 1) items.push({ text: l.replace(LIST_RE, ""), sub: [] });
    else if (items.length) {
      const it = items[items.length - 1]!;
      if (LIST_RE.test(l) || it.sub.length) it.sub.push(l);
      else it.text += " " + l.trim();
    }
  }
  const html = items.map((it) => `<li>${inline(it.text)}${it.sub.length ? renderList(it.sub, inline) : ""}</li>`).join("");
  return ordered ? `<ol>${html}</ol>` : `<ul>${html}</ul>`;
}

export function renderMarkdown(
  src: unknown,
  names: string[] | undefined,
  baseDir: string,
  chipHTML: (name: string) => string,
): string {
  const blocks: string[] = [];
  const text = String(src ?? "").replace(/```([\w-]*)\n?([\s\S]*?)```/g, (_, lang: string, code: string) => {
    const langAttr = lang ? ` data-lang="${esc(lang)}"` : "";
    blocks.push(`<pre${langAttr}><code>${esc(code.replace(/\n$/, ""))}</code></pre>`);
    return `\u0000${blocks.length - 1}\u0000`;
  });
  const nameRe = names && names.length ? new RegExp(`\\b(${names.map((n) => n.replace(/[-]/g, "\\-")).join("|")})\\b`, "g") : null;
  const inline = (s: string): string => {
    const codes: string[] = [];
    s = esc(s).replace(/`([^`]+)`/g, (_, c: string) => {
      const rel = baseDir ? relFileLinkHTML(`<code>${c}</code>`, c, baseDir) : null;
      codes.push(rel || `<code>${c}</code>`);
      return `\u0001${codes.length - 1}\u0001`;
    });
    s = s.replace(/\*\*([^*]+)\*\*/g, "<strong>$1</strong>")
      .replace(/~~([^~\n]+)~~/g, "<del>$1</del>")
      .replace(/(^|[^*\w])\*([^*\n]+)\*(?!\w)/g, "$1<em>$2</em>")
      .replace(/\[([^\]]+)\]\((https?:\/\/[^\s)]+)\)/g, '<a href="$2" target="_blank" rel="noopener noreferrer">$1</a>')
      .replace(/\[([^\]]+)\]\((file:\/\/[^\s)]+)\)/g, (full: string, label: string, url: string) => fileLinkHTML(label, url) || full)
      .replace(/(^|[\s(])(https?:\/\/[^\s<)]+)/g, '$1<a href="$2" target="_blank" rel="noopener noreferrer">$2</a>')
      .replace(/(^|[\s(])(file:\/\/\/[^\s<)]+)/g, (full: string, pre: string, url: string) => {
        const info = parseFileURL(url);
        if (!info) return full;
        const name = info.path.split("/").pop() || info.path;
        return pre + (fileLinkHTML(esc(name), url) ?? full);
      });
    if (baseDir) {
      let inLink = false;
      s = s.split(/(<[^>]+>)/).map((p) => {
        if (p.startsWith("<")) {
          if (/^<a[\s>]/i.test(p)) inLink = true;
          else if (/^<\/a>/i.test(p)) inLink = false;
          return p;
        }
        if (inLink) return p;
        return p.replace(/(^|[\s(])((?:[A-Za-z0-9._-]+\/)+[A-Za-z0-9._-]+\.[A-Za-z0-9]{1,8}(?:#L\d+(?:-L?\d+)?)?)/g, (full: string, pre: string, rp: string) => {
          const link = relFileLinkHTML(esc(rp), rp, baseDir);
          return link ? pre + link : full;
        });
      }).join("");
    }
    if (nameRe) {
      let inLink = false;
      s = s.split(/(<[^>]+>)/).map((p) => {
        if (p.startsWith("<")) {
          if (/^<a[\s>]/i.test(p)) inLink = true;
          else if (/^<\/a>/i.test(p)) inLink = false;
          return p;
        }
        return inLink ? p : p.replace(nameRe, (m) => chipHTML(m));
      }).join("");
    }
    return s.replace(/\u0001(\d+)\u0001/g, (_, idx: string) => codes[+idx] ?? "");
  };
  const lines = text.split("\n");
  const out: string[] = [];
  let i = 0;
  while (i < lines.length) {
    const line = lines[i] ?? "";
    let m: RegExpMatchArray | null;
    if (/^\u0000\d+\u0000$/.test(line.trim())) { out.push(line.trim()); i++; continue; }
    if (/^\s*$/.test(line)) { i++; continue; }
    if (/^\s*(?:---+|\*\*\*+|___+)\s*$/.test(line)) { out.push("<hr>"); i++; continue; }
    if ((m = line.match(/^(#{1,4})\s+(.*)$/)) && m[1] !== undefined && m[2] !== undefined) {
      out.push(`<h${m[1].length + 1}>${inline(m[2])}</h${m[1].length + 1}>`);
      i++;
      continue;
    }
    if (LIST_RE.test(line)) {
      const start = i;
      while (i < lines.length && (LIST_RE.test(lines[i] ?? "") || /^\s{2,}\S/.test(lines[i] ?? ""))) i++;
      out.push(renderList(lines.slice(start, i), inline));
      continue;
    }
    if (/^\|.*\|\s*$/.test(line) && i + 1 < lines.length && /^\|[\s:|-]+\|\s*$/.test(lines[i + 1] ?? "")) {
      const row = (l: string): string[] => l.trim().replace(/^\||\|$/g, "").split("|").map((c) => c.trim());
      const head = row(line);
      i += 2;
      const rows: string[][] = [];
      while (i < lines.length && /^\|.*\|\s*$/.test(lines[i] ?? "")) {
        rows.push(row(lines[i] ?? ""));
        i++;
      }
      out.push(`<div class="g-table-wrap" role="region" aria-label="Table" tabindex="0"><table><thead><tr>${head.map((h) => `<th>${inline(h)}</th>`).join("")}</tr></thead><tbody>${rows.map((r) => `<tr>${r.map((c) => `<td>${inline(c)}</td>`).join("")}</tr>`).join("")}</tbody></table></div>`);
      continue;
    }
    if (/^>\s?/.test(line)) {
      const q: string[] = [];
      while (i < lines.length && /^>\s?/.test(lines[i] ?? "")) {
        q.push((lines[i] ?? "").replace(/^>\s?/, ""));
        i++;
      }
      out.push(`<blockquote>${inline(q.join(" "))}</blockquote>`);
      continue;
    }
    const para: string[] = [];
    while (
      i < lines.length
      && !/^\s*$/.test(lines[i] ?? "")
      && !/^\s*(?:---+|\*\*\*+|___+)\s*$/.test(lines[i] ?? "")
      && !/^(#{1,4})\s/.test(lines[i] ?? "")
      && !LIST_RE.test(lines[i] ?? "")
      && !/^\u0000\d+\u0000$/.test((lines[i] ?? "").trim())
    ) {
      para.push(lines[i] ?? "");
      i++;
    }
    out.push(`<p>${para.map(inline).join("<br>")}</p>`);
  }
  return out.join("").replace(/\u0000(\d+)\u0000/g, (_, n: string) => blocks[+n] ?? "");
}
