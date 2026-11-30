// Tool-call labels and status badges: what the manager or a worker did, in plain words.

import type { GrimmToolDetail, GrimmToolItem } from "./types";

export interface DescribedToolInfo {
  name: string;
  command: string;
  output: string;
  input: NonNullable<GrimmToolDetail["input"]>;
  detail: GrimmToolDetail;
  shell: boolean;
  status: string;
  error: unknown;
}

export interface DescribedTool {
  label: string;
  icon: string;
  workers: string[];
  info: DescribedToolInfo;
}

export function splitShell(s: string): string[] {
  const out: string[] = [];
  let cur = "";
  let q = "";
  for (let i = 0; i < s.length; i++) {
    const c = s[i]!;
    if (q) {
      if (c === q) q = "";
      else cur += c;
      continue;
    }
    if (c === "'" || c === '"') { q = c; continue; }
    if (/\s/.test(c)) {
      if (cur) { out.push(cur); cur = ""; }
      continue;
    }
    cur += c;
  }
  if (cur) out.push(cur);
  return out;
}

export function grimmCalls(command: unknown): string[][] {
  const calls: string[][] = [];
  for (const part of String(command || "").split(/\s*(?:&&|\|\||;|\n|\|)\s*/)) {
    const toks = splitShell(part.trim());
    for (let i = 0; i < toks.length; i++) {
      const tok = toks[i]!;
      if (/(^|\/)(intelligence|grimm)$/.test(tok)) {
        let j = i + 1;
        if (tok.endsWith("intelligence") && toks[j] === "grimm") j++;
        if (toks[j] === "ctl" || toks[j] === "bus") {
          const rest = toks.slice(j).filter((t, k, a) => t !== "--state-dir" && a[k - 1] !== "--state-dir");
          calls.push(rest);
          break;
        }
      }
    }
  }
  return calls;
}

function flag(toks: string[], name: string): string {
  for (let i = 0; i < toks.length; i++) {
    const tok = toks[i]!;
    if (tok === name && i + 1 < toks.length) return toks[i + 1] ?? "";
    if (tok.startsWith(name + "=")) return tok.slice(name.length + 1);
  }
  return "";
}

function positionals(toks: string[]): string[] {
  const out: string[] = [];
  const skip = new Set(["--lines", "--timeout", "--from", "--file", "--role", "--name", "--provider", "--to", "--kind", "--limit"]);
  for (let i = 0; i < toks.length; i++) {
    const tok = toks[i]!;
    if (skip.has(tok)) { i++; continue; }
    if (tok.startsWith("--") || tok === "-" || tok.startsWith("<<")) continue;
    out.push(tok);
  }
  return out;
}

function toolInfo(item: GrimmToolItem | null | undefined): DescribedToolInfo {
  const d = (item && item.detail) || {};
  const input = d.input || {};
  const command = d.command || input.command || "";
  const output = typeof d.output === "string"
    ? d.output
    : d.output != null
      ? JSON.stringify(d.output, null, 2)
      : (typeof d.content === "string" ? d.content : "");
  const name = (item && item.name) || d.type || "tool";
  const shell = d.type === "shell" || !!command;
  return { name, command, output, input, detail: d, shell, status: (item && item.status) || "running", error: item?.error };
}

