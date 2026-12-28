"""A tab left open past expiry renews an idle panel. Signing out ends both GET and POST."""
import json
import os
import re
import sys
from pathlib import Path

try:
    from playwright.sync_api import expect, sync_playwright
except Exception as exc:
    print(f"SKIP: playwright unavailable: {exc}")
    sys.exit(77)

import glob, urllib.request
CARD = '[data-chat] div.bot-mcp-card'
def launch(playwright):
    found = []
    for root in (Path.home() / ".cache", Path.home() / "Library" / "Caches"):
        found += sorted(glob.glob(str(root / "ms-playwright" / "chromium_headless_shell-*" / "chrome-headless-shell-*" / "chrome-headless-shell")))
    return playwright.chromium.launch(executable_path=found[-1]) if found else playwright.chromium.launch()


def session_cookie(origin, username, password):
    req = urllib.request.Request(origin + "/api/session", data=json.dumps({"username": username, "password": password}).encode(),
                                 method="POST", headers={"Content-Type": "application/json", "Sec-Fetch-Site": "same-origin"})
    with urllib.request.urlopen(req) as resp:
        name, value = resp.headers.get("Set-Cookie", "").split(";", 1)[0].split("=", 1)
    return {"name": name, "value": value, "url": origin}


def without_proof(page, first):
    page.add_init_script("""
        window.renewals = 0;
        addEventListener("message", ({data}) => {
            if (data?.method === "intelligence/panel-activity" && data.params?.renew) window.renewals++;
        });
    """)
    for slug in ("team", "run", "schedule", "token", "signoff"):
        with page.expect_response(lambda r: "/embed/" in r.url and r.request.resource_type == "document"):
            page.goto(base_url + "/bots/" + slug, wait_until="domcontentloaded")
        review = page.locator(CARD).first.frame_locator("iframe.mcp-app-frame")
        if slug == "team":
            expect(review.locator(".group-bot-row")).to_have_count(2)
        panel = review.frame_locator("iframe.embed-frame")
        link = panel.get_by_role("link", name="Open in Intelligence")
        link.wait_for()
        original = link.element_handle()
        page.wait_for_timeout(4000)  # past a status poll, and many immediate renewals
        count = page.evaluate("window.renewals")
        if out := os.getenv("PANEL_BROWSER_OUT"):
            page.screenshot(path=f"{out}/{slug}.png")
        assert count == 0, f"{slug}: {count} renewals without proof"
        assert original.is_visible()
        assert panel.locator("#needs-proof").is_visible()
        assert panel.locator("button, form").count() == 0
        target = link.get_attribute("href")
        if slug == "team":
            assert target == "/workflow-proposals/" + first
        with page.context.expect_page() as opened:
            link.tap()
        opened.value.wait_for_url(base_url + target, wait_until="domcontentloaded")
        opened.value.close()
        print(f"{slug}: signed-in link opened, no controls, {count} renewals")


