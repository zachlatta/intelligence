// Tactile cues for the Bots Android app. The Android WebView injects window.IntelligenceHaptics
// (WebViewConfigurator.kt) for the server's own origin in the main frame only. Everywhere else
// (desktop, browsers, iPhone, older app builds, iframes) calls are silent no-ops and never throw.

import { browserStore, type KeyValue } from "./memory";

/** Fixed wire names accepted by the Android haptics bridge. */
export type HapticCue = "tick" | "confirm" | "reject" | "long_press";

const VALID_CUES: ReadonlySet<string> = new Set<HapticCue>(["tick", "confirm", "reject", "long_press"]);
const SEEN_KEY = "bots-next:haptics-seen";
const MAX_SEEN = 200;

export interface HapticsBridge {
  postMessage: (cue: string) => void;
}

export interface HapticsOptions {
  session?: KeyValue;
  bridge?: () => HapticsBridge | undefined;
}

function defaultBridge(): HapticsBridge | undefined {
  return (globalThis as { IntelligenceHaptics?: HapticsBridge }).IntelligenceHaptics;
}

/**
 * Haptics sends named cues to the native bridge and remembers which action+cue pairs have already
 * played (also across reloads via sessionStorage) so one action gives each feel at most once.
 */
export class Haptics {
  private readonly session: KeyValue;
  private readonly bridge: () => HapticsBridge | undefined;
  private readonly seen: Set<string>;

  constructor(opts: HapticsOptions = {}) {
    this.session = opts.session ?? browserStore(() => sessionStorage);
    this.bridge = opts.bridge ?? defaultBridge;
    const saved = this.session.read<unknown>(SEEN_KEY);
    const items = Array.isArray(saved) ? saved.filter((x): x is string => typeof x === "string") : [];
    this.seen = new Set(items.slice(-MAX_SEEN));
  }

  /** play sends cue to the Android bridge if present; silent no-op otherwise. */
  play(cue: HapticCue): boolean {
    if (!VALID_CUES.has(cue)) return false;
    const target = this.bridge();
    if (!target || typeof target.postMessage !== "function") return false;
    try {
      target.postMessage(cue);
      return true;
    } catch {
      return false;
    }
  }

  /** once plays cue at most once for key (persisted across reloads and shared across views). */
  once(key: string, cue: HapticCue): boolean {
    if (!key || !VALID_CUES.has(cue)) return false;
    const token = `${key}:${cue}`;
    if (this.seen.has(token)) return false;
    this.seen.add(token);
    while (this.seen.size > MAX_SEEN) {
      const oldest = this.seen.values().next().value;
      if (oldest === undefined) break;
      this.seen.delete(oldest);
    }
    this.session.write(SEEN_KEY, [...this.seen]);
    return this.play(cue);
  }
}
