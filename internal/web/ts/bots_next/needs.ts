// What the Needs you list shows: what the server says waits on the reader (its needs_you view), and
// the messages of theirs that were not sent, which only this browser knows of. No DOM.

import type { BotGroupResult, BotStreamCard, BotStreamPostRequest, NeedsYou, NeedsYouRow } from "../api/types.gen";
import { sqlLiteral } from "../bots/logic";
import type { OutMessage } from "./chatstate";

/** Need is one row: the server's, or a message this browser did not get to send. */
export interface Need extends NeedsYouRow {
  key: string;
  gone?: boolean; // no longer listed: it stays while its app holds what the reader changed
  lostFiles: boolean; // unsent, and its files are gone: it is sent again from its chat
}

/** As the server's rows: older ones are folded. */
const OLDER_MS = 7 * 24 * 60 * 60 * 1000;

/** needKey names a row; a proposal that was changed since is another one. */
export function needKey(n: Pick<NeedsYouRow, "kind" | "id" | "revision"> & { groupKey?: string }): string {
  if (n.kind === "proposal" && n.groupKey) return `group:${n.groupKey}`;
  return `${n.kind}:${n.id}:${n.revision}`;
}

/** rowKey names the place of a row, and of the review app in it. It stays through a new revision, and for a group of
 *  bot changes through a new first member: the app itself decides what then happens to its panel. */
export function rowKey(n: Pick<Need, "kind" | "id" | "key">): string {
  return n.key.startsWith("group:") ? n.key : `${n.kind}:${n.id}`;
}

/** steadyOrder is list with those that were there before (prev, by key) in the order they had. A frame that moves in the page loads again. */
export function steadyOrder<T>(prev: readonly string[], list: readonly T[], key: (x: T) => string): T[] {
  const at = new Map(prev.map((k, i) => [k, i]));
  const place = (x: T): number => at.get(key(x)) ?? -1;
  const known = list.filter((x) => place(x) >= 0).sort((a, b) => place(a) - place(b));
  let next = 0;
  return list.map((x) => (place(x) >= 0 ? known[next++]! : x));
}

/** keepHeld is lists with the rows whose apps hold what the reader changed (dirty, by rowKey), each in the list it was
 *  in when drawn: with the card it had when it now comes without one, and as gone when it is no longer listed. */
export function keepHeld(lists: NeedLists, dirty: Readonly<Record<string, true>>, drawn: ReadonlyMap<string, Need>): NeedLists {
  const left = new Set(Object.keys(dirty).filter((k) => drawn.get(k)?.card));
  if (!left.size) return lists;
  const all = [...lists.recent, ...lists.older].map((n) => {
    const was = left.delete(rowKey(n)) ? drawn.get(rowKey(n)) : undefined;
    return was ? { ...n, card: n.card ?? was.card, older: was.older } : n;
  });
  for (const k of left) all.push({ ...drawn.get(k)!, gone: true });
  const older = all.filter((n) => n.older);
  return { recent: all.filter((n) => !n.older), older, olderCount: lists.olderCount + older.length - lists.older.length };
}

function unsent(m: OutMessage, nameOf: (botId: string) => string, now: number): Need {
  const words = m.text.replace(/\s+/g, " ").trim() || m.files.join(", ");
  return {
    key: `unsent:${m.clientId}`, kind: "unsent", id: m.clientId, botId: m.botId, threadId: m.threadId, asker: `To ${nameOf(m.botId)}`,
    askerKind: "bot", askerVerified: true, askerRunId: "", askerHost: "", askerClaimed: "", reason: "", operation: "", groupKey: "", groupCount: 1, botUpdate: null,
    text: `Not sent: “${words.length > 200 ? `${words.slice(0, 200).trimEnd()}…` : words}”`, action: "retry", revision: 0,
    askedAt: m.createdAt, older: now - Date.parse(m.createdAt) > OLDER_MS,
    adviceBotName: "", adviceVerdict: "", adviceReason: "", adviceAboutSelf: false, fromPrimaryBot: false, waiting: 0, link: "", postId: "", postBotName: "", postText: "", postRequestId: "",
    lostFiles: m.lostFiles === true,
  };
}

/** answeredHere says whether the question a run's row shows was answered on this page: that one or a newer one. */
export function answeredHere(n: Pick<NeedsYouRow, "kind" | "id" | "action" | "exposureRevision">, answered: Readonly<Record<string, number>>): boolean {
  return n.kind === "run" && n.action === "answer" && n.exposureRevision !== undefined && n.exposureRevision <= (answered[n.id] ?? 0);
}

export interface NeedLists {
  recent: Need[];
  older: Need[];
  /** olderCount also counts those that the server left out of a very long list. */
  olderCount: number;
}

