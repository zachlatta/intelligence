"""Headless Chromium E2E test of inline sign-off inside an MCP Apps host.

TestMCPSignoffBrowser serves Intelligence with PUBLIC_URL set to the test server's origin and three
synthetic runs waiting on a sign-off. This script acts as an MCP Apps host (like T3 Code, whose
sandbox is allow-scripts allow-forms, and like PDW, which lists every tool as intelligence__<tool>):
1. An ordinary V1 sign-off, at 390 px and 760 px, in T3 Code's opaque-origin sandbox behind a
   prefixing host that knows only intelligence__<tool> and tells the card its tool's name in
   hostContext.toolInfo: the card reads through intelligence__query, frames the panel without login
   or cookies, and nothing in it is wider than the viewport. Whoever holds only the MCP result (the
   agent) posts the panel's forms without the password: refused. Approve without a password is
   blocked by the form. The owner replies without approving, with the password: the run gets the
   reply and the card turns Answered, with no sign-off.
2. A required V1 sign-off in a same-origin sandbox: the owner approves with the password.
3. A V2 run parked for its sign-off, at 390 px: the card says so and frames the panel.
4. A sign-off that also asks for secrets, light and dark, in T3 Code's sandbox: the panel has a masked
   field for each. Enter in a field, or a blank one, sends nothing; the owner gives them and approves
   with the password, and no value reaches the card, the host page or a URL.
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

base, token, password, ordinary_id, required_id, parked_id, out_dir, secret_id, secret_token, secret_pem = sys.argv[1:11]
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


def events_of(rid):
    res = mcp("tools/call", {"name": "query", "arguments": {"query": f"SELECT coalesce(string_agg(kind, ',' ORDER BY id), '') AS k FROM workflow_run_events WHERE run_id = '{rid}' AND kind IN ('ask', 'reply', 'signoff_approved')"}})
    return res["structuredContent"]["rows"][0][0]


def show(rid):
    shown = mcp("tools/call", {"name": "show_signoff", "arguments": {"id": rid}})
    check(not shown.get("isError"), f"show_signoff: {shown}")
    return shown


read = mcp("resources/read", {"uri": "ui://intelligence/review"})
app = read["contents"][0]
frame_domains = app["_meta"]["ui"]["csp"]["frameDomains"]
check(frame_domains == [base], f"frameDomains = {frame_domains}, want [{base}]")
csp = f"default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; frame-src {' '.join(frame_domains)}"
DOC = app["text"].replace("<head>", f'<head><meta http-equiv="Content-Security-Policy" content="{csp}">', 1)

THEME = {
    "--background": "#f7f7f8", "--foreground": "#18181b", "--card": "#ffffff", "--card-foreground": "#18181b",
    "--border": "#e4e4e7", "--primary": "#2f5bd3", "--primary-foreground": "#ffffff",
    "--destructive": "#dc2626", "--muted": "#f1f1f3", "--muted-foreground": "#6b6b76", "--radius": "10px",
}

HOST = """
<!doctype html><html><head><meta name="viewport" content="width=device-width, initial-scale=1"><style>
body { margin: 0; padding: 12px; background: #f7f7f8; font: 14px system-ui, sans-serif; color: #18181b; }
.msg { max-width: 700px; margin: 0 auto 14px; }
.bubble { background: #ececf0; border-radius: 12px; padding: 10px 14px; margin-bottom: 10px; }
.tool { font: 12px ui-monospace, monospace; color: #6b6b76; margin: 6px 0; }
iframe { width: 100%; border: 0; display: block; height: 80px; }
</style></head><body>
<div class="msg"><div class="bubble">The run is ready for your sign-off. Here it is; only you can approve it.</div>
<div class="tool">intelligence · show_signoff</div><div id="slot"></div></div>
</body></html>
"""

# An MCP Apps host. With prefixed set it knows only intelligence__<tool> (as PDW lists them) and
# tells the card its own tool's name in hostContext.toolInfo, as the spec's host context does.
HOST_JS = """
([doc, theme, input, result, sandbox, prefixed, mode]) => {
  const frame = document.createElement('iframe');
  frame.setAttribute('sandbox', sandbox);
  frame.srcdoc = doc;
  frame.dataset.name = 'card';
  document.getElementById('slot').append(frame);
  window.openedLinks = [];
  window.toolNames = [];
  const reply = (id, result) => frame.contentWindow.postMessage({ jsonrpc: '2.0', id, result }, '*');
  const toolName = prefixed ? 'intelligence__show_signoff' : 'show_signoff';
  window.addEventListener('message', async (ev) => {
    if (ev.source !== frame.contentWindow) return;
    const msg = ev.data;
    switch (msg.method) {
      case 'ui/initialize':
        reply(msg.id, { protocolVersion: '2026-01-26', hostInfo: { name: 'test-host', version: '1' },
          hostCapabilities: { openLinks: {}, serverTools: {} },
          hostContext: { theme: mode, styles: { variables: theme }, displayMode: 'inline',
            toolInfo: { id: 1, tool: { name: toolName, inputSchema: { type: 'object' } } } } });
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

DARK = {
    "--background": "#09090b", "--foreground": "#fafafa", "--card": "#18181b", "--card-foreground": "#fafafa",
    "--border": "#27272a", "--primary": "#fafafa", "--primary-foreground": "#18181b",
    "--destructive": "#f87171", "--muted": "#27272a", "--muted-foreground": "#a1a1aa", "--radius": "10px",
}

errors = []


def open_card(browser, rid, sandbox, width, prefixed=False, theme="light"):
    ctx = browser.new_context(viewport={"width": width, "height": 1400}, device_scale_factor=2)
    page = ctx.new_page()
    page.on("pageerror", lambda e: errors.append(str(e)))
    page.expose_function("hostToolsCall", lambda raw: mcp("tools/call", json.loads(raw)))
    page.set_content(HOST)
    shown = show(rid)
    if theme == "dark":
        page.add_style_tag(content="body { background: #09090b !important; color: #fafafa !important }")
    page.evaluate(HOST_JS, [DOC, DARK if theme == "dark" else THEME, {"id": rid[:8]}, shown, sandbox, prefixed, theme])
    card = page.frame_locator('iframe[data-name="card"]')
    return ctx, page, card, shown


def no_cookies(ctx):
    check(len(ctx.cookies()) == 0, f"unexpected cookies: {ctx.cookies()}")


def card_text(page):
    return page.frame_locator('iframe[data-name="card"]').locator("#app").inner_text()


def fits(page, width, label):
    """Nothing in the host page, the card or its panel is wider than its frame."""
    for f in page.frames:
        w = f.evaluate("[document.documentElement.scrollWidth, document.documentElement.clientWidth]")
        check(w[0] <= w[1] + 1, f"{label} at {width}px: a frame scrolls sideways ({w[0]} > {w[1]}) in {f.url[:80]}")
    check(page.evaluate("document.documentElement.scrollWidth") <= width, f"{label} at {width}px: the page scrolls sideways")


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


def ordinary_reply(browser):
    for width in (390, 760):
        ctx, page, card, shown = open_card(browser, ordinary_id, "allow-scripts allow-forms", width, prefixed=True)
        inner = card.frame_locator("iframe.embed-frame")
        card.get_by_text("Waiting on your sign-off").first.wait_for(timeout=10000)
        card.get_by_text("Approve the docs change?").first.wait_for(timeout=5000)
        inner.get_by_role("button", name="Approve sign-off").wait_for(timeout=10000)
        card.get_by_text("Only you can sign off or reply").wait_for(timeout=5000)
        names = page.evaluate("window.toolNames")
        check(names and all(n == "intelligence__query" for n in names), f"tool names through the prefix: {names}")
        page.wait_for_timeout(400)
        fits(page, width, "ready")
        page.screenshot(path=os.path.join(out_dir, f"signoff-ready-{width}.png"), full_page=True)
        if width == 390:
            inner.locator("details.reply-instead > summary").click()
            page.wait_for_timeout(300)
            fits(page, width, "reply open")
            page.screenshot(path=os.path.join(out_dir, "signoff-reply-open-390.png"), full_page=True)
            ctx.close()
            continue

        # The agent holding the MCP result posts the forms without the password: refused.
        embed = shown["structuredContent"]["embedURL"]
        q = urllib.parse.parse_qs(urllib.parse.urlparse(embed).query)
        link_token = q["token"][0]
        with urllib.request.urlopen(embed) as resp:
            html = resp.read().decode()
        version = re.search(r'data-version="([^"]+)"', html).group(1)
        check(version == f"{ordinary_id}:{q['ask'][0]}", f"version {version} is not the link's ask {q['ask']}")
        for action, fields in [("approve", {"token": link_token, "version": version}),
                               ("approve", {"token": link_token, "version": version, "password": token}),
                               ("reply", {"token": link_token, "version": version, "text": "Approved, go ahead"})]:
            code, loc = form_post(f"/embed/form/signoffs/{ordinary_id}/{action}", fields)
            check(code == 303 and "err=" in loc and "decided=" not in loc, f"MCP-result-only {action} = {code} {loc}")
        check(events_of(ordinary_id) == "ask", "a decision without the password changed the run")

        # Approve sign-off with no password: the form will not submit.
        inner.get_by_role("button", name="Approve sign-off").click()
        page.wait_for_timeout(500)
        check(events_of(ordinary_id) == "ask", "Approve sign-off without a password submitted")

        # The owner replies without approving.
        inner.locator("details.reply-instead > summary").click()
        inner.locator('#reply-form textarea[name="text"]').fill("Shorten the title first.")
        inner.locator("#reply-password").fill(password)
        inner.locator("#reply-password").press("Enter")
        check(events_of(ordinary_id) == "ask", "Enter sent the reply")
        note = inner.locator('#approve-form input[name="text"]')
        note.fill("Docs only.")
        inner.get_by_role("button", name="Send reply").click()
        inner.get_by_text("approval note", exact=False).wait_for(timeout=3000)
        check(note.input_value() == "Docs only.", "reply discarded the approval note")
        note.fill("")
        inner.get_by_role("button", name="Send reply").click()
        card.get_by_text("Answered").first.wait_for(timeout=10000)
        check(events_of(ordinary_id) == "ask,reply", f"events after the reply: {events_of(ordinary_id)}")
        text = card_text(page)
        check(password not in text and password not in page.content(), "the password reached the card or host")
        no_cookies(ctx)
        page.wait_for_timeout(300)
        fits(page, width, "answered")
        page.screenshot(path=os.path.join(out_dir, f"signoff-answered-{width}.png"), full_page=True)
        ctx.close()


def required_approve(browser):
    ctx, page, card, _ = open_card(browser, required_id, "allow-scripts allow-same-origin allow-forms", 760)
    inner = card.frame_locator("iframe.embed-frame")
    card.get_by_text("Required sign-off").first.wait_for(timeout=10000)
    inner.get_by_text("Only Approve sign-off moves this run past the step").wait_for(timeout=10000)
    inner.locator('#approve-form input[name="text"]').fill("Docs only.")
    inner.locator("#approve-password").fill(password)
    inner.locator("[data-action=approve]:enabled").wait_for()
    inner.locator('#approve-form input[name="text"]').press("Enter")
    inner.locator("#approve-password").press("Enter")
    check(events_of(required_id) == "ask", "Enter approved the sign-off")
    inner.get_by_role("button", name="Approve sign-off").click()
    card.get_by_text("Answered").first.wait_for(timeout=10000)
    check(events_of(required_id) == "ask,reply,signoff_approved", f"events after approval: {events_of(required_id)}")
    check(card.locator("iframe.embed-frame").count() == 0, "the panel is still framed after the decision")
    no_cookies(ctx)
    ctx.close()


def parked(browser):
    ctx, page, card, shown = open_card(browser, parked_id, "allow-scripts allow-forms", 390)
    check(shown["structuredContent"]["kind"] == "parked", f"show_signoff kind: {shown}")
    inner = card.frame_locator("iframe.embed-frame")
    card.get_by_text("Sign-off · parked run").first.wait_for(timeout=10000)
    inner.get_by_role("button", name="Approve sign-off").wait_for(timeout=10000)
    page.wait_for_timeout(400)
    fits(page, 390, "parked")
    page.screenshot(path=os.path.join(out_dir, "signoff-parked-390.png"), full_page=True)
    ctx.close()


def with_secrets(browser):
    for width, theme in ((390, "light"), (760, "light"), (390, "dark")):
        # The system is light throughout: a dark host's card and panel follow the host.
        ctx, page, card, shown = open_card(browser, secret_id, "allow-scripts allow-forms", width, theme=theme)
        check(shown["structuredContent"]["secretsPending"] == ["Deploy token", "Signing key"], f"secretsPending: {shown}")
        inner = card.frame_locator("iframe.embed-frame")
        inner.get_by_text("written by the agent, not by Intelligence").wait_for(timeout=10000)
        card.get_by_text("It also asks for 2 secrets").wait_for(timeout=5000)
        page.wait_for_timeout(300)
        scheme = inner.locator("html").evaluate("el => getComputedStyle(el).colorScheme")
        check(scheme == theme, f"panel colour scheme {scheme} in a {theme} host")
        fits(page, width, "secrets")
        gap = inner.locator("#decide-form").evaluate("""f => f.querySelector('[data-action=approve]').getBoundingClientRect().top
            - f.querySelector('#approve-password').getBoundingClientRect().bottom""")
        check(gap <= 12, f"{gap}px between the password and Approve")
        page.screenshot(path=os.path.join(out_dir, f"signoff-secrets-{theme}-{width}.png"), full_page=True)
        if (width, theme) != (390, "dark"):
            ctx.close()
            continue
        urls = []
        page.on("request", lambda r: urls.append(r.url))
        token_field, key_field = inner.locator(".slots input"), inner.locator(".slots textarea")
        token_field.fill(secret_token)
        check(token_field.get_attribute("type") == "password", "the token shows")
        check(key_field.evaluate("el => getComputedStyle(el).webkitTextSecurity") == "disc", "the key shows")
        # A blank field, and Enter, send nothing.
        inner.locator("#approve-password").fill(password)
        inner.get_by_role("button", name="Approve sign-off").click()
        inner.locator("#approve-password").press("Enter")
        key_field.fill(secret_pem)
        inner.locator("#approve-password").press("Enter")
        page.wait_for_timeout(400)
        check(events_of(secret_id) == "ask", "a blank field or Enter answered the ask")
        inner.get_by_role("button", name="Approve sign-off").click()
        card.get_by_text("Answered").first.wait_for(timeout=10000)
        check(events_of(secret_id) == "ask,reply,signoff_approved", f"events with secrets: {events_of(secret_id)}")
        seen = card_text(page) + page.content() + " ".join(urls)
        for value in (secret_token, "NEVER_LEAK_PEM", password):
            check(value not in seen, "a value reached the card, the host or a URL")
        no_cookies(ctx)
        ctx.close()


with sync_playwright() as p:
    exe = cached_chromium()
    try:
        browser = p.chromium.launch(executable_path=exe) if exe else p.chromium.launch()
    except Exception as exc:
        print(f"SKIP: chromium unavailable: {exc}")
        sys.exit(77)
    ordinary_reply(browser)
    required_approve(browser)
    parked(browser)
    with_secrets(browser)
    check(not errors, f"page errors: {errors}")
    browser.close()
print("ok")
