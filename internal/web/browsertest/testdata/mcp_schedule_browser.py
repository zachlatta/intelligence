"""Headless Chromium E2E test of inline schedule approval inside an MCP Apps host.

TestMCPScheduleApprovalBrowser serves Intelligence with PUBLIC_URL set to the test server's
origin, with workflow schedules a host key made (so they wait for approval). This script acts as
an MCP Apps host (like T3 Code):
1. Calls show_schedule over MCP and renders ui://intelligence/review with its result, in a sandbox
   with allow-same-origin, and checks the card and the framed schedule panel show the schedule,
   with no login or cookies.
2. Clicks Approve in the panel and watches the card turn Approved · active.
3. Does the same for a second schedule in T3 Code's nested sandbox (allow-scripts allow-forms, no
   allow-same-origin), where the panel posts a native form.
Writes PNG frames to out_dir. Exit 77 skips when Playwright/Chromium is unavailable.
"""
import glob
import json
import os
import sys
import urllib.request
from pathlib import Path

try:
    from playwright.sync_api import sync_playwright
except Exception as exc:
    print(f"SKIP: playwright unavailable: {exc}")
    sys.exit(77)

base, token, schedule_id, nested_schedule_id, out_dir = sys.argv[1:6]
os.makedirs(out_dir, exist_ok=True)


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
<div class="msg"><div class="bubble">One schedule an agent made is waiting for your approval. You can approve it right here.</div>
<div class="tool">intelligence · show_schedule</div><div id="slot-schedule"></div></div>
</body></html>
"""

HOST_JS = """
([doc, theme, input, result, sandbox]) => {
  const frame = document.createElement('iframe');
  frame.setAttribute('sandbox', sandbox);
  frame.srcdoc = doc;
  frame.dataset.name = 'schedule';
  document.getElementById('slot-schedule').append(frame);
  const reply = (id, result) => frame.contentWindow.postMessage({ jsonrpc: '2.0', id, result }, '*');
  window.addEventListener('message', async (ev) => {
    if (ev.source !== frame.contentWindow) return;
    const msg = ev.data;
    switch (msg.method) {
      case 'ui/initialize':
        reply(msg.id, { protocolVersion: '2026-01-26', hostInfo: { name: 'test-host', version: '1' },
          hostCapabilities: { openLinks: {}, serverTools: {} },
          hostContext: { theme: 'light', styles: { variables: theme }, displayMode: 'inline' } });
        return;
      case 'ui/notifications/initialized':
        frame.contentWindow.postMessage({ jsonrpc: '2.0', method: 'ui/notifications/tool-input', params: { arguments: input } }, '*');
        frame.contentWindow.postMessage({ jsonrpc: '2.0', method: 'ui/notifications/tool-result', params: result }, '*');
        return;
      case 'ui/notifications/size-changed':
        frame.style.height = msg.params.height + 'px';
        return;
      case 'ui/open-link':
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

errors = []


def approve_inline(browser, sid, sandbox, name):
    ctx = browser.new_context(viewport={"width": 760, "height": 1000}, device_scale_factor=2)
    page = ctx.new_page()
    page.on("pageerror", lambda e: errors.append(str(e)))
    page.expose_function("hostToolsCall", lambda raw: mcp("tools/call", json.loads(raw)))
    page.set_content(HOST)
    shown = mcp("tools/call", {"name": "show_schedule", "arguments": {"id": sid}})
    check(not shown.get("isError"), f"show_schedule: {shown}")
    sc = shown["structuredContent"]
    check(sc.get("needsApproval") is True and sc.get("embedURL", "").startswith(base + "/embed/workflow-schedules/" + sid + "?token="), f"show_schedule result: {sc}")
    page.evaluate(HOST_JS, [doc, THEME, {"id": sid[:8]}, shown, sandbox])

    outer = page.frame_locator('iframe[data-name="schedule"]')
    inner = outer.frame_locator("iframe.embed-frame")
    outer.get_by_text("Waiting for your approval").first.wait_for(timeout=10000)
    inner.get_by_role("button", name="Approve").wait_for(timeout=10000)
    check(inner.get_by_role("button", name="Delete").count() == 0, "schedule panel offers Delete")
    outer.get_by_text("presigned, schedule-scoped link").wait_for(timeout=5000)
    inner.get_by_text("Workflow schedule").first.wait_for(timeout=5000)
    page.wait_for_timeout(300)
    page.screenshot(path=os.path.join(out_dir, f"schedule-{name}-ready.png"), full_page=True)

    inner.get_by_role("button", name="Approve").click()
    outer.get_by_text("Approved · active").first.wait_for(timeout=10000)
    check(len(ctx.cookies()) == 0, f"unexpected cookies: {ctx.cookies()}")
    page.wait_for_timeout(300)
    page.screenshot(path=os.path.join(out_dir, f"schedule-{name}-approved.png"), full_page=True)
    ctx.close()


with sync_playwright() as p:
    exe = cached_chromium()
    try:
        browser = p.chromium.launch(executable_path=exe) if exe else p.chromium.launch()
    except Exception as exc:
        print(f"SKIP: chromium unavailable: {exc}")
        sys.exit(77)
    approve_inline(browser, schedule_id, "allow-scripts allow-same-origin allow-forms", "same-origin")
    approve_inline(browser, nested_schedule_id, "allow-scripts allow-forms", "nested")
    check(not errors, f"page errors: {errors}")
    browser.close()
print("ok")
