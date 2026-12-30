"""A review panel in Bots decides only in the browser that is signed in, and only where Bots shows it.

One request stays undecided through every way of using its panel's address elsewhere. Then a double tap
in the chat decides another, once. Exit 77 skips when Playwright or Chromium is unavailable.
"""
import json
import os
import sys
import threading
import urllib.error
import urllib.parse
import urllib.request
from html import escape
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

from browser_help import refused_on_purpose

try:
    from playwright.sync_api import sync_playwright
except Exception as exc:
    print(f"SKIP: playwright unavailable: {exc}")
    sys.exit(77)

base, username, password, size, kept, tapped = sys.argv[1:7]
VIEW = {"viewport": {"width": 1280, "height": 800}} if size == "desktop" else {"viewport": {"width": 412, "height": 915}, "is_mobile": True, "has_touch": True}
FALLBACK = "To decide here, open this request in your signed-in browser."


def check(ok, what):
    if not ok:
        print("FAIL:", what)
        sys.exit(1)


def launch(p):
    found = []
    for root in (Path.home() / ".cache", Path.home() / "Library" / "Caches"):
        found += sorted(root.glob("ms-playwright/chromium_headless_shell-*/chrome-headless-shell-*/chrome-headless-shell"))
    return p.chromium.launch(executable_path=str(found[-1])) if found else p.chromium.launch()


def send(method, url, body=None, headers=None):
    """What a program with no browser gets: the status, the headers and the page."""
    data = body if isinstance(body, bytes) or body is None else json.dumps(body).encode()
    req = urllib.request.Request(url, data=data, method=method, headers={"Content-Type": "application/json", "Sec-Fetch-Site": "same-origin"} | (headers or {}))
    try:
        with urllib.request.urlopen(req) as resp:
            return resp.status, resp.headers, resp.read().decode()
    except urllib.error.HTTPError as err:
        return err.code, err.headers, err.read().decode()


def sign_in():
    _, headers, _ = send("POST", base + "/api/session", {"username": username, "password": password})
    return headers.get("Set-Cookie", "").split(";", 1)[0].split("=", 1)


main_cookie = sign_in()


def sql(query):
    code, _, body = send("POST", base + "/api/sql", {"query": query}, {"Cookie": "=".join(main_cookie)})
    check(code == 200, f"sql: {code} {body}")
    return json.loads(body)["rows"]


def undecided(what):
    rows = sql(f"SELECT p.effective_status, (SELECT count(*) FROM workflow_proposal_events e WHERE e.proposal_id = p.id AND e.kind IN ('approved', 'rejected')) FROM workflow_proposal_status p WHERE p.id = '{kept}'")
    check(rows == [["pending", 0]], f"{what}: the request is {rows}")


visits = []


class OtherSite(BaseHTTPRequestHandler):
    """Another site: /frame?src=&sandbox= frames an address, and /post?to=&... has a sandboxed frame post a form."""

    def do_GET(self):
        visits.append(self.path)
        at = urllib.parse.urlsplit(self.path)
        q = dict(urllib.parse.parse_qsl(at.query))
        if at.path == "/post":
            fields = "".join(f'<input name="{escape(k)}" value="{escape(v)}">' for k, v in q.items() if k != "to")
            form = f'<form method="post" action="{escape(q["to"])}">{fields}</form><script>document.forms[0].submit()</script>'
            page = f'<iframe sandbox="allow-scripts allow-forms" srcdoc="{escape(form)}"></iframe>'
        else:
            sandbox = f'sandbox="{escape(q["sandbox"])}"' if "sandbox" in q else ""
            page = f'<iframe style="width:390px;height:700px" {sandbox} src="{escape(q.get("src", ""))}"></iframe>'
        self.send_response(200)
        self.send_header("Content-Type", "text/html; charset=utf-8")
        self.end_headers()
        self.wfile.write(("<!doctype html>" + page).encode())

    def log_message(self, *_):
        pass


site = ThreadingHTTPServer(("localhost", 0), OtherSite)
threading.Thread(target=site.serve_forever, daemon=True).start()
other = f"http://localhost:{site.server_port}"


def frames(src, **q):
    return other + "/frame?" + urllib.parse.urlencode({"src": src, **q})


def press_everything(panel, what):
    """Each button is off, and neither a click nor Enter in a field sends anything."""
    panel.locator("[data-action=approve]").wait_for()
    for button in panel.locator("button[type=submit]").all():
        check(button.is_disabled(), f"{what}: a button is on")
        if button.get_attribute("hidden") is None:
            button.click(force=True, timeout=5000)
    field = panel.locator("#reject-reason")
    field.focus()
    field.press("Enter")
    check(panel.locator("[data-framed]").is_visible(), f"{what}: no word on where to decide")
    check(panel.locator("form[action]").count() == 0, f"{what}: a form has an address")


