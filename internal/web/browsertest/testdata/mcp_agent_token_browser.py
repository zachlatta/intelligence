"""Headless Chromium E2E test of inline agent token review inside an MCP Apps host.

TestMCPAgentTokenBrowser serves Intelligence with PUBLIC_URL set to the test server's origin and
synthetic agent token requests a host key made. This script acts as an MCP Apps host (like T3
Code, and like PDW, which prefixes every tool name with its connection):
1. Same-origin sandbox: show_agent_token's card shows who asked, why, the targets, actions and
   lifetime, and frames the panel without login or cookies, with every action asked for checked
   and no password field: it decides like the other mutations' panels. A fetch of the panel's form
   (not a native form post) is refused. The owner narrows to input for one hour and approves: the
   card shows the grant.
2. T3 Code's opaque-origin sandbox behind a PDW-style tool-prefix shim (tools/call names arrive
   as intelligence__query): the owner denies; the card turns Denied.
3. A request decided on /agent-tokens while its card is open: Refresh shows it and drops the panel.
4. A request that ended undecided: the card says so and frames nothing.
5. No embed origin (no PUBLIC_URL): no panel; Open in Intelligence opens /agent-tokens#token-<id>.
Writes PNG frames to out_dir. Exit 77 skips when Playwright/Chromium is unavailable.
"""
import glob
import json
import os
import re
import sys
import urllib.error
import urllib.parse
import urllib.request
from pathlib import Path

try:
    from playwright.sync_api import sync_playwright
except Exception as exc:
    print(f"SKIP: playwright unavailable: {exc}")
    sys.exit(77)

base, token, username, password, approve_id, deny_id, elsewhere_id, ended_id, fallback_id, out_dir = sys.argv[1:11]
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


def status_of(tid):
    res = mcp("tools/call", {"name": "query", "arguments": {"query": f"SELECT status, effective_status FROM agent_approval_token_status WHERE id = '{tid}'"}})
    return res["structuredContent"]["rows"][0]


def show(tid):
    shown = mcp("tools/call", {"name": "show_agent_token", "arguments": {"id": tid}})
    check(not shown.get("isError"), f"show_agent_token: {shown}")
    raw = json.dumps(shown)
    check("iaptc_" not in raw and "iapt_" not in raw and "claim" not in raw.lower(), f"show_agent_token leaks a secret: {raw}")
    return shown


read = mcp("resources/read", {"uri": "ui://intelligence/review"})
app = read["contents"][0]
frame_domains = app["_meta"]["ui"]["csp"]["frameDomains"]
check(frame_domains == [base], f"frameDomains = {frame_domains}, want [{base}]")
csp = f"default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; frame-src {' '.join(frame_domains)}"
DOC = app["text"].replace("<head>", f'<head><meta http-equiv="Content-Security-Policy" content="{csp}">', 1)

