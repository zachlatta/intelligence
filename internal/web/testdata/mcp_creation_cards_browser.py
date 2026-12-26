"""The review card of a proposal that makes something, whose state before is null, in headless Chromium.

TestMCPCreationCardsBrowser serves Intelligence. This script is an MCP Apps host: it proposes a routine and a model
group over the real /mcp, renders the card with each tool's own answer (propose_mutation, and show_proposal on a
second one), whose reads go to the same server, approves in the framed panel and waits for Approved.
Exit 77 skips when Playwright or Chromium is unavailable.
"""
import glob
import json
import sys
import urllib.request
from pathlib import Path

try:
    from playwright.sync_api import sync_playwright
except Exception as exc:
    print(f"SKIP: playwright unavailable: {exc}")
    sys.exit(77)

base, token = sys.argv[1:3]


def cached_chromium():
    for pat in [
        Path.home() / ".cache" / "ms-playwright" / "chromium_headless_shell-*" / "chrome-headless-shell-*" / "chrome-headless-shell",
        Path.home() / "Library" / "Caches" / "ms-playwright" / "chromium_headless_shell-*" / "chrome-headless-shell-*" / "chrome-headless-shell",
    ]:
        found = sorted(glob.glob(str(pat)))
        if found:
            return found[-1]
    return None


def check(cond, msg):
    if not cond:
        print("FAIL:", msg)
        sys.exit(1)


def mcp(method, params):
    body = json.dumps({"jsonrpc": "2.0", "id": 1, "method": method, "params": params}).encode()
    req = urllib.request.Request(base + "/mcp", data=body, method="POST", headers={
        "Authorization": "Bearer " + token, "Content-Type": "application/json",
        "Accept": "application/json, text/event-stream", "MCP-Protocol-Version": "2025-06-18",
    })
    with urllib.request.urlopen(req) as resp:
        msg = json.load(resp)
    check("error" not in msg, f"{method}: {msg}")
    return msg["result"]


read = mcp("resources/read", {"uri": "ui://intelligence/review"})
app = read["contents"][0]
check(app["mimeType"] == "text/html;profile=mcp-app", app["mimeType"])
frame_domains = app["_meta"]["ui"]["csp"]["frameDomains"]
check(frame_domains == [base], f"frameDomains = {frame_domains}, want [{base}]")
csp = f"default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; frame-src {' '.join(frame_domains)}"
doc = app["text"].replace("<head>", f'<head><meta http-equiv="Content-Security-Policy" content="{csp}">', 1)

THEME = {
    "--background": "#f7f7f8", "--foreground": "#18181b", "--card": "#ffffff", "--card-foreground": "#18181b",
    "--border": "#e4e4e7", "--primary": "#2f5bd3", "--primary-foreground": "#ffffff",
    "--destructive": "#dc2626", "--muted": "#f1f1f3", "--muted-foreground": "#6b6b76", "--radius": "10px",
}

HOST = """
<!doctype html><html><head><style>
body { margin: 0; padding: 20px; background: #f7f7f8; font: 14px system-ui, sans-serif; color: #18181b; }
.msg { max-width: 700px; margin: 0 auto 14px; }
.bubble { background: #ececf0; border-radius: 12px; padding: 10px 14px; margin-bottom: 10px; }
.tool { font: 12px ui-monospace, monospace; color: #6b6b76; margin: 6px 0; }
iframe { width: 100%; border: 0; display: block; height: 80px; }
</style></head><body>
<div class="msg"><div class="bubble">May I make this?</div>
<div class="tool">intelligence · propose_mutation</div><div id="slot-proposal"></div></div>
</body></html>
"""

