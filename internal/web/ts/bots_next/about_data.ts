// What About you reads (read-only SQL), and what changed between two of its versions. No DOM.

export const PROMPT_CHARS = 4000; // what a bot is told at once (ownerRulesBudget)
export const MAX_BYTES = 16 * 1024;
export const UPDATES_SHOWN = 20;

/** aboutQuery is who keeps About you up to date, which bots are not told it, and what waits to be added. */
export const ABOUT_QUERY = `SELECT coalesce((SELECT name FROM bots WHERE is_primary AND NOT legacy_prompt AND deleted_at IS NULL), ''),
(SELECT coalesce(json_agg(name ORDER BY is_primary DESC, lower(name)), '[]') FROM bots WHERE legacy_prompt AND deleted_at IS NULL)::text,
(SELECT coalesce(json_agg(json_build_array(n.id, n.text, b.name) ORDER BY n.id), '[]') FROM bot_owner_profile_notes n JOIN bots b ON b.id = n.bot_id WHERE n.status = 'pending')::text`;

/** updatesQuery is the newest n updates, and one more, which the last of them is compared with. */
export function updatesQuery(n: number): string {
  return `SELECT r.revision, r.at, r.content, r.sha256, r.reason, r.actor LIKE 'account:%', coalesce(b.name, regexp_replace(r.actor, '^bot:', '')),
coalesce(left(m.body, 241), ''), coalesce(CASE WHEN mb.deleted_at IS NULL THEN mb.slug ELSE mb.id::text END, ''), coalesce(mb.name, ''),
CASE WHEN th.is_default THEN '' ELSE coalesce(th.id::text, '') END, coalesce(m.id, 0)
FROM bot_owner_rule_revisions r LEFT JOIN bot_turns t ON t.id = r.turn_id LEFT JOIN bots b ON b.id = t.bot_id
LEFT JOIN bot_messages m ON m.id = r.evidence_message_id LEFT JOIN bots mb ON mb.id = m.bot_id LEFT JOIN bot_threads th ON th.id = m.thread_id
ORDER BY r.revision DESC LIMIT ${Math.trunc(n) + 1}`;
}

export interface About {
  steward: string; // the primary bot that keeps it, or ""
  untold: string[]; // the bots on the legacy prompt
  waiting: { id: number; text: string; bot: string }[];
}

export function aboutRow(r: unknown[]): About {
  const list = (v: unknown): unknown[] => JSON.parse(String(v)) as unknown[];
  return {
    steward: String(r[0]),
    untold: list(r[1]).map(String),
    waiting: list(r[2]).map((n) => {
      const [id, text, bot] = n as unknown[];
      return { id: Number(id), text: String(text), bot: String(bot) };
    }),
  };
}

export interface Update {
  revision: number;
  at: string;
  content: string;
  sha: string;
  reason: string;
  mine: boolean; // the owner made it
  by: string; // else the bot that did
  said: string; // the owner's message it rests on, the beginning of it
  saidTo: { bot: string; name: string; thread: string; message: number };
}

export function updateRow(r: unknown[]): Update {
  const said = String(r[7]);
  return {
    revision: Number(r[0]), at: String(r[1]), content: String(r[2]), sha: String(r[3]), reason: String(r[4]), mine: r[5] === true, by: String(r[6]),
    said: [...said].length > 240 ? `${[...said].slice(0, 240).join("")}…` : said,
    saidTo: { bot: String(r[8]), name: String(r[9]), thread: String(r[10]), message: Number(r[11]) },
  };
}

export interface Change {
  kind: "added" | "removed";
  line: string;
}

/** plainLine is a line of Markdown without what makes it a list's item or a heading. */
export function plainLine(line: string): string {
  return line.replace(/^\s*(?:[-*+]|\d+[.)]|#+)\s+(?=\S)/, "");
}

const MAX_CELLS = 1_000_000; // past this many pairs of lines to compare, all are shown as replaced

/** changes is what after changed in before, line by line, in the order they read; blank lines are left out. */
export function changes(before: string, after: string): Change[] {
  const lines = (s: string): string[] => s.split(/\r?\n/).filter((l) => l.trim() !== "");
  let a = lines(before);
  let b = lines(after);
  let same = 0;
  while (same < a.length && same < b.length && a[same] === b[same]) same++;
  a = a.slice(same);
  b = b.slice(same);
  while (a.length && b.length && a[a.length - 1] === b[b.length - 1]) {
    a.pop();
    b.pop();
  }
  const removed = (line: string): Change => ({ kind: "removed", line });
  const added = (line: string): Change => ({ kind: "added", line });
  if (a.length * b.length > MAX_CELLS) return [...a.map(removed), ...b.map(added)];
  // kept[i][j]: the most lines a from i and b from j have in common, in order
  const kept = Array.from({ length: a.length + 1 }, () => new Uint32Array(b.length + 1));
  const at = (i: number, j: number): number => kept[i]?.[j] ?? 0;
  for (let i = a.length - 1; i >= 0; i--) {
    const row = kept[i] as Uint32Array;
    for (let j = b.length - 1; j >= 0; j--) row[j] = a[i] === b[j] ? at(i + 1, j + 1) + 1 : Math.max(at(i + 1, j), at(i, j + 1));
  }
  const out: Change[] = [];
  let i = 0;
  let j = 0;
  while (i < a.length || j < b.length) {
    if (i < a.length && j < b.length && a[i] === b[j]) {
      i++;
      j++;
    } else if (i < a.length && (j === b.length || at(i + 1, j) >= at(i, j + 1))) out.push(removed(a[i++] ?? ""));
    else out.push(added(b[j++] ?? ""));
  }
  return out;
}