def group_decision(page, mode, first, second):
    needs = mode == "needs"
    page.goto(base_url + ("/bots" if needs else "/bots/team"), wait_until="domcontentloaded")
    root = page.locator("li[data-need=proposal]" if needs else CARD).first
    if needs and root.get_attribute("data-need-id") == second:
        first, second = second, first
    review = root.frame_locator("iframe.mcp-app-frame")
    nested = review.locator("iframe.embed-frame")
    panel = nested.content_frame
    approve = panel.locator("[data-action=approve]")
    approve.wait_for()
    if mode == "duplicate":
        # Exercise the real app's renewal path with unchanged membership.
        before = nested.get_attribute("src")
        panel.locator("#embed").evaluate("() => parent.postMessage({type:'intelligence:embed-changed'}, '*')")
        expect(nested).not_to_have_attribute("src", before)
        approve.wait_for()
        assert nested.get_attribute("src") != before
    if mode in ("partial", "duplicate"):
        empty = mode == "partial"
        if empty:
            for item in (first, second):
                panel.locator(f'input[value="{item}"]').uncheck()
        with page.expect_response(lambda r: "/embed/bot-groups/" in r.url and r.request.method == "GET") as fresh:
            with page.expect_response(lambda r: "/embed/form/bot-groups/" in r.url) as refused:
                approve.tap()
            assert refused.value.status == (400 if empty else 409)
            assert 'name="once"' not in refused.value.text()
        assert fresh.value.status == 200
        message = "Select at least one bot" if empty else "another request here changes the same bot"
        panel.get_by_text(message, exact=False).wait_for()
        for item in (first, second):
            assert panel.locator(f'input[value="{item}"]').is_checked() != empty
        print(f"After {refused.value.status}, the GET restored the explanation and choices")
        panel.locator(f'input[value="{second}"]').check()
        panel.locator(f'input[value="{first}"]').uncheck()
    assert panel.locator(f'input[value="{second}"]').is_checked()
    approve.tap()
    scope = "[data-group-result]" if needs else "[data-chat]"

    def result(proposal):
        return page.frame_locator(f'{scope} [data-card-id="{proposal}"] iframe.mcp-app-frame')

    def undo(card, proposal):
        return card.frame_locator("iframe.embed-frame").locator(f'[data-proposal-id="{proposal}"] [data-action=undo]')

    sibling = result(second)
    undo(sibling, second).wait_for()
    if mode in ("partial", "duplicate"):
        if mode == "partial":
            panel.locator(f'[data-proposal-id="{first}"] [data-action=approve]').wait_for()
        print("Approved the checked sibling and offered its own Undo")
        return
    lead = result(first) if needs else review
    undo(lead, first).wait_for()
    assert lead.locator(".decided-line").inner_text() != sibling.locator(".decided-line").inner_text()
    undo(sibling, second).tap()
    sibling.locator(".decided-line").get_by_text("Undone").wait_for()
    undo(lead, first).wait_for()
    print("undo=" + second)


