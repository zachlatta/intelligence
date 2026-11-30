import { describe, expect, test } from "bun:test";
import { installDom, runScript, templateScript, tick } from "./testutil/dom.ts";

// Inline scripts from workflows.html, run against happy-dom pages holding the markup they use.

const el = <T extends HTMLElement = HTMLElement>(id: string): T => {
  const n = document.getElementById(id);
  if (!n) throw new Error(`missing #${id}`);
  return n as unknown as T;
};

describe("workflows.html", () => {
  test("task composer holds the draft through the upload and a failed API call", async () => {
    const dom = installDom({
      html: `<body>
        <div id="task-dictation"><textarea id="task"></textarea></div>
        <select id="task-workflow"><option value="wf-1" data-host="host-1" selected>Task</option></select>
        <select id="task-host"><option value=""></option><option value="host-2">host-2</option></select>
        <div id="task-attachments"></div>
        <p id="task-error" hidden></p><p id="task-status"></p>
        <button id="submit-task" disabled>Submit task</button>
      </body>`,
    });
    try {
      let upload: (text: string) => void = () => { throw new Error("no upload in flight"); };
      let locked = false, prompts = 0, posts = 0, fail = true, sentHost: unknown;
      const location = { href: "" };
      runScript(templateScript("workflows.html", "// Task composer submission", "// keep the runs current"), {
        location,
        imageAttachments: () => ({
          setDisabled(v: boolean) { locked = v; },
          prompt: () => { prompts++; return new Promise<string>((r) => { upload = r; }); },
        }),
        api: async (_method: string, path: string, body: { input: string; host: string }) => {
          posts++;
          expect(path).toBe("/api/workflow-runs");
          expect(body.input).toBe("task\nimage");
          sentHost = body.host;
          if (fail) throw Error("Try again");
          return { id: "run" };
        },
      });
      const text = el<HTMLTextAreaElement>("task"), button = el<HTMLButtonElement>("submit-task");
      const host = el<HTMLSelectElement>("task-host");
      expect(host.options[0]?.textContent).toBe("Workflow’s host (host-1)");
      expect(button.disabled).toBe(true);

      text.value = "task";
      text.dispatchEvent(new dom.window.Event("input") as unknown as Event);
      expect(button.disabled).toBe(false);
      button.click();
      // locked while uploading; a second click sends nothing
      expect(button.disabled && text.readOnly && locked && host.disabled).toBe(true);
      // The DOM drops clicks on a disabled button, so enable it to reach the script's own guard.
      button.disabled = false;
      button.click();
      button.disabled = true;
      expect(prompts).toBe(1);
      expect(posts).toBe(0);

      upload("task\nimage");
      await tick(0);
      expect(posts).toBe(1);
      expect(button.disabled || text.readOnly || locked).toBe(false);
      expect(text.value).toBe("task");
      expect(el("task-error").textContent).toBe("Try again");
      expect(sentHost).toBe(""); // no host chosen: the workflow's host
      expect(host.disabled).toBe(false);

      host.value = "host-2";
      fail = false;
      button.click();
      upload("task\nimage");
      await tick(0);
      expect(posts).toBe(2);
      expect(location.href).toBe("/workflow-runs/run");
      expect(sentHost).toBe("host-2");
      expect(button.disabled).toBe(true); // stays locked until navigation
    } finally {
      await dom.cleanup();
    }
  });

  test("a Resume button added by a runs-table refresh still resumes once", async () => {
    const dom = installDom({ html: "<body><table id=runs></table></body>" });
    try {
      const calls: unknown[][] = [];
      let reloaded = 0;
      runScript(templateScript("workflows.html", "// Resume controls", `document.querySelectorAll("[data-default-workflow]")`), {
        api: async (...args: unknown[]) => { calls.push(args); },
        location: { reload: () => { reloaded++; } },
        err: (message: string) => { throw Error(message); },
      });
      // The poll replaces the table, so this button did not exist when handlers were installed.
      el("runs").innerHTML = `<tr><td><button data-resume-run="run-1"><span>Resume</span></button></td></tr>`;
      const label = document.querySelector("[data-resume-run] span") as unknown as HTMLElement;
      label.click();
      await tick(0);
      expect(calls).toEqual([["POST", "/api/workflow-runs/run-1/resume", {}]]);
      expect(reloaded).toBe(1);
      label.click();
      await tick(0);
      expect(calls.length).toBe(1); // a disabled button does not send twice
    } finally {
      await dom.cleanup();
    }
  });

  test("the run page wires Resume again after a refresh replaces it", async () => {
    // The run template's script, as rendered for run "run-1": its one template action is the run ID.
    // TestRunPageResumeIsWiredAfterRefresh checks the rendered page still has this script.
    const raw = templateScript("workflows.html", `<script>\n"use strict";\nconst run = {{json .Run.ID}};`, "</script>");
    const script = raw.slice("<script>".length).replace("{{json .Run.ID}}", JSON.stringify("run-1"));
    expect(script).not.toContain("{{");
    const live = (word: string) => `<div id="live"><button id="resume">Resume</button> ${word}</div>`;
    const dom = installDom({ html: `<head><title>Sample</title></head><body>${live("old")}</body>` });
    try {
      const calls: { path: string; options?: { method?: string; headers?: Record<string, string>; body?: string } }[] = [];
      runScript(script, {
        fetch: async (path: string, options?: { method?: string }) => {
          calls.push({ path, options });
          return { ok: true, text: async () => `<html><head><title>Sample</title></head><body>${live("new")}</body></html>` };
        },
        location: { href: "/workflow-runs/run-1" },
        setInterval: () => 0,
      });
      const first = el<HTMLButtonElement>("resume");
      expect(typeof first.onclick).toBe("function");
      const pending = (first.onclick as unknown as (e: unknown) => Promise<void>)({ currentTarget: first, target: first });
      expect(first.disabled).toBe(true);
      await pending;
      const posts = calls.filter((c) => c.options?.method === "POST");
      expect(posts.length).toBe(1);
      expect(posts[0]?.path).toBe("/api/workflow-runs/run-1/resume");
      expect(posts[0]?.options?.headers?.["Content-Type"]).toBe("application/json");
      expect(posts[0]?.options?.body).toBe("{}");
      const replacement = el<HTMLButtonElement>("resume");
      expect(replacement).not.toBe(first);
      expect(el("live").textContent).toContain("new");
      expect(typeof replacement.onclick).toBe("function");
    } finally {
      await dom.cleanup();
    }
  });

  test("model token chips", () => {
    const src = "function modelTokenChips(" +
      templateScript("workflows.html", "function modelTokenChips(", "\n}").slice("function modelTokenChips(".length) + "\n}";
    const { modelTokenChips } = runScript(src, {
      esc: (s: unknown) => String(s).replaceAll("&", "&amp;").replaceAll('"', "&quot;").replaceAll("<", "&lt;"),
      V: (s: string) => "{{" + s + "}}",
    }, ["modelTokenChips"]) as { modelTokenChips: (groups: { name: string; token: string }[]) => string };
    const html = modelTokenChips([{ name: "Frontier", token: "frontier_model" }, { name: "Fast <checks>", token: "fast_checks_model" }]);
    expect(html).toContain('data-var="{{frontier_model}}"');
    expect(html).toContain('data-var="{{fast_checks_model}}"');
    expect(html).toContain("Fast &lt;checks>");
    expect(modelTokenChips([])).toContain("Edit groups");
  });
});
