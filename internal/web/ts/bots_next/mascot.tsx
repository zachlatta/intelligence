// A bot's character: its shape in its colour, with eyes that blink and look about. The motion is
// mascot.css's, and only moves and scales, so that a list of them costs a phone next to nothing.

import { memo, useId, type ReactNode } from "react";
import { SHAPES, type Look } from "./mascot_shapes";

/** Mood is what a character's eyes and body do: idle blinks and looks about, thinking looks left and right and floats, happy bounces, paused sleeps. */
export type Mood = "idle" | "thinking" | "happy" | "paused";

/** From this size on a character has a sheen, and moves while idle. */
const LARGE = 40;
const EYE = { apart: 6.5, w: 6, h: 13 };

/** pace is when in its round a character is, and how long one takes, from its name: a list of them does not blink as one. */
function pace(seed: string): Record<string, string> {
  let n = 7;
  for (const c of seed) n = (n * 31 + c.charCodeAt(0)) % 9973;
  return { "--mascot-at": `-${(n % 97) / 8}s`, "--mascot-blink": `${4 + (n % 31) / 10}s`, "--mascot-look": `${10 + (n % 23) / 4}s` };
}

function Eye({ x, y, mood }: { x: number; y: number; mood: Mood }): ReactNode {
  if (mood === "happy") return <path d={`M${x - 4.4} ${y + 2.6}a4.4 5.4 0 0 1 8.8 0`} fill="none" stroke="var(--mascot-eye)" strokeWidth="4" strokeLinecap="round" />;
  if (mood === "paused") return <rect x={x - 4.5} y={y} width="9" height="3" rx="1.5" fill="var(--mascot-eye)" />;
  return <g className="mascot-curious"><rect className="mascot-lid" x={x - EYE.w / 2} y={y - EYE.h / 2} width={EYE.w} height={EYE.h} rx={EYE.w / 2} fill="var(--mascot-eye)" /></g>;
}

/**
 * BotMascot draws look, size pixels wide. seed (a slug) sets its own rhythm; picked draws a ring around its
 * outline; beat, a number that goes up, starts a bounce again. It says nothing to a screen reader: the bot's name is beside it.
 */
export const BotMascot = memo(function BotMascot({ look, size, mood = "idle", seed = "", picked = false, beat = 0, className = "" }: {
  look: Look; size: number; mood?: Mood; seed?: string; picked?: boolean; beat?: number; className?: string;
}): ReactNode {
  const sheen = `mascot-${useId().replace(/[^\w-]/g, "")}`;
  const { d, face: [x, y], tilt } = SHAPES[look.shape];
  const large = size >= LARGE;
  return (
    <svg viewBox="0 0 64 64" width={size} height={size} aria-hidden="true" data-mascot={look.shape} data-color={look.color} data-mood={mood}
      className={`mascot ${large ? "mascot-large " : ""}${className}`} style={pace(seed)}>
      {large && (
        <linearGradient id={sheen} x1="0" y1="0" x2="0" y2="1">
          <stop offset="0" stopColor="#fff" stopOpacity=".34" /><stop offset=".42" stopColor="#fff" stopOpacity="0" />
          <stop offset=".7" stopColor="#000" stopOpacity="0" /><stop offset="1" stopColor="#000" stopOpacity=".1" />
        </linearGradient>
      )}
      <g className="mascot-body" key={beat}>
        <g transform={`rotate(${tilt} 32 32)`}>
          {picked && <><path className="mascot-ring" d={d} /><path className="mascot-gap" d={d} /></>}
          <path className="mascot-shape" d={d} style={{ fill: `var(--mascot-${look.color})` }} />
          {large && <path d={d} fill={`url(#${sheen})`} />}
          <g className="mascot-gaze"><Eye x={x - EYE.apart} y={y} mood={mood} /><Eye x={x + EYE.apart} y={y} mood={mood} /></g>
        </g>
      </g>
    </svg>
  );
});
