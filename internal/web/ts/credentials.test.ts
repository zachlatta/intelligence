import { expect, test } from "bun:test";
import { installDom, loadTSModule, tick } from "./testutil/dom.ts";

test("fee edits use one request and survive a failed save", async () => {
  const dom = installDom({ html: `<form id="fee-form">
    <div data-login="a" data-provider="claude"><input name="monthly"><input name="currency" value="USD"><input name="renewal"></div>
    <div data-login="b" data-provider="codex"><input name="monthly" value="4"><input name="currency" value="EUR"><input name="renewal"></div>
    <button>Save</button><span role="status"></span></form>` });
  try {
    const sent: unknown[] = [];
    globalThis.fetch = (async (path: string, options: RequestInit) => {
      sent.push([path, options.method, JSON.parse(String(options.body))]);
      return new Response("private input", {status: 500});
    }) as typeof fetch;
    loadTSModule("credentials.ts");
    const amounts = document.querySelectorAll<HTMLInputElement>("[name=monthly]");
    amounts[0]!.value = "2.54";
    amounts[1]!.value = "";
    document.querySelector("button")!.click();
    await tick();
    expect(sent).toEqual([["/api/usage/fees","PUT",{fees:[
      {provider:"claude",login:"a",monthly:"2.54",currency:"USD",renewal:""},
      {provider:"codex",login:"b",monthly:"",currency:"EUR",renewal:""},
    ]}]]);
    expect(amounts[0]!.value).toBe("2.54");
    expect(document.body.textContent).toContain("Could not save");
    expect(document.body.textContent).not.toContain("private input");
  } finally { await dom.cleanup(); }
});

test("gateway value is opt-in and identifies missing hours", async () => {
  const dom = installDom({html: '<details id="hour-value"><summary>API prices</summary><span></span></details>'});
  try {
    let calls = 0;
    globalThis.fetch = (async () => {
      calls++;
      return Response.json({rows:[["claude","14.35"],["codex",null]]});
    }) as typeof fetch;
    loadTSModule("credentials.ts");
    expect(calls).toBe(0);
    document.querySelector("summary")!.click();
    await tick();
    const text = document.body.textContent;
    expect(text).toContain("at least $14.35");
    expect(text).toContain("codex");
    expect(text).not.toContain("spend");
  } finally { await dom.cleanup(); }
});

test("missing, corrupt and truncated estimates are never displayed as zero", async () => {
  for (const [response, expected] of [
    [{rows:[["claude",""]]}, "unknown"],
    [{rows:[["claude","2.00"]], truncated:true}, "unknown"],
    [{rows:[["claude","0.003"],["codex",null]]}, "at least $0.003"],
    [{rows:[["claude",1.25],["codex",3.5]]}, "about $4.75"],
  ] as const) {
    const dom = installDom({html: '<details id="hour-value"><summary>API prices</summary><span></span></details>'});
    try {
      globalThis.fetch = (async () => Response.json(response)) as typeof fetch;
      loadTSModule("credentials.ts");
      document.querySelector("summary")!.click();
      await tick();
      expect(document.body.textContent).toContain(expected);
    } finally { await dom.cleanup(); }
  }
});

async function failure(action: "finish" | "file", status: number, response: string, marked = true): Promise<string> {
  const dom = installDom({
    url: "https://intelligence.test/usage",
    html: `<body><p id="progress"></p><div class="enroll open" data-provider="claude">
      <input name="login" value="user@example.com"><input name="file-login" value="user@example.com">
      <input name="code"><input name="file"><button data-act="start"></button><button data-act="${action}"></button>
    </div></body>`,
  });
  try {
    Object.defineProperty(dom.window, "open", { value: () => null });
    const sent: string[] = [];
    (globalThis as Record<string, unknown>).fetch = async (path: string) => {
      if (path.endsWith("/start")) return Response.json({ authorizeUrl: "https://example.com/", ticket: "example" });
      sent.push(path);
      const headers = new Headers({ "Content-Type": "application/json" });
      if (marked) headers.set("X-Enrollment-Error", "1");
      return new Response(response, { status, headers });
    };
    loadTSModule("credentials.ts");
    if (action === "finish") {
      document.querySelector<HTMLButtonElement>("[data-act=start]")!.click();
      await tick();
    }
    const field = document.querySelector<HTMLInputElement>(action === "finish" ? "[name=code]" : "[name=file]")!;
    field.value = "private input";
    document.querySelector<HTMLButtonElement>(`[data-act=${action}]`)!.click();
    await tick();
    expect(sent).toEqual(["/api/broker/enroll/" + action]);
    expect(field.value).toBe("");
    expect(document.body.textContent + location.href).not.toContain("private input");
    return document.getElementById("progress")!.textContent ?? "";
  } finally {
    await dom.cleanup();
  }
}

test("enrollment failures explain the account, ticket, file or server problem", async () => {
  for (const [action, status, message] of [
    ["finish", 400, "you signed in as other@example.com, not user@example.com: sign in as user@example.com, or name other@example.com"],
    ["finish", 400, "the sign-in took longer than 15 minutes: start again"],
    ["finish", 400, "that code is from another sign-in: paste the one this sign-in showed, or start again"],
    ["file", 400, "codex credential file has no ChatGPT tokens (an API-key login is not a subscription)"],
    ["file", 503, "the subscription broker needs INTELLIGENCE_SECRETS_KEY"],
    ["finish", 500, "claude token endpoint unreachable"],
  ] as const) {
    expect(await failure(action, status, JSON.stringify({ message }))).toContain(message);
  }
});

test("neither exchange reflects unmarked, malformed or echoed errors", async () => {
  for (const action of ["finish", "file"] as const) {
    for (const body of ["private input", "null", "{}", '{"message":42}', '{"error":"private input"}', '{"message":"rejected private input"}']) {
      expect(await failure(action, 400, body)).toBe("Sign-in failed. No details were available.");
    }
    expect(await failure(action, 400, '{"message":"untrusted"}', false)).not.toContain("untrusted");
  }
});
