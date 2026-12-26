// The colours of code in a message: a few kinds of words, told apart by one regular expression for each
// family of languages, which is small and never wrong about the words themselves: only their colour is a
// guess. A diff is coloured by its lines. A chat is drawn first and coloured after that (colourSoon).

/** Longer code stays plain. */
const MOST = 40_000;

type Kind = "note" | "str" | "num" | "key" | "fn" | "word";
interface Language {
  re: RegExp; // a group for each kind, in their order
  kinds: Kind[];
  words: Set<string>; // of the kind "word", those that are keywords
  fold: boolean; // keywords in any case
}

function language(parts: [Kind, string][], words = "", flags = "g"): Language {
  return { re: new RegExp(parts.map(([, source]) => `(${source})`).join("|"), flags), kinds: parts.map(([kind]) => kind), words: new Set(words.split(" ")), fold: flags.includes("i") };
}

const WORD: [Kind, string] = ["word", "[A-Za-z_$][\\w$]*"];
const NUMBER: [Kind, string] = ["num", "\\b(?:0[xXbBoO][\\da-fA-F_]+|\\d[\\d_]*(?:\\.\\d+)?(?:[eE][+-]?\\d+)?)"];
// Every part ends at the end of the code, or after so many letters, when what would close it never comes: so no code takes long.
const QUOTED = "\"(?:\\\\.|[^\"\\\\\\n])*\"?|'(?:\\\\.|[^'\\\\\\n]){0,400}'";
const SLASHES: [Kind, string] = ["note", "\\/\\/[^\\n]*|\\/\\*[^]*?(?:\\*\\/|$)"];
const TYPES = "true false null nil undefined None True False string number boolean bool int float void any error byte rune";

const curly = (words: string, quoted = `${QUOTED}|\`(?:\\\\[^]|[^\`\\\\])*\`?`): Language => language([SLASHES, ["str", quoted], NUMBER, WORD], `${words} ${TYPES}`);
const script = curly("as async await break case catch class const continue default delete do else enum export extends finally for from function if implements import in instanceof interface let namespace new of private protected public readonly return satisfies static super switch this throw try type typeof var while yield");
const markup = language([["note", "<!--[^]*?(?:-->|$)"], ["key", "<\\/?[A-Za-z][\\w:.-]*|<[!?]\\w+|[/?]?>"], ["fn", "[\\w:@.-]{1,100}(?=\\s*=\\s*[\"'])"], ["str", "=\\s*(?:\"[^\"]*\"|'[^']*')"]]);
const settings = language([["note", "(?:^|\\s)#[^\\n]*"], ["key", "^[ \\t]*\\[[^\\]\\n]+\\][ \\t]*$"], ["fn", "^[ \\t]*(?:- +)*[\\w.\\/-]+(?=[ \\t]*[:=])"], ["str", QUOTED], NUMBER, WORD], "true false null yes no on off", "gm");

const LANGUAGES: Record<string, Language> = {
  go: curly("break case chan const continue default defer else fallthrough for func go goto if import interface map package range return select struct switch type var"),
  js: script,
  rust: curly("as async await break const continue crate dyn else enum extern fn for if impl in let loop match mod move mut pub ref return self Self static struct super trait type unsafe use where while i32 i64 u8 u32 u64 usize f64 str String", "\"(?:\\\\[^]|[^\"\\\\])*\"?|'(?:\\\\[^'\\n]+|[^'\\\\\\n])'"),
  c: curly("abstract auto break case catch char class const continue default delete do double else enum extends extern final finally for foreach func fun fn if implements import in interface let long namespace new operator override package private protected public return short signed sizeof static struct super switch template this throw throws try typedef union unsigned using val var virtual volatile when while"),
  python: language([["note", "#[^\\n]*"], ["str", `[rbfuRBFU]{0,2}(?:"""[^]*?(?:"""|$)|'''[^]*?(?:'''|$)|${QUOTED})`], NUMBER, ["fn", "@[\\w.]+"], WORD],
    `and as assert async await break case class continue def del elif else except finally for from global if import in is lambda match nonlocal not or pass raise return self try while with yield ${TYPES}`),
  ruby: language([["note", "#[^\\n]*"], ["str", QUOTED], NUMBER, ["num", ":[a-z_]\\w*|@\\w+"], WORD], `alias and begin break case class def do else elsif end ensure for if in module next not or redo rescue retry return self super then unless until when while yield ${TYPES}`),
  sh: language([["note", "(?:^|\\s)#[^\\n]*"], ["str", "\"(?:\\\\[^]|[^\"\\\\])*\"?|'[^']*'?"], ["num", "\\$(?:\\{[^}\\n]{0,200}\\}|\\w+|[@*#?!$-])"], ["fn", "(?:^|\\s)--?[A-Za-z][\\w-]*"], ["word", "[A-Za-z_][\\w.-]*"]],
    "if then else elif fi for in do done while until case esac function return exit export local set unset source eval exec trap cd echo sudo FROM RUN COPY ADD ENV ARG WORKDIR CMD ENTRYPOINT EXPOSE USER", "gm"),
  sql: language([["note", "--[^\\n]*|\\/\\*[^]*?(?:\\*\\/|$)"], ["str", "'(?:[^']|'')*'?"], NUMBER, WORD],
    "select from where and or not in is null as on join left right inner outer full cross lateral group by order having limit offset union all distinct insert into values update set delete returning with recursive create table view index function trigger alter add column drop primary key foreign references unique default check constraint case when then else end exists between like ilike asc desc begin commit rollback true false if replace over partition filter interval cast using grant to conflict do nothing", "gi"),
  json: language([["note", SLASHES[1]], ["fn", "\"(?:\\\\.|[^\"\\\\\\n])*\"(?=\\s*:)"], ["str", QUOTED], NUMBER, WORD], "true false null"),
  html: markup,
  css: language([["note", "\\/\\*[^]*?(?:\\*\\/|$)"], ["str", QUOTED], ["key", "@[\\w-]+|!important"], ["fn", "[\\w-]{1,100}(?=\\s*:\\s)"], ["num", "#[\\da-fA-F]{3,8}\\b|-?(?:\\d+(?:\\.\\d+)?|\\.\\d+)(?:%|[a-z]+)?"]]),
  yaml: settings,
  md: language([["str", "^(?:```|~~~)[^\\n]*|`[^`\\n]+`"], ["key", "^#{1,6} [^\\n]*"], ["note", "^[ \\t]*>[^\\n]*"], ["num", "^[ \\t]*(?:[-*+]|\\d+\\.) "], ["fn", "\\*\\*[^*\\n]+\\*\\*|\\[[^\\]\\n]{0,300}\\]\\([^)\\n]{0,300}\\)"]], "", "gm"),
};