# What a proxy that lists tools as <connection>__<tool> puts first in the view's <head>: it
# renames the view's tools/call to the prefixed name and presents the host's answers as coming
# from the window the view posts to.
PREFIX_SHIM = """<script>(function(){var prefix="intelligence__",host=window.parent;
function rename(m){if(!m||m.method!=="tools/call"||!m.params||typeof m.params.name!=="string"||m.params.name.indexOf(prefix)===0)return m;
var c=Object.assign({},m);c.params=Object.assign({},m.params,{name:prefix+m.params.name});return c;}
var shim={postMessage:function(m,o,t){return host.postMessage(rename(m),o,t);}};
window.addEventListener("message",function(e){if(e.source===host){try{Object.defineProperty(e,"source",{value:shim,configurable:true});}catch(_){}}},true);
Object.defineProperty(window,"parent",{configurable:true,get:function(){return shim;}});})();</script>"""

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
<div class="msg"><div class="bubble">An agent is asking for an approval token. Here is what it asks for; only you can decide.</div>
<div class="tool">intelligence · show_agent_token</div><div id="slot"></div></div>
</body></html>
"""

HOST_JS = """
([doc, theme, input, result, sandbox, prefixed]) => {
  const frame = document.createElement('iframe');
  frame.setAttribute('sandbox', sandbox);
  frame.srcdoc = doc;
  frame.dataset.name = 'card';
  document.getElementById('slot').append(frame);
  window.openedLinks = [];
  window.toolNames = [];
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
        window.openedLinks.push(msg.params.url);
        reply(msg.id, {});
        return;
      case 'tools/call': {
        const name = msg.params.name;
        window.toolNames.push(name);
        if (prefixed) {
          // A prefixing proxy knows only intelligence__<tool>.
          if (!name.startsWith('intelligence__')) {
            frame.contentWindow.postMessage({ jsonrpc: '2.0', id: msg.id, error: { code: -32602, message: 'unknown tool ' + name } }, '*');
            return;
          }
          msg.params = Object.assign({}, msg.params, { name: name.slice('intelligence__'.length) });
        }
        reply(msg.id, await window.hostToolsCall(JSON.stringify(msg.params)));
        return;
      }
    }
    if (msg.id !== undefined) frame.contentWindow.postMessage({ jsonrpc: '2.0', id: msg.id, error: { code: -32601, message: 'unsupported' } }, '*');
  });
}
"""

errors = []


def open_card(browser, tid, sandbox, doc=DOC, prefixed=False):
    ctx = browser.new_context(viewport={"width": 760, "height": 1300}, device_scale_factor=2)
    page = ctx.new_page()
    page.on("pageerror", lambda e: errors.append(str(e)))
    page.expose_function("hostToolsCall", lambda raw: mcp("tools/call", json.loads(raw)))
    page.set_content(HOST)
    shown = show(tid)
    page.evaluate(HOST_JS, [doc, THEME, {"id": tid[:8]}, shown, sandbox, prefixed])
    card = page.frame_locator('iframe[data-name="card"]')
    return ctx, page, card, shown


def no_cookies(ctx):
    check(len(ctx.cookies()) == 0, f"unexpected cookies: {ctx.cookies()}")


def card_text(page):
    return page.frame_locator('iframe[data-name="card"]').locator("#app").inner_text()


def form_post(path, fields, origin="null"):
    data = urllib.parse.urlencode(fields, doseq=True).encode()
    req = urllib.request.Request(base + path, data=data, method="POST", headers={
        "Content-Type": "application/x-www-form-urlencoded", "Origin": origin, "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "iframe",
    })

    class NoRedirect(urllib.request.HTTPRedirectHandler):
        def redirect_request(self, *a, **k):
            return None

    try:
        with urllib.request.build_opener(NoRedirect).open(req) as resp:
            return resp.status, resp.headers.get("Location", "")
    except urllib.error.HTTPError as e:
        return e.code, e.headers.get("Location", "")


def approve_narrowed(browser):
    ctx, page, card, shown = open_card(browser, approve_id, "allow-scripts allow-same-origin allow-forms")
    inner = card.frame_locator("iframe.embed-frame")
    card.get_by_text("Waiting for your decision").first.wait_for(timeout=10000)
    for want in ["agent-docs", "host-1", "Approve the docs sign-offs while I am away", "One workflow", "8 hours from approval", "approve, input"]:
        card.get_by_text(want).first.wait_for(timeout=5000)
    inner.get_by_role("button", name="Approve").wait_for(timeout=10000)
    card.get_by_text("Only you can decide").wait_for(timeout=5000)
    page.wait_for_timeout(300)
    page.screenshot(path=os.path.join(out_dir, "agent-token-ready.png"), full_page=True)

    # The panel asks for no password and starts with every action asked for checked.
    check(inner.locator('input[name="password"]').count() == 0, "the panel asks for the password")
    for action in ["approve", "input"]:
        check(inner.locator(f'input[name="actions"][value="{action}"]').is_checked(), f"{action} is not checked as asked")

    # A fetch (not the panel's native form post) is refused.
    embed = shown["structuredContent"]["embedURL"]
    link_token = urllib.parse.parse_qs(urllib.parse.urlparse(embed).query)["token"][0]
    with urllib.request.urlopen(embed) as resp:
        html = resp.read().decode()
    version = re.search(r'data-version="([0-9a-f]{32})"', html).group(1)
    req = urllib.request.Request(base + f"/embed/form/agent-tokens/{approve_id}/approve",
                                 data=urllib.parse.urlencode({"token": link_token, "version": version}).encode(), method="POST",
                                 headers={"Content-Type": "application/x-www-form-urlencoded", "Origin": "null", "Sec-Fetch-Mode": "cors"})
    try:
        urllib.request.urlopen(req)
        check(False, "a fetch of the panel's form was accepted")
    except urllib.error.HTTPError as e:
        check(e.code == 403, f"fetch of the panel's form = {e.code}")
    check(status_of(approve_id)[0] == "pending", "a refused fetch changed the request")

    # Narrow to input for one hour and approve.
    inner.locator('input[name="actions"][value="approve"]').uncheck()
    inner.locator('select[name="ttl"]').select_option("1h")
    page.wait_for_timeout(200)
    page.screenshot(path=os.path.join(out_dir, "agent-token-narrowing.png"), full_page=True)
    inner.get_by_role("button", name="Approve").click()
    card.get_by_text("Approved · waiting for the agent to claim it").first.wait_for(timeout=10000)
    card.get_by_text("Granted").first.wait_for(timeout=5000)
    check(card.locator("iframe.embed-frame").count() == 0, "the panel is still framed after the decision")
    text = card_text(page)
    check("1 hour" in text and "in a chat" in text, f"card after approval: {text}")
    no_cookies(ctx)
    page.wait_for_timeout(300)
    page.screenshot(path=os.path.join(out_dir, "agent-token-approved.png"), full_page=True)
    ctx.close()


def deny_nested_prefixed(browser):
    doc = DOC.replace("<head>", "<head>" + PREFIX_SHIM, 1)
    ctx, page, card, _ = open_card(browser, deny_id, "allow-scripts allow-forms", doc=doc, prefixed=True)
    inner = card.frame_locator("iframe.embed-frame")
    card.get_by_text("Every run in this account").first.wait_for(timeout=10000)
    inner.get_by_role("button", name="Deny").wait_for(timeout=10000)
    names = page.evaluate("window.toolNames")
    check(names and all(n == "intelligence__query" for n in names), f"tool names through the prefix: {names}")
    inner.locator('input[name="note"]').fill("Too broad")
    inner.locator("[data-action=approve]:enabled").wait_for()
    posts = []
    page.on("request", lambda r: posts.append(urllib.parse.urlsplit(r.url).path.rsplit("/", 1)[-1])
            if r.method == "POST" and "/embed/form/" in r.url else None)
    inner.locator('input[name="note"]').press("Enter")
    check(not posts, "Enter in the note submitted the request")
    inner.locator('input[name="actions"]').first.press("Enter")
    check(not posts and status_of(deny_id)[0] == "pending", "Enter decided the request")
    # List boxes exercise the implicit submit path of closed macOS Chromium menus on Linux.
    for name in ("ttl", "scope"):
        select = inner.locator(f"select[name={name}]")
        select.evaluate("el => el.size = 2")
        select.press("Enter")
        page.wait_for_timeout(150)  # Allow a native form navigation to reach Playwright.
        check(not posts, f"Enter on {name} posted {posts}")
        select.evaluate("el => el.removeAttribute('size')")
    check(status_of(deny_id)[0] == "pending", "Enter on a select decided the request")
    inner.get_by_role("button", name="Deny").click()
    card.get_by_text("Denied").first.wait_for(timeout=10000)
    check(posts == ["deny"], f"unexpected decisions: {posts}")
    card.get_by_text("Too broad").first.wait_for(timeout=5000)
    check(status_of(deny_id)[0] == "denied", "deny did not deny")
    no_cookies(ctx)
    page.wait_for_timeout(300)
    page.screenshot(path=os.path.join(out_dir, "agent-token-denied-nested.png"), full_page=True)
    ctx.close()


def decided_elsewhere(browser):
    ctx, page, card, _ = open_card(browser, elsewhere_id, "allow-scripts allow-forms")
    inner = card.frame_locator("iframe.embed-frame")
    inner.get_by_role("button", name="Approve").wait_for(timeout=10000)
    # The owner approves it on /agent-tokens in a signed-in browser.
    req = urllib.request.Request(base + "/api/session", data=json.dumps({"username": username, "password": password}).encode(),
                                 method="POST", headers={"Content-Type": "application/json", "Sec-Fetch-Site": "same-origin"})
    with urllib.request.urlopen(req) as resp:
        cookie = resp.headers.get("Set-Cookie").split(";", 1)[0]
    req = urllib.request.Request(base + f"/api/agent-tokens/{elsewhere_id}/approve", data=b'{"actions":["deny"]}', method="POST",
                                 headers={"Content-Type": "application/json", "Sec-Fetch-Site": "same-origin", "Cookie": cookie})
    with urllib.request.urlopen(req) as resp:
        check(resp.status == 200, f"browser approve = {resp.status}")
    card.locator('[data-action="refresh"]').click()
    card.get_by_text("Approved · waiting for the agent to claim it").first.wait_for(timeout=10000)
    card.get_by_text("in Intelligence").first.wait_for(timeout=5000)
    check(card.locator("iframe.embed-frame").count() == 0, "the panel is still framed after a decision elsewhere")
    ctx.close()


def ended(browser):
    ctx, page, card, shown = open_card(browser, ended_id, "allow-scripts allow-forms")
    check("embedURL" not in shown["structuredContent"], f"an ended request has an embedURL: {shown}")
    card.get_by_text("Ended undecided").first.wait_for(timeout=10000)
    check(card.locator("iframe.embed-frame").count() == 0, "an ended request framed a panel")
    ctx.close()


def fallback(browser):
    doc = re.sub(r' data-embed-origin="[^"]*"', "", DOC)
    ctx, page, card, _ = open_card(browser, fallback_id, "allow-scripts allow-forms", doc=doc)
    card.get_by_text("Waiting for your decision").first.wait_for(timeout=10000)
    card.get_by_text("Decide it in Intelligence; this card cannot decide anything.").wait_for(timeout=5000)
    check(card.locator("iframe.embed-frame").count() == 0, "framed a panel without an embed origin")
    card.locator('[data-action="open"]').click()
    page.wait_for_timeout(300)
    links = page.evaluate("window.openedLinks")
    check(links == [f"{base}/agent-tokens#token-{fallback_id}"], f"opened links = {links}")
    page.screenshot(path=os.path.join(out_dir, "agent-token-fallback.png"), full_page=True)
    ctx.close()


with sync_playwright() as p:
    exe = cached_chromium()
    try:
        browser = p.chromium.launch(executable_path=exe) if exe else p.chromium.launch()
    except Exception as exc:
        print(f"SKIP: chromium unavailable: {exc}")
        sys.exit(77)
    approve_narrowed(browser)
    deny_nested_prefixed(browser)
    decided_elsewhere(browser)
    ended(browser)
    fallback(browser)
    check(not errors, f"page errors: {errors}")
    browser.close()
print("ok")