/** needLists is every row, newest first, without those settled here that the server has yet to drop. */
export function needLists(needs: NeedsYou, outbox: readonly OutMessage[], settled: Readonly<Record<string, true>>,
  nameOf: (botId: string) => string, now: number): NeedLists {
  const all = [
    ...needs.items.map((n): Need => ({ ...n, key: needKey(n), lostFiles: false })).filter((n) => !settled[n.key]),
    ...outbox.filter((m) => m.status === "failed").map((m) => unsent(m, nameOf, now)),
  ].sort((a, b) => Date.parse(b.askedAt) - Date.parse(a.askedAt));
  const older = all.filter((n) => n.older);
  return { recent: all.filter((n) => !n.older), older, olderCount: older.length + Math.max(0, needs.total - needs.items.length) };
}

/** The newest rows that always show; the rest wait behind Show more. */
export const NEEDS_SHOWN = 3;

export interface NeedFold {
  shown: Need[];
  hidden: number; // recent rows behind "Show N more"
  older: Need[];
  showOlder: boolean;
}

/** foldNeeds picks the rows to show (touched and active are by rowKey). One that the reader opened or pressed among the recent ones (touched) is never
 *  hidden from under them, nor is the list of older ones while they have it open or one of its rows is in use. */
export function foldNeeds(lists: NeedLists, by: { all: boolean; olderOpen: boolean; touched: Readonly<Record<string, true>>; active: (key: string) => boolean }): NeedFold {
  const aged = lists.older.filter((n) => by.touched[rowKey(n)]);
  const older = lists.older.filter((n) => !by.touched[rowKey(n)]);
  const shown = [...lists.recent.filter((n, i) => by.all || i < NEEDS_SHOWN || by.touched[rowKey(n)]), ...aged];
  const hidden = lists.recent.length + aged.length - shown.length;
  return { shown, hidden, older, showOlder: lists.olderCount > aged.length && (hidden === 0 || by.olderOpen || older.some((n) => by.active(rowKey(n)))) };
}

/** waited is how long a row has waited, in its biggest unit. */
export function waited(askedAt: string, now: number): { short: string; long: string } {
  const minutes = Math.max(0, Math.floor((now - Date.parse(askedAt)) / 60_000));
  const say = (n: number, unit: string): { short: string; long: string } => ({ short: `${n}${unit[0]}`, long: `${n} ${unit}${n === 1 ? "" : "s"}` });
  if (minutes < 1) return { short: "now", long: "less than a minute" };
  if (minutes < 60) return say(minutes, "minute");
  if (minutes < 48 * 60) return say(Math.floor(minutes / 60), "hour");
  return say(Math.floor(minutes / 1440), "day");
}

/** What a row that opens in place shows before it is settled: all that Approve would allow. */
export interface Preview {
  facts: [label: string, value: string][];
  textLabel: string;
  text: string; // whole, as it was written (or plain text for a run's ask)
  askEventId?: number; // for a waiting run's question: the ask event id the answer is bound to
  choices?: Choice[]; // the answers the run offered with that ask, each a button
}

export interface Choice {
  key: string;
  text: string;
}

/** askFormRe mirrors needs_you.go's askFormRe: strips a leading "**Blocked by:** <category>: " line. */
const ASK_FORM_RE = /^\s*\*\*blocked by:\*\*\s*[a-z-]+\s*(?:\(([^()\n]*)\)\s*$|\([^()\n]*\)\s*|:\s*)/i;

/** plainRunQuestion turns a run's raw Markdown ask note into clean whole plain text (no truncation),
 * preserving exact characters inside inline code spans and fenced code blocks and keeping link URLs visible. */
