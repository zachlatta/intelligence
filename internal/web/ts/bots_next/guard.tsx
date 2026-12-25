// What shows when the app fails to draw. React takes the whole app away then, which was a black page.

import { Component, type ErrorInfo, type ReactNode } from "react";
import { reportPageError } from "../api/client";
import type { PageErrorReport } from "../api/types.gen";
import { fromServer } from "./offline_cache";

const RETRY_MS = 1000; // by then the streams have sent what is new
const AGAIN_MS = 60_000; // it tries by itself once in this long

/**
 * safeMessage is what an error says without what it may quote, such as the text that could not be
 * parsed: from the first quote on it is cut, but for a quoted name of the code ('items').
 */
export function safeMessage(error: unknown): string {
  if (!(error instanceof Error)) return "not an Error";
  let out = "";
  for (let rest = error.message; rest;) {
    const at = rest.search(/["'`“‘]|https?:/);
    const name = at < 0 ? null : /^'[\w$.]+'/.exec(rest.slice(at));
    if (at < 0) { out += rest; break; }
    out += rest.slice(0, at) + (name ? name[0] : "…");
    if (!name) break;
    rest = rest.slice(at + name[0].length);
  }
  return `${error.name}: ${out}`.slice(0, 300);
}

/** componentOf is the components it failed in, innermost first, from React's component stack. */
export function componentOf(stack: string | null | undefined): string {
  const names = (stack ?? "").split("\n").map((line) => /^\s*(?:at )?([A-Z_$][\w$]*)/.exec(line)?.[1]).filter(Boolean);
  return names.slice(0, 5).join(" < ").slice(0, 300);
}

/** Guard draws the app again by itself once when it fails, and else says so with a Reload button. */
export class Guard extends Component<{ version: () => string; children: ReactNode }, { failed: boolean }> {
  override state = { failed: false };
  private triedAt = -Infinity;
  private timer: ReturnType<typeof setTimeout> | undefined;

  static getDerivedStateFromError(): { failed: boolean } {
    return { failed: true };
  }

  override componentDidCatch(error: unknown, info: ErrorInfo): void {
    const report: PageErrorReport = { message: safeMessage(error), component: componentOf(info.componentStack), version: this.props.version().slice(0, 100) };
    reportPageError(report).catch(() => {});
    if (performance.now() - this.triedAt < AGAIN_MS) return;
    this.triedAt = performance.now();
    clearTimeout(this.timer);
    this.timer = setTimeout(() => this.setState({ failed: false }), RETRY_MS);
  }

  override componentWillUnmount(): void {
    clearTimeout(this.timer);
  }

  override render(): ReactNode {
    if (!this.state.failed) return this.props.children;
    return (
      <div role="alert" data-broken className="flex h-full items-center justify-center gap-3 bg-bg p-4 text-fg">
        Bots could not be shown. <button type="button" className="btn" onClick={() => void fromServer()}>Reload</button>
      </div>
    );
  }
}

/** Failed stands for an app that could not even start: its Guard says so. */
export function Failed({ error }: { error: unknown }): ReactNode {
  throw error;
}
