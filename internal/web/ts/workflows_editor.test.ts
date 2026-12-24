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

  test("container resources: blank is the default, and nothing named saves nothing", () => {
    type Resources = { cpus?: number; memoryMB?: number; diskGB?: number };
    const { resourceFields, setResource } = runScript(
      editorSlice("const escMap", "const vars =") + "\n" + editorSlice("const RESOURCES", "const err ="),
      {},
      ["resourceFields", "setResource"],
    ) as {
      resourceFields: (r: Resources | undefined, defaults: Required<Resources>) => string;
      setResource: (d: { resources?: Resources }, key: string, value: string) => void;
    };
    const defaults = { cpus: 1, memoryMB: 4096, diskGB: 20 };
    const blank = resourceFields(undefined, defaults);
    for (const [key, def] of Object.entries(defaults)) {
      expect(blank).toMatch(new RegExp(`data-r="${key}"[^>]* value="" placeholder="${def} \\(default\\)"`));
    }
    const set = resourceFields({ cpus: 2.5, memoryMB: 8192 }, defaults);
    expect(set).toContain('value="2.5"');
    expect(set).toContain('value="8192"');

    const d: { resources?: Resources } = {};
    setResource(d, "cpus", "2.5");
    setResource(d, "memoryMB", " 8192 ");
    expect(d).toEqual({ resources: { cpus: 2.5, memoryMB: 8192 } });
    setResource(d, "cpus", "");
    expect(d).toEqual({ resources: { memoryMB: 8192 } });
    setResource(d, "memoryMB", "");
    expect(d).toEqual({});
  });

  test("a workflow that says read-only itself is not shown as the default", () => {
    const { pdwOpts } = runScript(editorSlice("const escMap", "const vars =") + "\n" + editorSlice("const opts =", "const tierSelect"), {}, ["pdwOpts"]) as {
      pdwOpts: (pdw?: string) => string;
    };
    expect(pdwOpts("read")).toContain('<option value="read" selected>Read-only</option>');
    expect(pdwOpts()).toContain('<option value="" selected>Default (as PDW settings say)</option>');
    expect(pdwOpts("read").match(/ selected/g)).toHaveLength(1);
  });

  test("agent model choice", () => {
    const helpers = editorSlice("const escMap", "const vars =") + "\n" + editorSlice("const opts =", "const tierSelect");
    const { agentModel, setAgentModel, agentModelSelect } = runScript(helpers + "\n" + editorSlice("function groupNamed(", "const KIND"), {}, [
      "agentModel",
      "setAgentModel",
      "agentModelSelect",
    ]) as {
      agentModel: (o: object, groups: object[]) => string;
      setAgentModel: (o: object, token: string) => void;
      agentModelSelect: (o: object, pre: string, groups: object[]) => string;
    };
    const groups = [{ name: "Frontier <best>", token: "frontier_model" }];
    const agent = { provider: "codex", model: "sol", thinking: "high", serviceTier: "priority", instructions: "Run it." };
    expect(agentModel(agent, groups)).toBe("codex · sol · high · priority");
    expect(agentModelSelect(agent, "o", groups)).toContain('<option value="" selected>A fixed model</option>');

    // One replaces the other, and the instructions stay.
    setAgentModel(agent, "frontier_model");
    expect(agent as object).toEqual({ modelGroup: "frontier_model", provider: "", instructions: "Run it." });
    expect(agentModel(agent, groups)).toBe("model group Frontier <best>");
    expect(agentModelSelect(agent, "o", groups)).toContain('<option value="frontier_model" selected>Model group: Frontier &lt;best&gt;</option>');
    expect(agentModelSelect(agent, "o", [])).toContain("no such group");
    const renamed = [{ name: "S Tier", token: "s_tier_model", token_aliases: ["frontier_model"] }];
    expect(agentModel(agent, renamed)).toBe("model group S Tier");
    expect(agentModelSelect(agent, "o", renamed)).toContain('<option value="s_tier_model" selected>');
    expect(agentModelSelect(agent, "o", renamed)).not.toContain("no such group");
    setAgentModel(agent, "");
    expect(agent as object).toEqual({ provider: "claude", instructions: "Run it." });
  });
});
