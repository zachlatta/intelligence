// What the page gives the app to start from (#bots-next-data), made whole. The page can be older
// than this script: a browser may show one it kept. So nothing in it is trusted to be there. No DOM.

import type { BotRosterRow, BotsNextBoot, BotsNextPreset, NeedsYou, NeedsYouRow } from "../api/types.gen";

// Every field has its default here, or this does not compile; but outliner and pdwReview, which are not there when there is none.
const BOOT: Required<Omit<BotsNextBoot, "outliner" | "pdwReview">> = {
  version: "", account: "", roster: { bots: [] }, needs: { items: [], total: 0, recent: 0 }, presets: [], dictation: "", pingMs: 30_000,
};
const NEEDS: Required<Omit<NeedsYou, "groupResults">> = BOOT.needs;
// A zero exposure revision is omitted, as on older pages. The first page has no card.
const NEED: Required<Omit<NeedsYouRow, "card" | "exposureRevision" | "passReason">> = {
  kind: "", id: "", botId: "", threadId: "", asker: "", askerKind: "", askerVerified: false, askerRunId: "", askerHost: "", askerClaimed: "",
  reason: "", operation: "", groupKey: "", groupCount: 0, botUpdate: null, text: "", action: "", revision: 0, askedAt: "", older: false,
  adviceBotName: "", adviceVerdict: "", adviceReason: "", adviceAboutSelf: false, fromPrimaryBot: false, waiting: 0, link: "",
  postId: "", postBotName: "", postText: "", postRequestId: "",
};
const PRESET: Required<BotsNextPreset> = { key: "", label: "", template: "", emoji: "", role: "" };
const BOT: Required<BotRosterRow> = {
  id: "", slug: "", name: "", avatar: "", tone: 0, avatarShape: "", avatarColor: "", role: "", status: "", archived: false, primary: false, label: "", unread: 0, preview: "",
  lastMessageRole: "", lastMessageAt: null, fromOwner: false, sender: "", goalTitle: "", goalStatus: "", runningGoals: [], openGoals: 0, waiting: null, waitingGoals: 0,
  model: "", modelIsGroup: false, host: "", defaultThreadId: "",
};

const alike = (v: unknown, like: unknown): boolean =>
  like === null ? v !== undefined : v !== null && typeof v === typeof like && Array.isArray(v) === Array.isArray(like);

/** completeBoot is raw with a default for all it lacks; complete: it lacked nothing. */
export function completeBoot(raw: unknown): { boot: BotsNextBoot; complete: boolean } {
  let complete = true;
  const fill = <T extends object>(from: unknown, defaults: T): T => {
    const has = (typeof from === "object" ? from : null) as Partial<T> | null;
    const out = { ...defaults, ...has };
    for (const key of Object.keys(defaults) as (keyof T)[]) {
      if (alike(has?.[key], defaults[key])) continue;
      out[key] = defaults[key];
      complete = false;
    }
    return out;
  };
  /** whole is the rows that lack nothing. */
  const whole = <T extends object>(rows: T[], like: T): T[] => {
    const kept = rows.filter((r) => r && Object.keys(like).every((key) => alike(r[key as keyof T], like[key as keyof T])));
    if (kept.length < rows.length) complete = false;
    return kept;
  };
  const boot: BotsNextBoot = fill(raw, BOOT);
  const { bots } = fill(boot.roster, BOOT.roster);
  const needs = fill(boot.needs, NEEDS);
  return {
    boot: {
      ...boot,
      roster: { bots: bots.map((b) => fill(b, BOT)).filter((b) => b.id && b.slug && b.defaultThreadId) },
      needs: { ...needs, items: whole(needs.items, NEED) },
      presets: whole(boot.presets, PRESET),
      outliner: typeof boot.outliner === "string" ? boot.outliner : undefined,
      pdwReview: typeof boot.pdwReview === "string" ? boot.pdwReview : undefined,
    },
    complete,
  };
}