export function plainRunQuestion(raw: string): string {
  const withoutForm = raw.replace(ASK_FORM_RE, "$1").replace(/\r\n?/g, "\n");
  const lines = withoutForm.split("\n");
  const out: string[] = [];
  let fenceLen = 0;
  for (const line of lines) {
    if (fenceLen > 0) {
      const close = line.match(/^\s*(`{3,})\s*$/);
      if (close && close[1]!.length >= fenceLen) {
        fenceLen = 0;
        continue;
      }
      out.push(line);
      continue;
    }
    const open = line.match(/^\s*(`{3,})[^`]*$/);
    if (open) {
      fenceLen = open[1]!.length;
      continue;
    }
    const saved: string[] = [];
    const restore = (s: string): string => s.replace(/\uE000(\d+)\uE001/g, (_, idx: string) => saved[Number(idx)] ?? "");
    const stash = (s: string): string => `\uE000${saved.push(restore(s)) - 1}\uE001`;
    const countDelim = (s: string, d: string): number => {
      if (d === "*") return (s.replace(/\*\*/g, "").match(/\*/g) ?? []).length;
      if (d === "_") return (s.replace(/__/g, "").match(/_/g) ?? []).length;
      return s.split(d).length - 1;
    };
    const hasOpenDelim = (before: string, d: string): boolean => {
      if (d === "**") return /\*\*(?:\S|$)/.test(before.replace(/\*\*[^*]+\*\*/g, ""));
      if (d === "__") return /__(?:\S|$)/.test(before.replace(/__[^_]+__/g, ""));
      if (d === "~~") return /~~(?:\S|$)/.test(before.replace(/~~[^~]+~~/g, ""));
      if (d === "*") return /(?:^|[\s(])\*(?:\S|$)/.test(before.replace(/\*\*|__|~~/g, "").replace(/(^|[\s(])\*[^*\n]+\*(?=[\s).,!?:;]|$)/g, "$1"));
      return /(?:^|[\s(])_(?:\S|$)/.test(before.replace(/\*\*|__|~~/g, "").replace(/(^|[\s(])_[^_\n]+_(?=[\s).,!?:;]|$)/g, "$1"));
    };
    const masked = line
      .replace(/(`+)([\s\S]+?)\1/g, (_, _ticks: string, code: string) => stash(code))
      .replace(/^\s{0,3}#{1,6}\s+/, "")
      .replace(/^\s*>\s?/, "")
      .replace(/!\[([^\]]*)\]\(([^)]+)\)/g, (_, alt: string, url: string) => alt.trim() || stash(url.trim()))
      .replace(/\[([^\]]+)\]\(([^)]+)\)/g, (_, label: string, url: string) => {
        const l = label.trim();
        const u = url.trim();
        const uToken = stash(u);
        return l === u ? uToken : `${l} (${uToken})`;
      })
      .replace(/https?:\/\/[^\s<>()]+/g, (rawUrl: string, offset: number, full: string) => {
        const before = full.slice(0, offset);
        const punct = rawUrl.match(/([.,!?:;]+)$/);
        let url = punct ? rawUrl.slice(0, -punct[1]!.length) : rawUrl;
        let trail = punct ? punct[1]! : "";
        let peeled = true;
        while (peeled) {
          peeled = false;
          for (const d of ["**", "__", "~~", "*", "_"]) {
            if (url.endsWith(d) && hasOpenDelim(before, d) && countDelim(url, d) % 2 === 1) {
              url = url.slice(0, -d.length);
              trail = d + trail;
              peeled = true;
              break;
            }
          }
        }
        return stash(url) + trail;
      });
    const stripped = restore(
      masked
        .replace(/\*\*([^*]+)\*\*/g, "$1")
        .replace(/__([^_]+)__/g, "$1")
        .replace(/(^|[\s(])\*([^*\n]+)\*(?=[\s).,!?:;]|$)/g, "$1$2")
        .replace(/(^|[\s(])_([^_\n]+)_(?=[\s).,!?:;]|$)/g, "$1$2")
        .replace(/~~([^~]+)~~/g, "$1")
        .replace(/\\([\\`*_{}[\]()#+\-.!])/g, "$1"),
    ).trimEnd();
    out.push(stripped);
  }
  return out.join("\n").replace(/\n{3,}/g, "\n\n").trim();
}

/** previewQuery reads it. A proposal that was changed since the row was shown has no answer. */
export function previewQuery(n: Pick<Need, "kind" | "id" | "revision">): string {
  const id = sqlLiteral(n.id);
  if (n.kind === "permission") return `SELECT title, detail FROM needs_you WHERE kind = 'permission' AND id = ${id}::uuid`;
  if (n.kind === "run") return `SELECT n.title, n.detail, coalesce((SELECT max(e.id) FROM workflow_run_events e WHERE e.run_id = n.id AND e.kind = 'ask'), 0),
(SELECT e.choices::text FROM workflow_run_events e WHERE e.run_id = n.id AND e.kind = 'ask' ORDER BY e.id DESC LIMIT 1) FROM needs_you n WHERE n.kind = 'run' AND n.id = ${id}::uuid AND n.action = 'answer'`;
  return `SELECT p.summary, p.input, p.before_state->>'name', p.repo, p.before_state->'definition'->'project'->>'mode', p.before_state->'definition'->'project'->>'directory',
p.host, p.before_state->'definition'->>'host', (SELECT count(*) FROM workflow_proposal_dependencies d WHERE d.proposal_id = p.id)
FROM workflow_proposals p WHERE p.id = ${id}::uuid AND p.revision = ${Math.trunc(n.revision)} AND p.status = 'pending'`;
}

/** choicesOf reads an ask's choices (workflow_run_events.choices), none when it has none. */
function choicesOf(raw: string): Choice[] {
  if (!raw) return [];
  try {
    const all: unknown = JSON.parse(raw);
    return Array.isArray(all) ? all.filter((c): c is Choice => typeof c?.key === "string" && typeof c?.text === "string") : [];
  } catch {
    return [];
  }
}

/** previewOf is previewQuery's answer, or null when what was asked is gone or was changed. */
export function previewOf(kind: string, rows: unknown[][]): Preview | null {
  const row = rows[0]?.map((v) => (v === null || v === undefined ? "" : String(v)));
  if (!row) return null;
  if (kind === "permission") return { facts: [["Asks", row[0] ?? ""]], textLabel: "Why", text: row[1] ?? "" };
  if (kind === "run") {
    const askEventId = Number(row[2] || 0);
    const choices = choicesOf(row[3] ?? "");
    return {
      facts: [["Run", row[0] ?? ""]],
      textLabel: "Question",
      text: plainRunQuestion(row[1] ?? ""),
      ...(Number.isFinite(askEventId) && askEventId > 0 ? { askEventId, ...(choices.length ? { choices } : {}) } : {}),
    };
  }
  const [summary = "", input = "", workflow = "", repo = "", mode = "", directory = "", host = "", ownHost = "", after = "0"] = row;
  const facts: Preview["facts"] = [
    ["What", summary],
    ["Workflow", workflow],
    ["Repository", repo || (mode === "fixed" && directory) || (mode === "map" ? "Chosen by the workflow from its list" : "Found by the workflow")],
    ["Computer", computer(host || ownHost)],
  ];
  if (Number(after) > 0) facts.push(["Starts", `after ${after === "1" ? "another run or request" : `${after} other runs or requests`}`]);
  return { facts, textLabel: "Prompt", text: input };
}

const computer = (host: string): string => (host === "auto" ? "Whichever is free" : host || "The workflow's own");

type RequestRef = Pick<BotStreamPostRequest, "kind" | "id">;

/** holdsRequest says whether a row is the one of a request: its own, or that of the group of bot changes it is in. */
export function holdsRequest(n: NeedsYouRow, r: RequestRef): boolean {
  return n.kind === r.kind && (n.id === r.id || Boolean(n.botUpdate?.members.some((m) => m.proposalId === r.id)));
}

/** requestAlone is what a post's box says of the request it is about. A change to a bot is that bot's alone there, not
 *  its group's, and is read and settled on its page: a word about one bot must not settle the others. */
export function requestAlone<N extends NeedsYouRow>(n: N, r: RequestRef): N {
  const member = n.botUpdate?.members.find((m) => m.proposalId === r.id);
  if (!n.botUpdate || !member) return n;
  const changes = n.botUpdate.changes.map((c) => c.effect || `${c.label}: ${c.old} → ${c.new}`).join(" ");
  return { ...n, card: undefined, id: r.id, revision: member.revision, action: "review", text: `Change ${member.botName}: ${changes}`, groupKey: "", groupCount: 1, botUpdate: null };
}

/** cardURL is the page that shows all of an ask, and settles it. "" for one that has only its chat. */
export function cardURL(n: Pick<Need, "kind" | "id">): string {
  switch (n.kind) {
    case "schedule": return `/schedules/${encodeURIComponent(n.id)}`;
    case "proposal": return `/workflow-proposals/${encodeURIComponent(n.id)}`;
    case "permission": return `/agent-tokens#token-${encodeURIComponent(n.id)}`;
    case "run": return `/workflow-runs/${encodeURIComponent(n.id)}`;
    default: return "";
  }
}

/** A message can name any member, including one left waiting. Add the
 * decided siblings once, keeping the original cards in their own places. */
export function withGroupResults(cards: BotStreamCard[], results?: BotGroupResult[]): BotStreamCard[] {
  if (!results?.length || !cards.length) return cards;
  const proposal = (c: BotStreamCard): string => {
    if (c.server !== "intelligence" || c.resourceUri !== "ui://intelligence/review") return "";
    const id = c.structuredContent?.proposalId ?? c.structuredContent?.id;
    return typeof id === "string" ? id : "";
  };
  const ids = new Set(cards.map(proposal));
  const decided = new Map<string, BotStreamCard>();
  for (const group of results) {
    if (!group.members.some((id) => ids.has(id))) continue;
    for (const card of group.cards) decided.set(card.id, card);
  }
  if (!decided.size) return cards;
  const shown = cards.map((card) => {
    const result = decided.get(proposal(card));
    return result ? { ...result, id: card.id } : card;
  });
  return [...shown, ...[...decided.values()].filter((card) => !ids.has(card.id))];
}
