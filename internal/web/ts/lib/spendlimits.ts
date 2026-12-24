// One spend limit's form on the Settings page: save an amount, go back to the server's value, and
// say yes once more to a large raise (the server decides what is large: 409 with confirmNeeded).

import { APIError } from "../api/client";
import { saveDevboxSpendLimit } from "../api/devboxes";
import type { DevboxLargeRaise } from "../api/types.gen";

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

function largeRaise(err: unknown): DevboxLargeRaise | null {
  if (!(err instanceof APIError) || err.status !== 409) return null;
  const body = err.body as Partial<DevboxLargeRaise> | null;
  return body?.confirmNeeded ? (body as DevboxLargeRaise) : null;
}

/** Makes a form[data-limit] work; saved runs once the server has the new limit. */
export function mountLimit(form: HTMLFormElement, saved: () => void): void {
  const limit = form.dataset.limit ?? "";
  const input = form.querySelector<HTMLInputElement>('input[name="usd"]');
  const ask = form.querySelector<HTMLElement>(".limit-confirm");
  const askText = form.querySelector<HTMLElement>("[data-confirm-text]");
  const progress = form.querySelector<HTMLElement>(".progress");
  if (!input || !ask || !askText || !progress) return;
  const before = input.value;
  // the amount the question on screen is about: confirming sends this, not what the field says now
  let asked: { usd: number | null } | null = null;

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

  const send = async (amount: number | null, confirm: boolean): Promise<void> => {
    drop();
    say("Saving…", "meta");
    buttons(true);
    try {
      await saveDevboxSpendLimit(limit, confirm ? { usd: amount, confirm } : { usd: amount });
      saved();
    } catch (err) {
      const raise = largeRaise(err);
      if (raise) {
        asked = { usd: amount };
        askText.textContent = `This raises the limit from ${usd(raise.fromUsd)} to ${usd(raise.toUsd)}. Are you sure?`;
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
    const amount = parseUSD(input.value);
    if (typeof amount === "string") {
      drop();
      say(amount, "warn");
      return;
    }
    void send(amount, false);
  });
  input.addEventListener("input", drop);
  form.addEventListener("click", (e) => {
    const act = (e.target as Element | null)?.closest<HTMLElement>("[data-act]")?.dataset.act;
    if (act === "clear") void send(null, false);
    if (act === "confirm" && asked) void send(asked.usd, true);
    if (act === "cancel") {
      drop();
      input.value = before;
    }
  });
}