def live_review(page, mode, first, second):
    posts = []
    page.on("request", lambda r: posts.append(r.method) if r.method == "POST" and "/embed/form/" in r.url else None)
    page.set_default_timeout(10000)

    def chat(tab):
        tab.goto(base_url + "/bots/inbox", wait_until="domcontentloaded")
        app = tab.frame_locator("[data-chat] iframe.mcp-app-frame").first
        panel = app.frame_locator("iframe.embed-frame")
        expect(panel.locator("[data-action=approve]")).to_be_enabled()
        return app, panel

    if mode in ("movement", "edit"):
        # Let the roster deliver an edit before the card polls.
        page.add_init_script("""
            if (location.pathname === "/api/bots/mcp/resource") {
                const timer = window.setTimeout;
                window.setTimeout = (fn, ms, ...args) => timer(fn, ms === 3000 ? 60000 : ms, ...args);
            }
        """)
        page.goto(base_url + "/bots", wait_until="domcontentloaded")

        def row(item):
            return page.locator(f'li[data-need-id="{item}"]')

        def approval(item):
            return row(item).frame_locator("iframe.mcp-app-frame").frame_locator("iframe.embed-frame").locator("[data-action=approve]")

        approve = approval(first)
        expect(approve).to_be_enabled()
        if mode == "movement":
            expect(approval(second)).to_be_enabled()
            original = approval(second).element_handle()
            page.wait_for_timeout(600)
            box = approve.bounding_box()
            x, y = box["x"] + box["width"]/2, box["y"] + box["height"]/2
            page.touchscreen.tap(x, y)
            page.wait_for_function("id => ![...document.querySelectorAll('[data-need-id]')].some(el => el.dataset.needId === id)", arg=first)
            page.touchscreen.tap(x, y)
            moved = original.bounding_box()
            assert moved and moved["x"] < x < moved["x"] + moved["width"] and moved["y"] < y < moved["y"] + moved["height"]
            page.wait_for_timeout(600)
            assert original.is_enabled() and posts == ["POST"]
            print("A second tap at the same point left the moved panel intact")
        else:
            status = page.evaluate("""async id => (await fetch('/api/workflow-proposals/' + id + '/edit', {
                method: 'POST', headers: {'Content-Type':'application/json'},
                body: JSON.stringify({summary:'Review the beds', input:'Water at noon'})
            })).status""", first)
            assert status == 204, status
            revised = row(first).frame_locator("iframe.mcp-app-frame").frame_locator("iframe.embed-frame").locator('[data-revision="2"] [data-action=approve]')
            revised.wait_for()
            page.wait_for_timeout(500)
            revised.evaluate("button => button.click()")
            assert revised.is_disabled() and not posts
            expect(revised).to_be_enabled()
            assert revised.evaluate("() => performance.now()") >= 1500
            with page.expect_response(lambda r: "/embed/form/" in r.url):
                revised.tap()
            assert posts == ["POST"]
            print("The streamed edit waited 1.5 seconds and accepted one approval")
        return

    if mode == "removed":
        # Exercise the polling path independently of the stream's removal.
        page.add_init_script("""
            const listen = EventSource.prototype.addEventListener;
            EventSource.prototype.addEventListener = function(name, fn, opts) {
                if (name !== 'cards') listen.call(this, name, fn, opts);
            };
        """)
        app, panel = chat(page)
        _, copy = chat(page.context.new_page())
        delete = copy.locator("[data-action=delete]")
        delete.tap()
        delete.tap()
        app.locator(".decided-line").get_by_text("Deleted", exact=False).wait_for()
        expect(app.locator("iframe.embed-frame")).to_have_count(0)
        print("Deletion in another copy ended the review on refresh")
        return

    app, panel = chat(page)
    approve = panel.locator("[data-action=approve]")
    def advance():
        approve.evaluate("""() => {
            const now = Date.now;
            Date.now = () => now() + 16 * 60000;
            document.dispatchEvent(new Event("visibilitychange"));
        }""")

    if mode == "password":
        panel.locator("details.reply-instead summary").tap()
        password = panel.locator("#reply-password")
        reply = panel.locator('textarea[name="text"]')
        password.fill("garden-example")
        reply.fill("Water the garden tomorrow")
        original = reply.element_handle()
        advance()
        notice = panel.get_by_role("alert")
        expect(notice).to_be_visible()
        expect(notice).to_have_text(re.compile("expired.*password.*secret.*cleared.*copy.*reload", re.I))
        reply.blur()
        expect(password).to_have_value("")
        assert original.input_value() == "Water the garden tomorrow"
        expect(approve).to_be_disabled()
        expect(panel.locator("[data-action=reply]")).to_be_disabled()
        assert panel.locator("#reply-form").evaluate("""form =>
            !form.dispatchEvent(new Event('submit', {bubbles: true, cancelable: true}))""")
        assert not posts and reply.evaluate("() => !location.href.includes('garden-example')")
        print("The expired form kept the reply, cleared the password and blocked submission")
        return

    old = approve.get_attribute("value")
    box = panel.locator(f'input[value="{first}"]')
    box.uncheck()
    box.blur()
    if mode == "press":
        approve.evaluate("el => el.dispatchEvent(new PointerEvent('pointerdown', {bubbles:true}))")
    with page.expect_event("framenavigated", predicate=lambda f: "/embed/" in f.url and "renew=" in f.url):
        advance()
        if mode == "press":
            assert approve.is_disabled()
            approve.evaluate("el => el.dispatchEvent(new PointerEvent('pointerup', {bubbles:true}))")
    assert approve.get_attribute("value") != old
    expect(approve).to_be_enabled()
    assert not posts
    assert not box.is_checked()
    assert panel.locator(f'input[value="{second}"]').is_checked()
    with page.expect_response(lambda r: "/embed/form/bot-groups/" in r.url):
        approve.tap()
    assert posts == ["POST"]
    print("Fresh proof preserved the unchecked bot and submitted only its sibling")