HOST_JS = """
([name, doc, theme, input, result, sandbox]) => {
  window.hostLog = window.hostLog || {};
  const log = window.hostLog[name] = { sent: [], openLinks: [], sizes: [] };
  const frame = document.createElement('iframe');
  frame.setAttribute('sandbox', sandbox);
  frame.srcdoc = doc;
  frame.dataset.name = name;
  document.getElementById('slot-' + name).append(frame);
  const reply = (id, result) => frame.contentWindow.postMessage({ jsonrpc: '2.0', id, result }, '*');
  window.addEventListener('message', async (ev) => {
    if (ev.source !== frame.contentWindow) return;
    const msg = ev.data;
    log.sent.push(msg);
    switch (msg.method) {
      case 'ui/initialize':
        reply(msg.id, { protocolVersion: '2026-01-26', hostInfo: { name: 't3code-test-host', version: '0.1.14' },
          hostCapabilities: { openLinks: {}, serverTools: {} },
          hostContext: { theme: 'light', styles: { variables: theme }, displayMode: 'inline' } });
        return;
      case 'ui/notifications/initialized':
        frame.contentWindow.postMessage({ jsonrpc: '2.0', method: 'ui/notifications/tool-input', params: { arguments: input } }, '*');
        frame.contentWindow.postMessage({ jsonrpc: '2.0', method: 'ui/notifications/tool-result', params: result }, '*');
        return;
      case 'ui/notifications/size-changed':
        log.sizes.push(msg.params.height);
        frame.style.height = msg.params.height + 'px';
        return;
      case 'ui/open-link':
        log.openLinks.push(msg.params.url);
        reply(msg.id, {});
        return;
      case 'tools/call':
        reply(msg.id, await window.hostToolsCall(JSON.stringify(msg.params)));
        return;
    }
    if (msg.id !== undefined) frame.contentWindow.postMessage({ jsonrpc: '2.0', id: msg.id, error: { code: -32601, message: 'unsupported' } }, '*');
  });
}
"""

CASES = [
    ("New routine proposal", ["Weekly", "every 2 h", "Sum up the week.", "Adds this routine to the bot."], lambda n: {
        "operation": "bot_routine_create", "botSlug": "scout", "summary": "Sum up the week",
        "routine": {"name": f"Weekly {n}", "instructions": "Sum up the week.", "every": "2h"}}),
    ("New model group proposal", ["Heavy work", "Makes a new model group."], lambda n: {
        "operation": "model_group_create", "summary": "A group for heavy work", "modelGroup": {"name": f"Heavy work {n}", "members": []}}),
]

with sync_playwright() as p:
    exe = cached_chromium()
    try:
        browser = p.chromium.launch(executable_path=exe) if exe else p.chromium.launch()
    except Exception as exc:
        print(f"SKIP: chromium unavailable: {exc}")
        sys.exit(77)
    for title, words, args in CASES:
        for n, tool in enumerate(["propose_mutation", "show_proposal"]):
            asked = args(n)
            result = mcp("tools/call", {"name": "propose_mutation", "arguments": asked})
            if tool == "show_proposal":
                asked = {"id": result["structuredContent"]["id"]}
                result = mcp("tools/call", {"name": tool, "arguments": asked})
            ctx = browser.new_context(viewport={"width": 760, "height": 900})
            page = ctx.new_page()
            errors = []
            page.on("pageerror", lambda e: errors.append(str(e)))
            page.expose_function("hostToolsCall", lambda raw: mcp("tools/call", json.loads(raw)))
            page.set_content(HOST)
            page.evaluate(HOST_JS, ["proposal", doc, THEME, asked, result, "allow-scripts allow-forms"])
            card = page.frame_locator('iframe[data-name="proposal"]')
            panel = card.frame_locator("iframe.embed-frame")
            card.get_by_text(title).first.wait_for(timeout=20000)
            for want in words:
                card.get_by_text(want).first.wait_for(timeout=10000)
            panel.get_by_role("button", name="Approve").wait_for(timeout=20000)
            said = card.locator("body").inner_text()
            check("Could not read" not in said and "SQLSTATE" not in said, f"{title} by {tool}: {said}")
            panel.get_by_role("button", name="Approve").click()
            card.get_by_text("Approved").first.wait_for(timeout=20000)
            check(not errors, f"{title} by {tool}: page errors: {errors}")
            ctx.close()
    browser.close()
print("ok")
