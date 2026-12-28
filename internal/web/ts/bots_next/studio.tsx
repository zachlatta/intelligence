// The page that makes a bot, and the one that changes how a bot looks: its character, large and
// alive, over its name, its shape and its colour. All else has a default, and waits under Advanced.

import { useEffect, useRef, useState, type FormEvent, type ReactNode, type RefObject } from "react";
import { fetchJSON } from "../api/client";
import type { Bot, BotPatch, BotRosterRow, BotSpec } from "../api/types.gen";
import { botPatch, botSpec, sharesCheckout, slugify } from "../bots/logic";
import { browserTz, Field, FIELDS, formValues, ModelFields, useChoices, type Defaults } from "./forms";
import { BotMascot } from "./mascot";
import { COLORS, lookOf, SHAPE_NAMES, type Look } from "./mascot_shapes";
import { tapTime } from "./openings";
import { cx, Dialog, IconButton, useApp, useEngine } from "./ui";
import { refresh } from "./workspace_data";

/** A character is happy for this long after it is picked. */
const HAPPY_MS = 900;
const SHAPE_LABELS: Record<Look["shape"], string> = {
  orb: "Orb", cloud: "Cloud", squircle: "Square", spark: "Spark", clover: "Clover", heart: "Heart", flower: "Flower", drop: "Drop",
  pill: "Pill", tri: "Triangle", house: "House", burst: "Star", hex: "Hexagon", flake: "Snowflake",
};

/** useHappy is a mood that turns happy for a moment at each cheer, and beat, which starts its bounce again. */
function useHappy(): { mood: "idle" | "happy"; beat: number; cheer: () => void } {
  const [beat, setBeat] = useState(0);
  const [happy, setHappy] = useState(false);
  useEffect(() => {
    if (!beat) return;
    setHappy(true);
    const timer = setTimeout(() => setHappy(false), HAPPY_MS);
    return () => clearTimeout(timer);
  }, [beat]);
  return { mood: happy ? "happy" : "idle", beat, cheer: () => setBeat((n) => n + 1) };
}

interface StudioProps {
  title: string;
  action: string; // what the button at the end does
  doing: string; // and says while it does
  name: string;
  setName: (name: string) => void;
  look: Look;
  pick: (part: Partial<Look>) => void;
  ready: boolean;
  busy: boolean;
  problem: string;
  form: RefObject<HTMLFormElement | null>;
  onSubmit: () => void;
  onClose: () => void;
  children?: ReactNode;
  advanced: ReactNode;
}

function Studio(p: StudioProps): ReactNode {
  const engine = useEngine();
  const { mood, beat, cheer } = useHappy();
  const pick = (part: Partial<Look>): void => {
    engine.haptics.play("tick");
    p.pick(part);
    cheer();
  };
  const submit = (e: FormEvent): void => {
    e.preventDefault();
    if (p.ready && !p.busy) p.onSubmit();
  };
  return (
    <Dialog label={p.title} onClose={p.onClose} className="studio">
      <form ref={p.form} onSubmit={submit} className="flex h-full flex-col" data-studio>
        <header className="flex shrink-0 items-center gap-3 px-4 pb-1 pt-[calc(.75rem+env(safe-area-inset-top,0px))]">
          <IconButton icon="close" label="Close" onClick={p.onClose} className="bg-raised" />
          <h2 className="text-[17px] font-semibold">{p.title}</h2>
        </header>
        <div className="min-h-0 flex-1 overflow-y-auto overscroll-contain px-4 pb-6">
          <div className="studio-hero"><BotMascot look={p.look} size={132} mood={mood} beat={beat} seed="studio" /></div>
          <input name="name" className="studio-name" required maxLength={200} aria-label="Name" placeholder="Name your Bot" autoComplete="off" enterKeyHint="done"
            value={p.name} onChange={(e) => p.setName(e.target.value)} data-autofocus />
          <div role="radiogroup" aria-label="Shape" className="mx-auto mt-6 flex max-w-80 flex-wrap justify-center gap-1">
            {SHAPE_NAMES.map((shape) => (
              <label key={shape} className="studio-pick h-14 w-[60px]" title={SHAPE_LABELS[shape]}>
                <input type="radio" name="shape" value={shape} aria-label={SHAPE_LABELS[shape]} checked={shape === p.look.shape} onChange={() => pick({ shape })} />
                <BotMascot look={{ shape, color: p.look.color }} size={38} picked={shape === p.look.shape} />
              </label>
            ))}
          </div>
          <div role="radiogroup" aria-label="Colour" className="mx-auto mt-5 flex max-w-[21rem] flex-wrap justify-center gap-x-2 gap-y-1">
            {COLORS.map((color) => (
              <label key={color} className="studio-pick size-12" title={color}>
                <input type="radio" name="color" value={color} aria-label={color} checked={color === p.look.color} onChange={() => pick({ color })} />
                <span className="studio-dot" data-color={color} style={{ background: `var(--mascot-${color})` }} />
              </label>
            ))}
          </div>
          {p.children}
          <details className="mt-5 rounded-2xl border border-solid border-line px-4">
            <summary className="tap py-2.5 font-medium text-fg-2" onClick={() => engine.haptics.play("tick")}>Advanced</summary>
            <div className="flex flex-col gap-4 pb-4 pt-1">{p.advanced}</div>
          </details>
        </div>
        <div className="studio-foot shrink-0 px-4 pb-[calc(1rem+env(safe-area-inset-bottom,0px))] pt-1">
          {p.problem && <p role="alert" className="mb-2 text-center text-red wrap-anywhere">{p.problem}</p>}
          <button type="submit" disabled={!p.ready || p.busy} aria-busy={p.busy}
            className={cx("flex h-13 w-full items-center justify-center gap-2.5 rounded-full bg-accent text-[16px] font-semibold text-on-accent", !p.busy && "disabled:opacity-45")}>
            {p.busy && <span className="studio-spinner" aria-hidden="true" />}{p.busy ? p.doing : p.action}
          </button>
        </div>
      </form>
    </Dialog>
  );
}