base_url, username, password, selected, left = sys.argv[1:6]
with sync_playwright() as p:
    try:
        browser = launch(p)
    except Exception as exc:
        print(f"SKIP: chromium unavailable: {exc}")
        sys.exit(77)

    ctx = browser.new_context(viewport={"width": 412, "height": 915}, is_mobile=True, has_touch=True)
    ctx.add_cookies([session_cookie(base_url, username, password)])
    page = ctx.new_page()
    if len(sys.argv) > 6:
        if sys.argv[6] in ("movement", "edit", "renew", "press", "password", "removed"):
            live_review(page, sys.argv[6], selected, left)
        elif sys.argv[6] == "without-proof":
            without_proof(page, selected)
        else:
            group_decision(page, sys.argv[6], selected, left)
        browser.close()
        sys.exit(0)

    def open_chat(slug):
        page.goto(base_url + "/bots/" + slug, wait_until="domcontentloaded")
        review = page.frame_locator("[data-chat] iframe.mcp-app-frame").first
        return review, review.frame_locator("iframe.embed-frame")

    review, choices = open_chat("team")
    choices.locator(f'input[value="{left}"]').uncheck()
    assert choices.locator(f'input[value="{selected}"]').is_checked()
    choices.locator("[data-action=approve]").tap()
    review.locator(".decided-line").get_by_text("Approved").wait_for(timeout=10000)
    print("Only the checked bot changed")

    review, choices = open_chat("timing")
    choices.locator("[data-action=keep-model]").tap()
    review.locator(".decided-line").wait_for(timeout=10000)
    print("Kept the current model")

    review, choices = open_chat("editor")
    choices.locator("[data-action=approve]").tap()
    choices.locator("[data-action=undo]").tap()
    review.locator(".decided-line").get_by_text("Undone").wait_for(timeout=10000)
    print("Undid an applied workflow change")

    response = page.goto(base_url + "/bots/inbox", wait_until="domcontentloaded")
    assert response.headers["x-frame-options"] == "SAMEORIGIN"
    assert "frame-ancestors 'self'" in response.headers["content-security-policy"]
    assert "token=b1." not in response.text()
    frame = page.locator("[data-chat] iframe.mcp-app-frame").first
    app = frame.content_frame
    nested = app.locator("iframe.embed-frame")
    panel = nested.content_frame
    password_field = panel.locator("#approve-password")
    password_field.fill("not a real password")
    assert frame.get_attribute("sandbox") == "allow-scripts allow-forms"
    assert frame.evaluate("el => !el.contentDocument")
    source = nested.get_attribute("src")
    expiry = int(source.split("token=b1.")[1].split(".")[2])
    page.wait_for_timeout(1200)  # the next address will expire in a later second
    page.evaluate("""expiry => {
        window.originalTime = Date.now;
        Date.now = () => expiry * 1000;
        window.dispatchEvent(new Event("focus"));
    }""", expiry)
    page.wait_for_timeout(500)
    assert password_field.input_value() == "not a real password"
    assert nested.get_attribute("src") == source
    before_frame = nested.element_handle()
    password_field.blur()
    before_frame.evaluate("""(e, before) => new Promise((resolve, reject) => {
        if (!e.isConnected || e.src !== before) return resolve();
        const watch = new MutationObserver(() => { if (e.src !== before || !e.isConnected) {watch.disconnect(); resolve();} });
        watch.observe(e.ownerDocument, {subtree:true,childList:true,attributes:true});
        setTimeout(() => reject(Error("idle panel did not renew")), 10000);
    })""", source)
    page.evaluate("() => { Date.now = window.originalTime; }")
    password_field.wait_for()
    assert password_field.input_value() == ""
    renewed = nested.get_attribute("src")
    assert source != renewed
    print("Expired address replaced after typing ended")
    # Keep the signed-out document open when the stream sends it to login.
    # A 204 cancels just that navigation. Both panel requests still reach the server.
    login = re.compile(re.escape(base_url) + r"/login(?:\?.*)?$")

    def keep_chat(route):
        if route.request.is_navigation_request() and route.request.frame == page.main_frame:
            route.fulfill(status=204)
        else:
            route.continue_()

    page.route(login, keep_chat)
    password_field.fill(password)
    assert page.evaluate("""async () => (await fetch('/api/session', {method:'DELETE'})).status""") == 204
    # Exercise the redirect before the tap even if the stream has not reconnected yet.
    with page.expect_response(login) as redirect:
        page.evaluate("() => { location.assign('/login'); }")
    assert redirect.value.status == 204
    with page.expect_response(lambda r: "/embed/form/signoffs/" in r.url) as sent:
        panel.locator("[data-action=approve]").tap()
    assert sent.value.status == 401
    assert 'data-state="expired"' in ctx.request.get(renewed).text()
    print("Ended session refused on submit and reload")
    browser.close()
