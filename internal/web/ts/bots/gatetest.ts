// Test gate (README, Bots: Routines): runs a routine's gate command once on the bot's host, with no
// model, firing or turn, and shows what it said: the verdict a scheduled slot would act on, whether
// its last line was valid JSON, wakeAgent, the exit code, and its stdout and stderr. A routine's
// button tests its saved gate (POST .../routines/{rid}/test-gate); the routine form's tests the
// command being written (POST .../test-gate {"gateCommand"}), before it is saved.

import { fetchJSON } from "../api/client";
import type { BotGateTest, BotGateTestRequest } from "../api/types.gen";

type Say = (text: string, warn?: boolean) => void;

function el<K extends keyof HTMLElementTagNameMap>(tag: K, text = "", className = ""): HTMLElementTagNameMap[K] {
  const e = document.createElement(tag);
  if (text) e.textContent = text;
  if (className) e.className = className;
  return e;
}

/** verdict is what a scheduled slot would do with res, and its badge colour. */
function verdict(res: BotGateTest): [string, string] {
  if (!res.ok) return ["Fails: the routine would not run", "red"];
  return res.wakeAgent ? ["Wakes the agent", "blue"] : ["Skips: no model run", "green"];
}

/** gateTestView renders a gate test's answer. */
export function gateTestView(res: BotGateTest): HTMLElement {
  const box = el("div", "", "gate-result");
  const head = el("p");
  const [label, color] = verdict(res);
  const badge = el("span", label, "badge " + color);
  badge.dataset.gateVerdict = "";
  const facts = [res.validJson ? "valid JSON" : "not valid JSON", `wakeAgent ${res.wakeAgent}`, `exit ${res.exitCode}`];
  if (res.durationMs) facts.push(`${res.durationMs} ms`);
  if (res.host) facts.push(`on ${res.host}`);
  head.append(badge, " ", el("span", facts.join(" · "), "meta"));
  box.append(head);
  if (res.error) box.append(el("p", res.error, "warn"));
  if (res.summary) box.append(el("p", res.summary));
  if (res.data !== null && res.data !== undefined) box.append(el("pre", JSON.stringify(res.data)));
  for (const [name, text] of [["stdout", res.stdout], ["stderr", res.stderr]] as const) {
    const d = el("details");
    d.open = name === "stderr" ? text !== "" : !res.ok;
    d.append(el("summary", name, "meta"));
    const pre = el("pre", text || "(empty)");
    pre.dataset[name === "stdout" ? "gateStdout" : "gateStderr"] = "";
    d.append(pre);
    box.append(d);
  }
  return box;
}

/** testGate runs one gate test and shows its answer in out. */
async function testGate(url: string, body: BotGateTestRequest | Record<string, never>, button: HTMLButtonElement, out: HTMLElement | null,
  say: Say): Promise<void> {
  button.disabled = true;
  const was = button.textContent;
  button.textContent = "Testing…";
  try {
    const res = await fetchJSON<BotGateTest, BotGateTestRequest | Record<string, never>>("POST", url, body, { redirectOnUnauthorized: true });
    if (out) {
      out.replaceChildren(gateTestView(res));
      out.hidden = false;
    }
  } catch (err) {
    say(err instanceof Error ? err.message : String(err), true);
  } finally {
    button.disabled = false;
    button.textContent = was;
  }
}

/** mountGateTests wires every Test gate button in root to the bot at base (/api/bots/{id}). */
export function mountGateTests(root: HTMLElement, base: string, say: Say): void {
  root.querySelectorAll<HTMLButtonElement>("[data-test-gate]").forEach((b) =>
    b.addEventListener("click", () => {
      const routine = b.dataset.testGate ?? "";
      const scope = b.closest<HTMLElement>("form, [data-routine]");
      const out = scope?.querySelector<HTMLElement>("[data-gate-result]") ?? null;
      if (routine) {
        void testGate(`${base}/routines/${encodeURIComponent(routine)}/test-gate`, {}, b, out, say);
        return;
      }
      const input = b.closest("form")?.querySelector<HTMLInputElement>("[name=gateCommand]");
      const gateCommand = input?.value.trim() ?? "";
      if (!gateCommand) {
        say("Write a gate command to test first.", true);
        return;
      }
      void testGate(`${base}/test-gate`, { gateCommand }, b, out, say);
    }),
  );
}