const STARTERS: [string, string][] = [["chief-of-staff", "🧭 Chief of Staff"], ["home-monitor", "🏠 Monitor"], ["blank", "🤖 Blank"]];

/** firstLook is what the page starts with: another shape and colour for each bot there is, so that two made in a row do not look alike. */
function firstLook(bots: number): Look {
  return { shape: SHAPE_NAMES[(2 + bots * 5) % SHAPE_NAMES.length] ?? "orb", color: COLORS[1 + ((6 + bots * 4) % (COLORS.length - 2))] ?? "blue" };
}

export function NewBot({ onClose }: { onClose: () => void }): ReactNode {
  const engine = useEngine();
  const hasPrimary = useApp((s) => s.roster.some((b) => b.primary && !b.archived));
  const bootRev = useApp((s) => s.bootRev);
  const presets = engine.boot.presets;
  const [preset, setPreset] = useState(presets[0]);
  const [name, setName] = useState("");
  const [slug, setSlug] = useState<string | null>(null); // null until edited: made from the name
  const [emoji, setEmoji] = useState(presets[0]?.emoji ?? "");
  const [role, setRole] = useState(presets[0]?.role ?? "");
  const [primary, setPrimary] = useState(false);
  const [start] = useState(() => firstLook(engine.store.get().roster.length));
  const [picked, setPicked] = useState<Partial<Look>>({});
  const [ownerMain, setOwnerMain] = useState(true);
  const [checkout, setCheckout] = useState({ runtime: "paseo", repo: "", repoUrl: "" });
  const shares = sharesCheckout(checkout);
  const look: Look = { ...(primary ? lookOf({ slug: "", primary }) : start), ...picked };
  useEffect(() => {
    if (!preset && presets[0]) {
      setPreset(presets[0]);
      if (!emoji) setEmoji(presets[0].emoji);
      if (!role) setRole(presets[0].role);
    }
  }, [bootRev, preset, presets, emoji, role]);
  const choices = useChoices();
  const [busy, setBusy] = useState(false);
  const [problem, setProblem] = useState("");
  const form = useRef<HTMLFormElement>(null);
  const choose = (key: string): void => {
    const next = presets.find((p) => p.key === key);
    if (!next) return;
    if (next.key !== preset?.key) engine.haptics.play("tick");
    if (role === "" || role === preset?.role) setRole(next.role); // keep what was written
    setEmoji(next.emoji);
    setPreset(next);
  };
  const create = async (): Promise<void> => {
    if (!form.current) return;
    const tapped = tapTime();
    setBusy(true);
    setProblem("");
    try {
      const values = { ...formValues(form.current, preset?.template), avatarShape: look.shape, avatarColor: look.color };
      const b = await fetchJSON<Bot, BotSpec>("POST", "/api/bots", botSpec(values, browserTz()), { redirectOnUnauthorized: true });
      await engine.created(b, tapped);
    } catch (err) {
      setProblem(err instanceof Error ? err.message : String(err));
      setBusy(false);
    }
  };
  return (
    <Studio title="Create new Bot" action="Create" doing="Creating…" name={name} setName={setName} look={look} pick={(part) => setPicked({ ...picked, ...part })}
      ready={name.trim() !== "" && typeof choices !== "string"} busy={busy} problem={problem} form={form} onSubmit={() => void create()} onClose={onClose}
      advanced={<>
        <div>
          <label htmlFor="new-bot-role">What should this bot do?</label>
          <div role="group" aria-label="Starter templates" className="mb-2 flex flex-wrap gap-1.5">
            {STARTERS.map(([key, label]) => (
              <button key={key} type="button" aria-pressed={preset?.key === key} onClick={() => choose(key)}
                className={cx("tap rounded-full border border-solid px-3 py-1 text-[13px]", preset?.key === key ? "border-accent bg-raised font-medium" : "border-line-strong")}>{label}</button>
            ))}
          </div>
          <textarea id="new-bot-role" name="role" rows={3} maxLength={2000} className="min-h-0" placeholder="Describe what it tracks, helps with, or watches in plain language…" value={role} onChange={(e) => setRole(e.target.value)} />
        </div>
        <div className="flex flex-col gap-1">
          <label className="check"><input type="checkbox" name="ownerMain" checked={!shares && ownerMain} disabled={shares} onChange={(e) => { engine.haptics.play("tick"); setOwnerMain(e.target.checked); }} /> Only you and the bot in the main chat (it does its other work in the background, and posts here when it needs you)</label>
          {shares && <p className="meta pl-6">Off while a repository is attached on V1 Paseo: its turns share one checkout, so two cannot edit it at once.</p>}
        </div>
        <input type="hidden" name="commsShown" />
        <label className="check"><input type="checkbox" name="commsWakes" defaultChecked onChange={() => engine.haptics.play("tick")} /> Topics in Channels may wake it. Off: no topic wakes it, not even you, and its instructions do not mention Channels</label>
        <Field label="Starter preset"><select value={preset?.key} onChange={(e) => choose(e.target.value)}>{presets.map((p) => <option key={p.key} value={p.key}>{p.label}</option>)}</select></Field>
        <div className={FIELDS}>
          <Field label="Slug" hint="its address"><input name="slug" className="mono" pattern="[a-z0-9][a-z0-9\-]{0,47}" placeholder="auto-generated" value={slug ?? (name ? slugify(name) : "")} onChange={(e) => setSlug(e.target.value || null)} /></Field>
          <Field label="Emoji" hint="where its character is not shown"><input name="emoji" maxLength={16} value={emoji} onChange={(e) => setEmoji(e.target.value)} /></Field>
        </div>
        <ModelFields now={{}} choices={choices} isNew events={{
          onRuntime: (runtime) => setCheckout((c) => ({ ...c, runtime })),
          onRepo: (repo) => setCheckout((c) => ({ ...c, repo })),
          onRepoUrl: (repoUrl) => setCheckout((c) => ({ ...c, repoUrl })),
        }} />
      </>}>
      {!hasPrimary && (
        <label className="check mt-5"><input type="checkbox" name="primary" checked={primary} onChange={(e) => { engine.haptics.play("tick"); setPrimary(e.target.checked); }} /> Primary bot (your Chief of Staff; pinned first and knows your live bot roster)</label>
      )}
    </Studio>
  );
}