export function describeTool(item: GrimmToolItem | null | undefined): DescribedTool {
  const t = toolInfo(item);
  let icon = "tool";
  const workers: string[] = [];
  let label = "";
  if (t.shell) {
    const calls = grimmCalls(t.command);
    if (calls.length) {
      const hired = [...String(t.output || "").matchAll(/^hired ([\w-]+) \(([^)]+)\) on ([\w.-]+\/[\w.-]+)/gm)]
        .map((m) => ({ name: m[1] ?? "", role: m[2] ?? "", spec: m[3] ?? "" }));
      let labels: string[] = [];
      for (const call of calls) {
        const verb = call[1] || "";
        const args = call.slice(2);
        if (call[0] === "bus") {
          labels.push(verb === "read" ? "Read the message board" : `Posted to ${flag(args, "--to") || "the board"} on the bus`);
          icon = "bus";
          continue;
        }
        const pos = positionals(args);
        const firstPos = pos[0] || "";
        const subCmd = args[0] || "";
        switch (verb) {
          case "hire": labels.push(`Hiring ${flag(args, "--name") || "a " + (flag(args, "--role") || "worker")}`); icon = "hire"; break;
          case "say": labels.push(`Messaged ${firstPos || "a worker"}`); if (firstPos) workers.push(firstPos); icon = "say"; break;
          case "peek": labels.push(`Checked on ${firstPos || "a worker"}`); if (firstPos) workers.push(firstPos); icon = "peek"; break;
          case "result": labels.push(`Read ${firstPos || "a worker"}'s report`); if (firstPos) workers.push(firstPos); icon = "peek"; break;
          case "stop": labels.push(`Stopped ${firstPos || "a worker"}`); if (firstPos) workers.push(firstPos); icon = "stop"; break;
          case "wait": labels.push(`Waiting for ${pos.join(", ") || "all running workers"}`); workers.push(...pos); icon = "wait"; break;
          case "archive": labels.push(firstPos === "all" ? "Archived everyone" : `Archived ${firstPos || "a worker"}`); icon = "archive"; break;
          case "roster": labels.push("Checked the roster"); icon = "roster"; break;
          case "quota": labels.push("Checked plan headroom"); icon = "quota"; break;
          case "directive": {
            const dirMap: Record<string, string> = { add: "Added a standing directive", remove: "Removed a directive" };
            labels.push(dirMap[subCmd] || "Read the directives");
            icon = "directive";
            break;
          }
          case "workflow": {
            const wfMap: Record<string, string> = {
              request: `Requested workflow ${flag(args, "--workflow") || ""}`.trim(),
              status: "Checked workflow status",
            };
            labels.push(wfMap[subCmd] || "Listed workflow runs");
            icon = "tool";
            break;
          }
          default: labels.push("grimm " + call.join(" ").slice(0, 80));
        }
      }
      if (hired.length) {
        labels = ["Hired " + hired.map((h) => `${h.name} (${h.role}) on ${h.spec}`).join(", ")]
          .concat(labels.filter((l) => !l.startsWith("Hiring")));
      }
      label = [...new Set(labels)].join("; ");
    } else {
      label = (t.input && t.input.description) || (t.detail && t.detail.description) || `Ran ${(String(t.command).split("\n")[0] ?? "").slice(0, 90) || "a command"}`;
      icon = "shell";
    }
  } else if (t.detail.type === "read" || /^read$/i.test(t.name)) {
    label = "Read " + (t.detail.filePath || t.input.file_path || "");
    icon = "read";
  } else if (t.detail.type === "edit" || t.detail.type === "write" || /^(edit|write)$/i.test(t.name)) {
    label = "Edited " + (t.detail.filePath || t.input.file_path || "");
    icon = "edit";
  } else if (t.detail.type === "search" || /^(grep|glob)$/i.test(t.name)) {
    label = "Searched for " + JSON.stringify(String(t.detail.query || t.input.pattern || "").slice(0, 60));
    icon = "search";
  } else if (t.detail.type === "unknown" && t.status === "running") {
    label = /^bash$/i.test(t.name) ? "Running a command…" : `Running ${t.name}…`;
    icon = /^bash$/i.test(t.name) ? "shell" : "tool";
  } else {
    label = t.name;
  }
  return { label, icon, workers: workers.filter(Boolean), info: t };
}

export function statusHTML(st: string | undefined): string {
  if (st === "running") return '<span class="g-st running" aria-label="running"></span>';
  if (st === "failed" || st === "error") return '<span class="g-st error" aria-label="failed">✕</span>';
  if (st === "unknown") return '<span class="g-st unknown" aria-label="unknown">·</span>';
  return '<span class="g-st done" aria-label="done">✓</span>';
}
