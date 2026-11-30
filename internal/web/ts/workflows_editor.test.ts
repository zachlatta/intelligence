import { describe, expect, test } from "bun:test";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { runScript } from "./testutil/dom.ts";

// The step inspector's model group chips, from ts/workflows_editor.ts. The editor's top level wires
// the whole page, so this runs only the helpers that build the chips: esc, V and modelTokenChips.
function editorSlice(start: string, end: string): string {
  const src = readFileSync(fileURLToPath(new URL("./workflows_editor.ts", import.meta.url)), "utf8");
  const i = src.indexOf(start);
  if (i < 0) throw new Error(`workflows_editor.ts: no ${JSON.stringify(start)}`);
  const j = src.indexOf(end, i);
  if (j < 0) throw new Error(`workflows_editor.ts: no ${JSON.stringify(end)} after ${JSON.stringify(start)}`);
  return new Bun.Transpiler({ loader: "ts" }).transformSync(src.slice(i, j));
}

describe("workflows_editor.ts", () => {
  test("model token chips", () => {
    const helpers = editorSlice("const escMap", "const vars =");
    const chips = editorSlice("const V =", "const KIND");
    const { modelTokenChips } = runScript(helpers + "\n" + chips, {}, ["modelTokenChips"]) as {
      modelTokenChips: (groups: { name: string; token: string }[]) => string;
    };
    const html = modelTokenChips([{ name: "Frontier", token: "frontier_model" }, { name: "Fast <checks>", token: "fast_checks_model" }]);
    expect(html).toContain('data-var="{{frontier_model}}"');
    expect(html).toContain('data-var="{{fast_checks_model}}"');
    expect(html).toContain("Fast &lt;checks&gt;");
    expect(modelTokenChips([])).toContain("Edit groups");
  });
});