/** changes is what of the settings form's body is not as it was: nothing else is sent, so nothing else can be undone by it. */
function changes(was: BotPatch, is: BotPatch): BotPatch {
  const before = was as Record<string, unknown>;
  return Object.fromEntries(Object.entries(is).filter(([key, value]) => JSON.stringify(value) !== JSON.stringify(before[key])));
}

/** EditBot changes a bot's name and character; now is what its settings say. */
export function EditBot({ bot, now, onClose }: { bot: BotRosterRow; now: Defaults; onClose: () => void }): ReactNode {
  const engine = useEngine();
  const [name, setName] = useState(now.name ?? bot.name);
  const [picked, setPicked] = useState<Partial<Look>>({});
  const look: Look = { ...lookOf(bot), ...picked };
  const choices = useChoices();
  const [busy, setBusy] = useState(false);
  const [problem, setProblem] = useState("");
  const form = useRef<HTMLFormElement>(null);
  const [first] = useState(now); // the fields start with it
  const start = useRef<BotPatch | null>(null); // the form's body with nothing changed, once it has all its fields
  const loaded = typeof choices !== "string";
  useEffect(() => {
    if (!loaded || start.current || !form.current) return;
    const values = formValues(form.current);
    start.current = botPatch({ ...values, name: first.name ?? "", emoji: first.emoji ?? "", role: first.role ?? "" }, browserTz());
  }, [loaded, first]);
  const save = async (): Promise<void> => {
    if (!form.current || !start.current) return;
    const patch = changes(start.current, botPatch(formValues(form.current), browserTz()));
    if (picked.shape) patch.avatarShape = picked.shape;
    if (picked.color) patch.avatarColor = picked.color;
    setBusy(true);
    setProblem("");
    try {
      if (Object.keys(patch).length) {
        await fetchJSON<Bot, BotPatch>("PUT", `/api/bots/${encodeURIComponent(bot.id)}`, patch, { redirectOnUnauthorized: true });
        await refresh();
        engine.say("Saved.");
      }
      onClose();
    } catch (err) {
      setProblem(err instanceof Error ? err.message : String(err));
      setBusy(false);
    }
  };
  return (
    <Studio title="Edit Bot" action="Save" doing="Saving…" name={name} setName={setName} look={look} pick={(part) => setPicked({ ...picked, ...part })}
      ready={name.trim() !== "" && loaded} busy={busy} problem={problem} form={form} onSubmit={() => void save()} onClose={onClose}
      advanced={<>
        <Field label="Role"><textarea name="role" rows={3} maxLength={2000} className="min-h-0" defaultValue={first.role} /></Field>
        <Field label="Emoji" hint="where its character is not shown"><input name="emoji" maxLength={16} defaultValue={first.emoji} /></Field>
        <ModelFields now={first} choices={choices} />
      </>} />
  );
}
