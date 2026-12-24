// One devbox limit's form on the Settings page (dollars, or how many at once): save one, go back to
// the server's value, and say yes once more to a large raise (the server decides what is large: 409 with confirmNeeded).

import { APIError } from "../api/client";
import { saveDevboxMaxActive, saveDevboxSpendLimit } from "../api/devboxes";
import type { DevboxLargeActiveRaise, DevboxLargeRaise } from "../api/types.gen";

/** The dollars typed, null for an empty field (the server's value), or what is wrong with it. */
export function parseUSD(text: string): number | null | string {
  const t = text.trim();
  if (t === "") return null;
  const m = /^\$?((?:\d+|\d{1,3}(?:,\d{3})+)?(?:\.\d{1,2})?)$/.exec(t);
  const v = m?.[1] ? Number(m[1].replaceAll(",", "")) : NaN;
  if (!Number.isFinite(v)) return "Give an amount in dollars, such as 25 or 12.50.";
  if (v <= 0) return "Give an amount in dollars above $0. Empty the field for the server's value.";
  return v;
}

function usd(v: number): string {
  return "$" + v.toLocaleString("en-US", { minimumFractionDigits: 2, maximumFractionDigits: 2 });
}

/** The whole number typed, null for an empty field (the server's value), or what is wrong with it. */
export function parseCount(text: string): number | null | string {
  const t = text.trim();
  if (t === "") return null;
  if (!/^\d+$/.test(t) || Number(t) < 1) return "Give a whole number of devboxes, 1 or more. Empty the field for the server's value.";
  return Number(t);
}

/** The body of the 409 that asks to confirm a large raise. */
function confirmBody(err: unknown): unknown {
  if (!(err instanceof APIError) || err.status !== 409) return null;
  return (err.body as { confirmNeeded?: boolean } | null)?.confirmNeeded ? err.body : null;
}

interface Unit {
  parse(text: string): number | null | string;
  save(value: number | null, confirm: boolean): Promise<unknown>;
  raise(body: unknown): string;
}

function dollars(limit: string): Unit {
  return {
    parse: parseUSD,
    save: (value, confirm) => saveDevboxSpendLimit(limit, confirm ? { usd: value, confirm } : { usd: value }),
    raise: (body) => {
      const r = body as DevboxLargeRaise;
      return `from ${usd(r.fromUsd)} to ${usd(r.toUsd)}`;
    },
  };
}

const devboxes: Unit = {
  parse: parseCount,
  save: (value, confirm) => saveDevboxMaxActive(confirm ? { count: value, confirm } : { count: value }),
  raise: (body) => {
    const r = body as DevboxLargeActiveRaise;
    return `from ${r.from} to ${r.to} devboxes at once`;
  },
};

/** Makes a form[data-limit] work; saved runs once the server has the new limit. */
export function mountLimit(form: HTMLFormElement, saved: () => void): void {
  const limit = form.dataset.limit ?? "";
  const unit = limit === "active" ? devboxes : dollars(limit);
  const input = form.querySelector<HTMLInputElement>("input");
  const ask = form.querySelector<HTMLElement>(".limit-confirm");
  const askText = form.querySelector<HTMLElement>("[data-confirm-text]");
  const progress = form.querySelector<HTMLElement>(".progress");
  if (!input || !ask || !askText || !progress) return;
  const before = input.value;
  // the value the question on screen is about: confirming sends this, not what the field says now
  let asked: { value: number | null } | null = null;

  const say = (text: string, kind: "" | "meta" | "warn"): void => {
    progress.textContent = text;
    progress.className = kind ? `progress ${kind}` : "progress";
  };
  const drop = (): void => {
    asked = null;
    ask.hidden = true;
  };
  const buttons = (disabled: boolean): void => {
    for (const b of form.querySelectorAll("button")) b.disabled = disabled;
  };

  const send = async (value: number | null, confirm: boolean): Promise<void> => {
    drop();
    say("Saving…", "meta");
    buttons(true);
    try {
      await unit.save(value, confirm);
      saved();
    } catch (err) {
      const raise = confirmBody(err);
      if (raise) {
        asked = { value };
        askText.textContent = `This raises the limit ${unit.raise(raise)}. Are you sure?`;
        ask.hidden = false;
        say("", "");
      } else {
        say(err instanceof Error ? err.message.trim() : String(err), "warn");
      }
    } finally {
      buttons(false);
    }
  };

  form.addEventListener("submit", (e) => {
    e.preventDefault();
    const value = unit.parse(input.value);
    if (typeof value === "string") {
      drop();
      say(value, "warn");
      return;
    }
    void send(value, false);
  });
  input.addEventListener("input", drop);
  form.addEventListener("click", (e) => {
    const act = (e.target as Element | null)?.closest<HTMLElement>("[data-act]")?.dataset.act;
    if (act === "clear") void send(null, false);
    if (act === "confirm" && asked) void send(asked.value, true);
    if (act === "cancel") {
      drop();
      input.value = before;
    }
  });
}
