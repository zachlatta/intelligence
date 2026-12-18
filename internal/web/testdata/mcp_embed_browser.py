"""Headless Chromium E2E test of inline proposal approval inside an MCP Apps host.

TestMCPEmbedApprovalBrowser serves Intelligence with PUBLIC_URL set to the test
server's origin. This script acts as an MCP Apps host (like T3 Code v0.1.14+):
1. Calls resources/read on ui://intelligence/review and checks _meta.ui.csp.frameDomains.
2. Renders the outer MCP App iframe with CSP derived from _meta.ui.csp (including frame-src).
3. Verifies the inner Intelligence-origin iframe loads the inline sign-in form, signs in
   with username+password (setting the HttpOnly, Partitioned, SameSite=None cookie scoped
   to /embed/), displays Approve and Reject buttons, and approves the proposal inline.
4. Verifies the outer MCP App card immediately updates to Approved with an Open run button.
5. Verifies that an opaque-origin outer sandbox (allow-scripts only, no allow-same-origin)
   gracefully hides the embed frame and falls back to Open in Intelligence.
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

base, token, proposal_id, nested_proposal_id, direct_reject_id, username, password, out_dir = sys.argv[1:9]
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
<div class="msg"><div class="bubble">I queued a run proposal. You can review and approve it right here.</div>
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

with sync_playwright() as p:
    exe = cached_chromium()
    try:
        browser = p.chromium.launch(executable_path=exe) if exe else p.chromium.launch()
    except Exception as exc:
        print(f"SKIP: chromium unavailable: {exc}")
        sys.exit(77)

    # 1. Interactive inline approval in a host supporting frameDomains + allow-same-origin.
    ctx = browser.new_context(viewport={"width": 760, "height": 900}, device_scale_factor=2)
    page = ctx.new_page()
    errors = []
    page.on("pageerror", lambda e: errors.append(str(e)))
    page.expose_function("hostToolsCall", lambda raw: mcp("tools/call", json.loads(raw)))
    page.set_content(HOST)

    proposal_tool = {"isError": False, "structuredContent": {"id": proposal_id, "approvalURL": f"{base}/workflow-proposals/{proposal_id}"}}
    page.evaluate(HOST_JS, ["proposal", doc, THEME, {"operation": "run", "summary": "Ship the release notes"}, proposal_tool, "allow-scripts allow-same-origin allow-forms"])

    outer = page.frame_locator('iframe[data-name="proposal"]')
    inner = outer.frame_locator('iframe.embed-frame')
    outer.get_by_text("Waiting for your review").wait_for(timeout=10000)
    inner.get_by_role("button", name="Sign in").wait_for(timeout=10000)
    page.wait_for_timeout(250)
    page.screenshot(path=os.path.join(out_dir, "embed-signin.png"), full_page=True)

    # Sign in inside the embedded Intelligence frame.
    inner.locator("#username").fill(username)
    inner.locator("#password").fill(password)
    inner.get_by_role("button", name="Sign in").click()
    inner.get_by_role("button", name="Approve").wait_for(timeout=10000)
    outer.get_by_text("Intelligence’s own browser session").wait_for(timeout=5000)

    # Trusted embed page must render the proposal's own substance (workflow, summary, input).
    inner.get_by_text("Reports app task").first.wait_for(timeout=5000)
    inner.get_by_text("Ship the release notes for 4.2").first.wait_for(timeout=5000)
    inner.get_by_text("Write the 4.2 release notes").first.wait_for(timeout=5000)
    page.wait_for_timeout(250)
    page.screenshot(path=os.path.join(out_dir, "embed-ready.png"), full_page=True)

    # First click on Approve opens the confirmation naming the proposal; it must NOT approve yet.
    inner.get_by_role("button", name="Approve").click()
    inner.get_by_role("button", name="Confirm approve").wait_for(timeout=5000)
    inner.get_by_text("Confirm approving").wait_for(timeout=5000)
    page.wait_for_timeout(300)
    still_pending = mcp("tools/call", {"name": "query", "arguments": {"query": f"SELECT status FROM workflow_proposals WHERE id='{proposal_id}'"}})
    check(still_pending["structuredContent"]["rows"] == [["pending"]], f"single click approved: {still_pending}")
    # Verify the embed frame auto-sized to show the taller content + confirm box without clipping.
    clipped = inner.locator("html").evaluate("el => el.scrollHeight > el.clientHeight + 2")
    check(not clipped, "embed frame clipped after opening approve confirmation")
    page.screenshot(path=os.path.join(out_dir, "embed-confirm.png"), full_page=True)

    # Second click (Confirm approve) approves inline and updates the outer card to Approved.
    inner.get_by_role("button", name="Confirm approve").click()
    outer.get_by_text("Approved").first.wait_for(timeout=10000)
    outer.get_by_role("button", name="Open run").wait_for(timeout=10000)
    page.wait_for_timeout(250)
    page.screenshot(path=os.path.join(out_dir, "embed-approved.png"), full_page=True)

    # 2. Real T3 Code nested sandbox (allow-scripts allow-forms, NO allow-same-origin) via MCP App.
    # Use a fresh browser context so sign-in, partitioned cookie storage, and two-step approval are all verified from scratch.
    ctx_nested = browser.new_context(viewport={"width": 760, "height": 900}, device_scale_factor=2)
    page_nested = ctx_nested.new_page()
    page_nested.on("pageerror", lambda e: errors.append(str(e)))
    page_nested.expose_function("hostToolsCall", lambda raw: mcp("tools/call", json.loads(raw)))
    page_nested.set_content(HOST)
    nested_tool = {"isError": False, "structuredContent": {"id": nested_proposal_id, "approvalURL": f"{base}/workflow-proposals/{nested_proposal_id}"}}
    page_nested.evaluate(HOST_JS, ["proposal", doc, THEME, {"operation": "run", "summary": "Nested sandbox inline approve"}, nested_tool, "allow-scripts allow-forms"])

    outer_n = page_nested.frame_locator('iframe[data-name="proposal"]')
    inner_n = outer_n.frame_locator('iframe.embed-frame')
    outer_n.get_by_text("Waiting for your review").wait_for(timeout=10000)
    inner_n.get_by_role("button", name="Sign in").wait_for(timeout=10000)
    check(inner_n.locator("html").evaluate("() => window.origin") == "null", "nested sandbox inner frame did not have opaque origin")

    # Sign in via native form POST inside the opaque-origin nested sandbox.
    inner_n.locator("#username").fill(username)
    inner_n.locator("#password").fill(password)
    inner_n.get_by_role("button", name="Sign in").click()
    inner_n.get_by_role("button", name="Approve").wait_for(timeout=10000)
    outer_n.get_by_text("Intelligence’s own browser session").wait_for(timeout=5000)
    inner_n.get_by_text("Nested sandbox inline approve").first.wait_for(timeout=5000)
    page_nested.wait_for_timeout(250)
    page_nested.screenshot(path=os.path.join(out_dir, "embed-nested-ready.png"), full_page=True)

    # First click opens confirmation without approving.
    inner_n.get_by_role("button", name="Approve").click()
    inner_n.get_by_role("button", name="Confirm approve").wait_for(timeout=5000)
    still_pending_n = mcp("tools/call", {"name": "query", "arguments": {"query": f"SELECT status FROM workflow_proposals WHERE id='{nested_proposal_id}'"}})
    check(still_pending_n["structuredContent"]["rows"] == [["pending"]], f"single click approved in nested sandbox: {still_pending_n}")

    # Second click approves inline via form POST and updates the outer MCP App card.
    inner_n.get_by_role("button", name="Confirm approve").click()
    outer_n.get_by_text("Approved").first.wait_for(timeout=10000)
    outer_n.get_by_role("button", name="Open run").wait_for(timeout=10000)
    page_nested.wait_for_timeout(250)
    page_nested.screenshot(path=os.path.join(out_dir, "embed-nested-approved.png"), full_page=True)
    ctx_nested.close()

    # 3. Direct /embed/workflow-proposals/{id} panel inside T3 html_render (allow-scripts allow-forms, NO allow-same-origin, NO MCP card).
    ctx_direct = browser.new_context(viewport={"width": 760, "height": 900}, device_scale_factor=2)
    page_direct = ctx_direct.new_page()
    page_direct.on("pageerror", lambda e: errors.append(str(e)))
    direct_wrapper = f"""<!doctype html><html><body>
      <div id="events"></div>
      <iframe id="direct-embed" src="{base}/embed/workflow-proposals/{direct_reject_id}?theme=light" style="width:100%;border:0;height:120px;"></iframe>
      <script>
        const events = [];
        window.addEventListener("message", ev => {{
          const frame = document.getElementById("direct-embed");
          if (ev.source !== frame.contentWindow) return;
          events.push(ev.data);
          if (ev.data && ev.data.type === "intelligence:embed-height" && typeof ev.data.height === "number") {{
            frame.style.height = ev.data.height + "px";
          }}
          document.getElementById("events").textContent = JSON.stringify(events);
        }});
      </script>
    </body></html>"""
    page_direct.set_content('<!doctype html><html><body><iframe id="t3-html-render" sandbox="allow-scripts allow-forms" style="width:100%;height:700px;border:0;"></iframe></body></html>')
    page_direct.evaluate("doc => { document.getElementById('t3-html-render').srcdoc = doc; }", direct_wrapper)
    t3_outer = page_direct.frame_locator("#t3-html-render")
    t3_inner = t3_outer.frame_locator("#direct-embed")
    t3_inner.get_by_role("button", name="Sign in").wait_for(timeout=10000)
    t3_inner.locator("#username").fill(username)
    t3_inner.locator("#password").fill(password)
    t3_inner.get_by_role("button", name="Sign in").click()
    t3_inner.get_by_role("button", name="Reject").wait_for(timeout=10000)
    t3_inner.get_by_text("Direct html_render inline reject").first.wait_for(timeout=5000)
    t3_inner.get_by_role("button", name="Reject").click()
    t3_inner.locator("#reject-reason").fill("Tested direct html_render reject")
    t3_inner.get_by_role("button", name="Confirm reject").click()
    t3_inner.get_by_text("Rejected").first.wait_for(timeout=10000)
    page_direct.wait_for_timeout(250)
    raw_events = json.loads(t3_outer.locator("#events").text_content() or "[]")
    types = [e.get("type") for e in raw_events if isinstance(e, dict)]
    check("intelligence:embed-ready" in types, f"direct embed missing ready event: {raw_events}")
    check("intelligence:embed-height" in types, f"direct embed missing height event: {raw_events}")
    decided_events = [e for e in raw_events if isinstance(e, dict) and e.get("type") == "intelligence:embed-decided"]
    check(any(e.get("proposalId") == direct_reject_id and e.get("decision") == "reject" for e in decided_events), f"direct embed missing decided event: {raw_events}")
    page_direct.screenshot(path=os.path.join(out_dir, "embed-direct-rejected.png"), full_page=True)
    ctx_direct.close()

    # 4. Fallback check: when frame-src blocks the embed frame, the card falls back cleanly.
    page2 = ctx.new_page()
    page2.on("pageerror", lambda e: errors.append(str(e)))
    page2.expose_function("hostToolsCall", lambda raw: mcp("tools/call", json.loads(raw)))
    page2.set_content(HOST)
    blocked_doc = app["text"].replace("<head>", '<head><meta http-equiv="Content-Security-Policy" content="default-src \'none\'; script-src \'unsafe-inline\'; style-src \'unsafe-inline\'; frame-src \'none\'">', 1)
    page2.evaluate(HOST_JS, ["proposal", blocked_doc, THEME, {"operation": "run", "summary": "Ship the release notes"}, proposal_tool, "allow-scripts allow-forms"])
    outer2 = page2.frame_locator('iframe[data-name="proposal"]')
    outer2.get_by_text("this card cannot approve anything").wait_for(timeout=10000)
    page2.wait_for_timeout(5500)
    check(outer2.locator("iframe.embed-frame").count() == 0, "blocked-frame fallback did not remove embed frame")

    check(not errors, f"page errors: {errors}")
    browser.close()
print("ok")
