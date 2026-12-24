// What a request to change bots shows, for the Needs you list (bots_next/needsyou.tsx) and the chat
// card (mcp_app.ts): the lines a file or long text changes, and what is said of each bot of a group.

export const TOO_LARGE_DIFF = "(too large to diff here: open it in Intelligence)";

interface LineDiff {
  text: string;
  added: number;
  removed: number;
}

/** diffLines is a small LCS line diff with two lines of context, or null when it is too large to make here. */
function diffLines(a: string[], b: string[]): LineDiff | null {
  if (a.length * b.length > 400_000) return null;
  const n = a.length;
  const m = b.length;
  // lcs[i*(m+1)+j] is the longest common run of a[i:] and b[j:].
  const lcs = new Int32Array((n + 1) * (m + 1));
  const at = (i: number, j: number): number => lcs[i * (m + 1) + j] ?? 0;
  const line = (xs: string[], k: number): string => xs[k] ?? "";
  for (let i = n - 1; i >= 0; i--) {
    for (let j = m - 1; j >= 0; j--) {
      lcs[i * (m + 1) + j] = line(a, i) === line(b, j) ? at(i + 1, j + 1) + 1 : Math.max(at(i + 1, j), at(i, j + 1));
    }
  }
  const ops: Array<[" " | "-" | "+", string]> = [];
  let i = 0;
  let j = 0;
  while (i < n || j < m) {
    if (i < n && j < m && line(a, i) === line(b, j)) {
      ops.push([" ", line(a, i++)]);
      j++;
    } else if (i < n && (j === m || at(i + 1, j) >= at(i, j + 1))) ops.push(["-", line(a, i++)]);
    else ops.push(["+", line(b, j++)]);
  }
  const out: string[] = [];
  let skipped = false;
  ops.forEach(([c, text], k) => {
    if (ops.slice(Math.max(0, k - 2), k + 3).some(([near]) => near !== " ")) {
      out.push(c + " " + text);
      skipped = false;
    } else if (!skipped) {
      out.push("  …");
      skipped = true;
    }
  });
  return { text: out.join("\n"), added: ops.filter(([c]) => c === "+").length, removed: ops.filter(([c]) => c === "-").length };
}

/** lineDiff is the line diff of two texts, for workflow and bot updates. */
export function lineDiff(before: string, after: string): string {
  const d = diffLines(before.split("\n"), after.split("\n"));
  if (!d) return TOO_LARGE_DIFF;
  return d.added || d.removed ? d.text : "(no change to the definition)";
}

/** BotChange is one changed setting or file, as bot_setting_effects gives it. */
export interface BotChange {
  key: string;
  old: string;
  new: string;
}

export interface LongChange {
  /** The lines that change, whole; "" when tooLarge. */
  diff: string;
  /** How much changes, for a card that is not open. */
  size: string;
  /** Nobody can read this here, so the card must not offer Approve. */
  tooLarge: boolean;
}

/** LONG is how long a value may be before both are shown as a diff (needs_you.go: botChangeLong). */
const LONG = 120;

/** longChange is a change of a file or long text as a line diff; null for one whose two values show it. */
export function longChange(c: BotChange): LongChange | null {
  const file = c.key.startsWith("file:");
  if (!file && !(c.old + c.new).includes("\n") && [...c.old].length <= LONG && [...c.new].length <= LONG) return null;
  const lines = (s: string): string[] => (file && s === "(not present)" ? [] : s.split("\n"));
  const d = diffLines(lines(c.old), lines(c.new));
  if (!d) return { diff: "", size: "too large to show here", tooLarge: true };
  const n = (count: number): string => `${count} ${count === 1 ? "line" : "lines"}`;
  return { diff: d.text, size: [d.added && `${n(d.added)} added`, d.removed && `${n(d.removed)} removed`].filter(Boolean).join(", "), tooLarge: false };
}

export interface BotWords {
  bots: string;
  text: string;
}

/**
 * botWords is what was said of a group's bots, each text once with the bots it was said of: a single
 * entry when it is the same for all, and never one bot's words as if they were everyone's.
 */
export function botWords<M extends { botName: string }>(members: M[], words: (m: M) => string): BotWords[] {
  const by = new Map<string, string[]>();
  for (const m of members) {
    const text = words(m).trim();
    by.set(text, [...(by.get(text) ?? []), m.botName]);
  }
  return [...by].map(([text, names]) => ({ bots: names.join(", "), text }));
}

/**
 * botSummaries is the filer's words for a group's bots. Words that are the same but for each bot's
 * own name ("Move Fern onto the new prompt") are said once, with the first bot's name, and bots says
 * so; bots is "" for words that are the same for all as they stand.
 */
export function botSummaries<M extends { botName: string; summary: string }>(members: M[]): BotWords[] {
  const by = new Map<string, M[]>();
  for (const m of members) {
    const name = m.botName.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
    const words = m.summary.trim();
    const key = name ? words.replace(new RegExp(`(?<![\\p{L}\\p{N}])${name}(?![\\p{L}\\p{N}])`, "gu"), "\0") : words;
    if (words) by.set(key, [...(by.get(key) ?? []), m]);
  }
  return [...by].map(([key, of]) => {
    const own = of.length > 1 && key.includes("\0");
    return { bots: of.length === members.length && !own ? "" : of.map((m) => m.botName).join(", ") + (own ? ", each by its own name" : ""), text: of[0]!.summary.trim() };
  });
}

export const NO_REASON = "no reason given";
