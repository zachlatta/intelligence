import { expect, test } from "bun:test";
import { installDom, loadTSModule, tick } from "./testutil/dom.ts";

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
