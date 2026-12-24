// Bringing an archived bot back: the button (in its chat's banner and its settings), what will not
// come back with it, and the form for when another bot has its short name now.

import { useState, type FormEvent, type ReactNode } from "react";
import type { BotRosterRow } from "../api/types.gen";
import { Field } from "./forms";
import { cx, useApp, useEngine } from "./ui";
import { archivedQuery, useQuery } from "./workspace_data";

/** freeSlug is a short name for a second bot called slug: the first of slug-2, slug-3, ... that no live bot has. */
export function freeSlug(slug: string, roster: BotRosterRow[]): string {
  const taken = new Set(roster.filter((b) => !b.archived).map((b) => b.slug));
  for (let n = 2; ; n++) {
    const end = `-${n}`;
    const name = slug.slice(0, 48 - end.length) + end;
    if (!taken.has(name)) return name;
  }
}

/** archivedNote says in one line what will not come back as it was, from archivedQuery's row: "" when all does. */
export function archivedNote(row: unknown[] | undefined): string {
  if (!row) return "";
  const [kept, goals, access, routines] = [row[0] === true, Number(row[1]) > 0, Number(row[2]) > 0, Number(row[3]) > 0];
  const lost = goals && access ? "Its goals and its access" : goals ? "Its goals" : access ? "Its access" : "";
  return [
    !kept && `It was archived before its state was kept, so it comes back active and not the primary bot${routines ? ", with its routines paused" : ""}.`,
    lost && `${lost} must be given again.`,
  ].filter(Boolean).join(" ");
}

export function Unarchive({ bot, className, center = false }: { bot: BotRosterRow; className?: string; center?: boolean }): ReactNode {
  const engine = useEngine();
  const offline = useApp((s) => s.offlineUpdated !== "");
  const taken = useApp((s) => s.slugTaken[bot.id]);
  const note = archivedNote(useQuery(offline ? "" : archivedQuery(bot.id)).rows?.[0]);
  const [busy, setBusy] = useState(false);
  const bring = async (slug = ""): Promise<void> => {
    if (busy) return;
    setBusy(true);
    try {
      await engine.unarchive(bot, slug);
    } finally {
      setBusy(false);
    }
  };
  return (
    <div data-unarchive={bot.id} className={cx("flex flex-col gap-2", center && "items-center", className)}>
      {note && <p data-archived-note className="text-[13px] text-muted">{note}</p>}
      {taken ? <NewName key={taken} bot={bot} problem={taken} busy={busy} bring={(slug) => void bring(slug)} />
        : <button type="button" className={`btn primary ${center ? "" : "self-start"}`} disabled={busy || offline} onClick={() => void bring()}>{busy ? "Bringing it back…" : "Unarchive"}</button>}
    </div>
  );
}

/** NewName asks for another short name for the bot, as a live one has its own. */
function NewName({ bot, problem, busy, bring }: { bot: BotRosterRow; problem: string; busy: boolean; bring: (slug: string) => void }): ReactNode {
  const free = useApp((s) => freeSlug(bot.slug, s.roster));
  const [slug, setSlug] = useState(free);
  const submit = (e: FormEvent): void => {
    e.preventDefault();
    bring(slug.trim());
  };
  return (
    <form onSubmit={submit} aria-label="Bring it back under another short name" className="flex w-full max-w-[34rem] flex-col gap-2 text-left">
      <p role="alert" className="text-[13.5px] text-red">{problem}</p>
      <div className="flex flex-wrap items-end gap-2">
        <div className="min-w-0 flex-1 basis-40"><Field label="New short name" hint="its address">
          <input name="slug" className="mono" required maxLength={48} pattern="[a-z0-9][a-z0-9\-]{0,47}" autoCapitalize="none" autoCorrect="off" spellCheck={false} value={slug} onChange={(e) => setSlug(e.target.value)} />
        </Field></div>
        <button type="submit" className="btn primary" disabled={busy}>{busy ? "Bringing it back…" : "Unarchive"}</button>
      </div>
    </form>
  );
}