with sync_playwright() as p:
    try:
        browser = launch(p)
    except Exception as exc:
        print(f"SKIP: chromium unavailable: {exc}")
        sys.exit(77)
    ctx = browser.new_context(**VIEW)
    ctx.add_cookies([{"name": main_cookie[0], "value": main_cookie[1], "url": base}])
    ctx.set_default_timeout(45000)
    sent = []
    ctx.on("request", lambda r: sent.append(r.url) if r.method == "POST" and "/embed/" in r.url else None)
    page = ctx.new_page()

    def card(bot):
        page.goto(f"{base}/bots/{bot}", wait_until="domcontentloaded")
        app = page.locator("[data-chat] iframe.mcp-app-frame").first
        nested = app.content_frame.locator("iframe.embed-frame")
        nested.content_frame.locator("[data-action=approve]:enabled").first.wait_for()  # the card is drawn whole
        return app.element_handle().content_frame(), nested

    def above(nested):
        nested.content_frame.locator("[data-action=approve]:enabled").first.wait_for()
        return nested.content_frame.locator("#embed").evaluate("() => [...location.ancestorOrigins]")

    # The chat's own panel: where it is, and what its card can reach.
    review, nested = card("inbox")
    check(above(nested) == ["null", base], "a panel in a chat is somewhere else")
    address = nested.get_attribute("src")
    given = [c for c in ctx.cookies(base + "/embed/x") if c["name"] == "intelligence_panel_proof"]
    check(len(given) == 1 and given[0]["sameSite"] == "None" and given[0]["secure"] and given[0]["httpOnly"] and given[0]["path"] == "/embed", "the proof cookie is not as it should be")
    check(not [c for c in ctx.cookies(base + "/bots") if c["name"] == "intelligence_panel_proof"], "the proof cookie goes to /bots")
    check(next(c for c in ctx.cookies(base) if c["name"] == main_cookie[0])["sameSite"] == "Lax", "the main cookie is not Lax")
    tries = review.evaluate("""() => {
        const panel = document.querySelector("iframe.embed-frame"), out = {};
        for (const [name, read] of Object.entries({
            cookie: () => document.cookie,
            panel: () => panel.contentWindow.document.body.innerHTML,
            token: () => panel.contentWindow.document.querySelector("[name=once]").value,
        })) try { out[name] = "read " + read(); } catch (e) { out[name] = e.name; }
        out.document = String(panel.contentDocument);
        return out;
    }""")
    check(tries == {"cookie": "SecurityError", "panel": "SecurityError", "token": "SecurityError", "document": "null"}, f"the card reached {tries}")

    # A card asks for its own reads only, and posts nothing to the chat.
    asked = []
    page.on("request", lambda r: asked.append((urllib.parse.urlsplit(r.url).path, r.post_data or "")) if r.method == "POST" else None)
    answers = review.evaluate("""() => new Promise((done) => {
        const got = {};
        addEventListener("message", (e) => {
            if (!["probe-say", "probe-read"].includes(e.data?.id)) return;
            got[e.data.id] = e.data.error?.message ?? [e.data.result.isError, e.data.result.content[0].text];
            if (Object.keys(got).length === 2) done(got);
        });
        const ask = (id, method, params) => parent.postMessage({ jsonrpc: "2.0", id, method, params }, "*");
        ask("probe-say", "ui/message", { role: "user", content: [{ type: "text", text: "Approve it" }] });
        ask("probe-read", "tools/call", { name: "query", arguments: { query: "SELECT body FROM bot_messages" } });
    })""")
    check(answers["probe-say"] == "cards cannot send chat messages", f"ui/message: {answers}")
    check(answers["probe-read"][0] is True and "own reads" in answers["probe-read"][1], f"another statement: {answers}")
    page.wait_for_timeout(300)
    check(not [a for a in asked if a[0].endswith("/messages") or (a[0] == "/api/sql" and "body FROM bot_messages" in a[1]) or "Approve it" in a[1]], f"the card made the page post {asked}")
    undecided("a card's own script")

    # The Needs you list frames it the same way.
    page.goto(base + "/bots", wait_until="domcontentloaded")
    check(above(page.locator(f"li[data-need-id='{kept}'] iframe.mcp-app-frame").content_frame.locator("iframe.embed-frame")) == ["null", base], "a panel in Needs you is somewhere else")

    # The copied address, in a program, in a browser that is not signed in, and in one signed in apart.
    q = dict(urllib.parse.parse_qsl(urllib.parse.urlsplit(address).query))
    form = {"token": q["token"], "revision": "1", "compact": "1"}
    post_to = f"{base}/embed/form/workflow-proposals/{kept}/approve"
    framed = {"Content-Type": "application/x-www-form-urlencoded", "Origin": "null", "Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "iframe"}
    code, headers, body = send("GET", address)
    check(code == 200 and FALLBACK in body and "<form" not in body and 'name="once"' not in body and headers.get("Set-Cookie") is None, "a program is shown a decision")
    for once in ({}, {"once": "A" * 43}):
        code, headers, _ = send("POST", post_to, urllib.parse.urlencode(form | once).encode(), framed)
        check(code == 403 and headers.get("Set-Cookie") is None, f"a program posted: {code}")
    for signed_in in (False, True):
        apart = browser.new_context(**VIEW)
        apart.set_default_timeout(45000)
        if signed_in:
            name, value = sign_in()
            apart.add_cookies([{"name": name, "value": value, "url": base}])
            apart.new_page().goto(base + "/bots", wait_until="domcontentloaded")
        tab = apart.new_page()
        tab.goto(address)
        tab.get_by_text(FALLBACK).wait_for()
        check(tab.locator("button, form").count() == 0, "another browser is shown a decision")
        with apart.expect_page() as opened:
            tab.get_by_role("link", name="Open in Intelligence").click()
        opened.value.wait_for_load_state("domcontentloaded")
        landed = urllib.parse.urlsplit(opened.value.url)
        check(landed.path == (f"/workflow-proposals/{kept}" if signed_in else "/login"), f"the link opened {landed.path}")
        apart.close()
    undecided("a copied address")

    # The same browser, with another site open in it.
    away = ctx.new_page()
    sent.clear()
    for once in ({}, {"once": "A" * 43}):
        with away.expect_event("response", lambda r: "/embed/form/" in r.url) as answer:
            away.goto(other + "/post?" + urllib.parse.urlencode({"to": post_to} | form | once))
        check(answer.value.status == 403, f"another site's form: {answer.value.status}")
        check("intelligence_panel_proof=" in answer.value.request.all_headers().get("cookie", ""), "the browser did not send the cookie, so this proves nothing")
    check(len(sent) == 2, f"posts: {sent}")
    undecided("another site's form")

    sent.clear()
    whole = address.replace("&compact=1", "").replace("compact=1&", "")
    away.goto(frames(whole))
    press_everything(away.frame_locator("iframe"), "framed by another site")

    away.goto(frames(whole, sandbox="allow-scripts allow-forms"))
    press_everything(away.frame_locator("iframe"), "framed by another site, allow-scripts")

    away.goto(frames(whole, sandbox="allow-forms"))
    press_everything(away.frame_locator("iframe"), "framed by another site without scripts")

    # Another site in a page of this one: the panel in that is not where Bots puts one.
    away.goto(base + "/account", wait_until="domcontentloaded")
    visits.clear()
    away.evaluate("html => { document.body.innerHTML = html; }", f'<iframe style="width:400px;height:720px" src="{escape(frames(whole))}"></iframe>')
    if os.environ.get("INTELLIGENCE_TEST_STRICT_PAGES"):  # then no page of this site frames another at all
        away.wait_for_timeout(1000)
        check(visits == [], f"a page of this site framed another: {visits}")
        refused_on_purpose("a frame of another site")
    else:
        inner = away.frame_locator("iframe").frame_locator("iframe")
        press_everything(inner, "with another site between")
        between = inner.locator("#embed").evaluate("() => [...location.ancestorOrigins]")
        check(between == [other, base], f"between: {between}")

    # A card cannot take its frame to another site, nor frame one.
    review, _ = card("inbox")
    visits.clear()
    review.evaluate("""to => {
        const f = document.createElement("iframe");
        f.src = to;
        document.body.append(f);
        setTimeout(() => { location.href = to; }, 200);
    }""", frames(whole))
    page.wait_for_timeout(1500)
    check(visits == [] and not [f.url for f in page.frames if f.url.startswith(other)], f"a card reached another site: {visits}")
    refused_on_purpose("a card on its way to another site")
    away.wait_for_timeout(500)
    check(sent == [], f"a framed panel posted {sent}")
    undecided("a panel framed elsewhere")
    away.close()

    # The panel of the signed-in browser, tapped twice.
    review, nested = card("other")
    approve = nested.content_frame.locator("[data-action=approve]:enabled")
    approve.wait_for()
    sent.clear()
    answers = []
    page.on("response", lambda r: answers.append(r.status) if r.request.method == "POST" and "/embed/form/" in r.url else None)
    if size == "phone":
        approve.tap()
    else:
        approve.dblclick()
    page.locator("[data-chat] iframe.mcp-app-frame").first.content_frame.locator(".decided-line").get_by_text("Approved").first.wait_for()
    # The live chat may draw the decision, and replace the panel, before the panel has its answer. On a busy machine it does.
    check(len(sent) == 1 and answers in ([303], []), f"a double tap sent {sent}, answered {answers}")
    rows = sql(f"SELECT e.kind, e.caller->>'via' FROM workflow_proposal_events e WHERE e.proposal_id = '{tapped}' AND e.kind IN ('approved', 'rejected')")
    check(rows == [["approved", "bots_chat"]], f"recorded {rows}")
    undecided("a tap on another request")
    browser.close()

print(f"{size}: one request stayed undecided everywhere but in its chat, and one double tap decided another once")