const SAME: Record<string, string> = {
  golang: "go", javascript: "js", jsx: "js", mjs: "js", ts: "js", tsx: "js", typescript: "js", rs: "rust", java: "c", kotlin: "c", kt: "c", swift: "c", cpp: "c", "c++": "c", h: "c", cs: "c", csharp: "c", php: "c",
  py: "python", rb: "ruby", bash: "sh", shell: "sh", zsh: "sh", dockerfile: "sh", makefile: "sh", postgres: "sql", postgresql: "sql", sqlite: "sql", jsonc: "json", json5: "json", jsonl: "json",
  xml: "html", svg: "html", vue: "html", scss: "css", less: "css", yml: "yaml", toml: "yaml", ini: "yaml", conf: "yaml", env: "yaml", properties: "yaml", markdown: "md",
};

export type Token = [kind: string, words: string]; // kind "": plain

/** tokens are the words of code with their kinds; joined, they are code. */
export function tokens(code: string, name: string): Token[] {
  const at = name.toLowerCase();
  if (at === "diff" || at === "patch" || (!at && /^diff --git /.test(code))) return diffLines(code);
  const lang = Object.hasOwn(LANGUAGES, SAME[at] ?? at) ? LANGUAGES[SAME[at] ?? at] : undefined;
  if (!lang) return [["", code]];
  const out: Token[] = [];
  const add = (kind: string, words: string): void => {
    const last = out[out.length - 1];
    if (last && !last[0] && !kind) last[1] += words;
    else if (words) out.push([kind, words]);
  };
  let from = 0;
  for (const m of code.matchAll(lang.re)) {
    const words = m[0];
    const end = m.index + words.length;
    let kind: string = lang.kinds[m.slice(1).findIndex((g) => g !== undefined)] ?? "";
    if (kind === "word") kind = lang.words.has(lang.fold ? words.toLowerCase() : words) ? "key" : code[end] === "(" ? "fn" : "";
    add("", code.slice(from, m.index));
    add(kind, words);
    from = end;
  }
  add("", code.slice(from));
  return out;
}

/** diffLines tells a diff's lines apart. Within a hunk a line is what its first letter says; "--- " and "+++ " name files only before one. */
function diffLines(code: string): Token[] {
  const lines = code.match(/[^\n]*\n|[^\n]+$/g) ?? [];
  let head = true;
  return lines.map((line, i) => {
    if (/^(diff |Index: )/.test(line) || (line.startsWith("--- ") && lines[i + 1]?.startsWith("+++ ") && lines[i + 2]?.startsWith("@@"))) head = true;
    if (line.startsWith("@@")) {
      head = false;
      return ["hunk", line];
    }
    if (head && /^(diff |index |Index: |--- |\+\+\+ |new |deleted |old |similarity |rename |copy |Binary )/.test(line)) return ["meta", line];
    return [line.startsWith("+") ? "add" : line.startsWith("-") ? "del" : "", line];
  });
}

/** colour gives the words of a code block their colours; its text stays the same. */
export function colour(pre: Element): void {
  const code = pre.querySelector("code");
  const text = code?.textContent ?? "";
  if (!code || code.childElementCount || !text || text.length > MOST) return;
  const found = tokens(text, /(?:^|\s)language-(\S+)/.exec(code.className)?.[1] ?? "");
  if (!found.some(([kind]) => kind)) return;
  const chosen = window.getSelection?.();
  if (chosen && !chosen.isCollapsed && chosen.containsNode(code, true)) return; // new nodes would drop what is selected
  code.replaceChildren(...found.map(([kind, words]) => {
    if (!kind) return document.createTextNode(words);
    const el = document.createElement("span");
    el.className = `tok-${kind}`;
    el.textContent = words;
    return el;
  }));
}

const waiting: Element[] = [];
let asked = false;

function later(): void {
  const go = (idle?: IdleDeadline): void => {
    const until = performance.now() + 8;
    // the newest first: they are what is on the screen
    for (let pre = waiting.pop(); pre; pre = waiting.pop()) {
      if (pre.isConnected) colour(pre);
      if (idle ? idle.timeRemaining() < 2 : performance.now() > until) break;
    }
    if (waiting.length) later();
    else asked = false;
  };
  // after what is there now has been painted
  requestAnimationFrame(() => (typeof requestIdleCallback === "function" ? requestIdleCallback(go, { timeout: 1000 }) : setTimeout(go, 30)));
}

/** colourSoon colours a block once the page has painted and has nothing better to do. */
export function colourSoon(pre: Element): void {
  waiting.push(pre);
  if (asked) return;
  asked = true;
  later();
}
