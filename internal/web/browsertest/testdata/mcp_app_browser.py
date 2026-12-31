"""Headless check of the MCP Apps review card (TestMCPAppBrowser serves Intelligence for it).

This script is a minimal MCP Apps host. It reads ui://intelligence/review with resources/read,
renders it in a sandboxed (allow-scripts only, so opaque-origin) iframe under a strict CSP, as T3
Code does, and bridges the app's postMessage JSON-RPC: ui/initialize with a theme and CSS
variables, the tool's input and result, tools/call (forwarded to /mcp with the MCP token, from
here, never from the iframe), ui/open-link and size changes.

It checks, on a 760x900 desktop: the proposal card shows the run brief and the MCP suggestion,
reports its height, and its Open in Intelligence button asks the host to open the approval page;
a fetch from inside the iframe to the approve route fails; after the human approves in a
signed-in page, the card turns to Approved on its own. The ask card shows the question and the
drafted reply. Writes PNG frames to out_dir. Exit 77 skips.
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

base, token, proposal_id, run_id, cookie_name, cookie_val, out_dir = sys.argv[1:8]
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
check(app["mimeType"] == "text/html;profile=mcp-app", app["mimeType"])
csp = "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'"
doc = app["text"].replace("<head>", f'<head><meta http-equiv="Content-Security-Policy" content="{csp}">', 1)

# The tool results the cards render, made the way a model would.
proposal_result = mcp("tools/call", {"name": "query", "arguments": {"query": f"SELECT 1 FROM workflow_proposals WHERE id='{proposal_id}'"}})
check(proposal_result["structuredContent"]["rowCount"] == 1, "proposal not visible to the token")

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
<div class="msg"><div class="bubble">I queued a run to ship the release notes. Review it here or in Intelligence.</div>
<div class="tool">intelligence · propose_mutation</div><div id="slot-proposal"></div></div>
<div class="msg"><div class="tool">intelligence · workflow_prefill</div><div id="slot-ask"></div></div>
</body></html>
"""

HOST_JS = """
([name, doc, theme, input, result]) => {
  window.hostLog = window.hostLog || {};
  const log = window.hostLog[name] = { sent: [], openLinks: [], sizes: [] };
  const frame = document.createElement('iframe');
  frame.setAttribute('sandbox', 'allow-scripts');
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
        reply(msg.id, { protocolVersion: '2026-01-26', hostInfo: { name: 'test-host', version: '1' },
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

with sync_playwright() as p:
    exe = cached_chromium()
    try:
        browser = p.chromium.launch(executable_path=exe) if exe else p.chromium.launch()
    except Exception as exc:
        print(f"SKIP: chromium unavailable: {exc}")
        sys.exit(77)
    ctx = browser.new_context(viewport={"width": 760, "height": 900}, device_scale_factor=2)
    page = ctx.new_page()
    errors = []
    page.on("pageerror", lambda e: errors.append(str(e)))
    calls = []

    def tools_call(params_json):
        params = json.loads(params_json)
        calls.append(params["name"])
        return mcp("tools/call", params)

    page.expose_function("hostToolsCall", tools_call)
    page.set_content(HOST)

    # The two tool results the host received, as propose_mutation and workflow_prefill return them.
    proposal_tool = {"isError": False, "structuredContent": {"id": proposal_id, "approvalURL": f"{base}/workflow-proposals/{proposal_id}"}}
    prefill_row = mcp("tools/call", {"name": "query", "arguments": {"query": f"SELECT id FROM workflow_prefills WHERE run_id='{run_id}' AND active"}})
    ask_prefill = prefill_row["structuredContent"]["rows"][0][0]
    ask_tool = {"isError": False, "structuredContent": {"id": ask_prefill, "target": "ask", "runId": run_id, "reviewURL": f"{base}/workflow-runs/{run_id}"}}

    page.evaluate(HOST_JS, ["proposal", doc, THEME, {"operation": "run", "summary": "Ship the release notes"}, proposal_tool])
    page.evaluate(HOST_JS, ["ask", doc, THEME, {"target": run_id, "recommend": "answer"}, ask_tool])

    proposal = page.frame_locator('iframe[data-name="proposal"]')
    ask = page.frame_locator('iframe[data-name="ask"]')
    proposal.get_by_text("Waiting for your review").wait_for(timeout=10000)
    proposal.get_by_text("Recommends approve").wait_for(timeout=10000)
    ask.get_by_text("Which region should the reports service deploy to?").wait_for(timeout=10000)
    ask.get_by_text("Use us-east-1, as production does.").first.wait_for(timeout=10000)
    page.wait_for_timeout(300)
    log = page.evaluate("window.hostLog")
    check(log["proposal"]["sizes"] and max(log["proposal"]["sizes"]) > 150, f"proposal sizes {log['proposal']['sizes']}")
    check(set(calls) == {"query"}, f"app called {calls}")
    page.screenshot(path=os.path.join(out_dir, "mcp-apps-review-cards.png"), full_page=True)

    proposal.get_by_role("button", name="Open in Intelligence").click()
    page.wait_for_timeout(200)
    links = page.evaluate("window.hostLog.proposal.openLinks")
    check(links == [f"{base}/workflow-proposals/{proposal_id}"], f"open-link {links}")

    # The iframe cannot approve, even though this browser holds a session cookie for the server.
    blocked = page.frame_locator('iframe[data-name="proposal"]').locator("body").evaluate(
        f"""async () => {{ try {{ const r = await fetch({json.dumps(base)} + '/api/workflow-proposals/{proposal_id}/approve',
              {{ method: 'POST', credentials: 'include', headers: {{ 'Content-Type': 'application/json' }}, body: '{{}}' }});
              return 'status ' + r.status; }} catch (e) {{ return 'blocked'; }} }}""")
    check(blocked != "status 200", f"iframe approved: {blocked}")

    # The human approves in a signed-in tab; the card follows on its own.
    human = ctx.new_page()
    ctx.add_cookies([{"name": cookie_name, "value": cookie_val, "url": base}])
    human.goto(links[0])
    status = human.evaluate(f"""async () => (await fetch('/api/workflow-proposals/{proposal_id}/approve',
        {{ method: 'POST', headers: {{ 'Content-Type': 'application/json' }}, body: '{{}}' }})).status""")
    check(status == 200, f"browser approval {status}")
    human.close()
    proposal.get_by_text("Approved").first.wait_for(timeout=15000)
    proposal.get_by_role("button", name="Open run").wait_for(timeout=5000)
    page.screenshot(path=os.path.join(out_dir, "mcp-apps-review-approved.png"), full_page=True)

    check(not errors, f"page errors: {errors}")
    browser.close()
print("ok")
