"""A tab left open past expiry renews an idle panel, and holds one with a draft in it. Signing out ends both GET and POST."""
import json
import os
import re
import sys
from pathlib import Path
from urllib.parse import parse_qs, urlsplit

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


def end_address(page, app, nested):
    """The panel's address ends, by the clock of the page and of the card."""
    source = nested.get_attribute("src")
    expiry = int(source.split("token=b1.")[1].split(".")[2])
    page.wait_for_timeout(1200)  # the next address will expire in a later second
    app.locator("body").evaluate("(_, expiry) => { window.originalTime = Date.now; Date.now = () => expiry * 1000; }", expiry)
    page.evaluate("""expiry => {
        window.originalTime = Date.now;
        Date.now = () => expiry * 1000;
        window.dispatchEvent(new Event("focus"));
    }""", expiry)
    return source


def explicit_decision(page, panel, mode, first, second, posts):
    def enter(field):
        field.press("Enter")
        # An implicit submission can start before the request reaches Playwright.
        assert field.evaluate("""el => {
            const first = el.form.querySelector('button[type=submit]');
            return first.disabled && first.hidden;
        }""")
        assert not posts, "Enter submitted a decision"

    action, fields = "approve", {}
    if mode.startswith("token_"):
        panel.locator("details.compact-more summary").click()
        workflow = panel.locator("[name=workflows]").first
        fields = {"scope": "workflow", "scopeValue": workflow.input_value(),
                  "launchRepos": "/w/garden", "note": "Seeds only"}
        panel.locator("[name=scope]").select_option("workflow")
        for name in ("scopeValue", "launchRepos", "note"):
            field = panel.locator(f"[name={name}]")
            field.fill(fields[name])
            enter(field)
        enter(panel.locator("[name=actions]").first)
        enter(workflow)
        # A list box takes the same implicit submit path as a closed macOS Chromium menu.
        for name in ("scope", "ttl"):
            select = panel.locator(f"select[name={name}]")
            select.evaluate("el => el.size = 2")
            select.press("Enter")
            page.wait_for_timeout(150)  # Allow a native form navigation to reach Playwright.
            if posts:
                routes = [urlsplit(r.url).path.rsplit("/", 1)[-1] for r in page.requests()
                          if r.method == "POST" and "/embed/form/" in r.url]
                raise AssertionError(f"Enter on {name} posted {routes}")
            select.evaluate("el => el.removeAttribute('size')")
        action = mode.split("_")[1]
    elif mode.startswith("group_"):
        panel.locator(f'input[value="{first}"]').uncheck()
        enter(panel.locator(f'input[value="{second}"]'))
        fields = {"selected": second}
        action = mode.split("_")[1]
    else:
        summary = panel.locator("details.reply-instead summary")
        summary.click()
        reply = panel.locator("#reply-form textarea")
        reply.fill("Water tomorrow")
        panel.locator("#reply-password").fill(password)
        panel.locator("#approve-password").fill(password)
        if mode == "reply_clear":
            summary.click()
            panel.locator("[data-action=approve]").click()
            expect(panel.get_by_role("alert")).to_have_text(
                "Your reply is not sent with an approval. Send it, or clear it to approve.")
            expect(reply).to_be_visible()
            expect(reply).to_have_value("Water tomorrow")
            reply.fill("")
        else:
            reply.fill("   \n\t  ")
            enter(panel.locator("#reply-password"))
            enter(panel.locator("#approve-password"))

    assert not posts
    with page.expect_response(lambda r: r.request.method == "POST" and "/embed/form/" in r.url) as sent:
        panel.locator(f"[data-action={action}]").click()
    assert posts == ["POST"]
    assert urlsplit(sent.value.url).path.endswith("/" + action)
    body = parse_qs(sent.value.request.post_data, keep_blank_values=True)
    for key, value in fields.items():
        assert body.get(key) == [value], key
    if mode.startswith("reply_"):
        assert "text" not in body
    print(f"{mode}: only the explicit {action} posted, with the expected fields")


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

    if mode in ("movement", "edit", "lead"):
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

        if mode == "lead":
            panel = row(second).frame_locator("iframe.mcp-app-frame").frame_locator("iframe.embed-frame")
            approve = panel.locator("[data-action=approve]")
            expect(approve).to_be_enabled()
            excluded = panel.locator(f'input[value="{first}"]')
            excluded.uncheck()
            excluded.blur()
            original = excluded.element_handle()
            later = json.loads(sys.argv[7])
            req = urllib.request.Request(base_url + "/api/workflow-proposals", data=json.dumps(later["body"]).encode(), method="POST", headers=later["headers"])
            with urllib.request.urlopen(req) as resp:
                third = json.load(resp)["id"]
            row(third).wait_for()
            panel = row(third).frame_locator("iframe.mcp-app-frame").frame_locator("iframe.embed-frame")
            notice = panel.get_by_role("alert")
            expect(notice).to_have_text(re.compile("bots in this group changed.*choices start again", re.I))
            page.wait_for_timeout(2000)  # nothing loads by itself
            assert original.is_visible() and not original.is_checked()
            assert panel.locator(f'input[value="{third}"]').count() == 0
            approve = panel.locator("[data-action=approve]")
            approve.evaluate("button => { button.disabled = false; button.click(); }")
            assert not posts
            panel.get_by_role("button", name="Review updated request").tap()
            joined = panel.locator(f'input[value="{third}"]')
            joined.wait_for()
            page.wait_for_timeout(500)
            approve.evaluate("button => button.click()")
            assert approve.is_disabled() and not posts
            expect(approve).to_be_enabled()
            assert approve.evaluate("() => performance.now()") >= 1500
            for item in (first, second, third):
                assert panel.locator(f'input[value="{item}"]').is_checked()
            panel.locator(f'input[value="{first}"]').uncheck()
            with page.expect_response(lambda r: "/embed/form/bot-groups/" in r.url):
                approve.tap()
            assert posts == ["POST"]
            print("A new first request held the exclusion until the reader asked for the new group")
            return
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
    if mode.startswith(("token_", "group_", "reply_")):
        return explicit_decision(page, panel, mode, first, second, posts)
    approve = panel.locator("[data-action=approve]")
    nested = app.locator("iframe.embed-frame")
    if mode == "reply":
        panel.locator("details.reply-instead summary").tap()
        reply, secret = panel.locator('textarea[name="text"]'), panel.locator("#reply-password")
        secret.fill("garden-example")
        reply.fill("Water the garden tomorrow")
        reply.blur()
        source = end_address(page, app, nested)
        expect(panel.get_by_role("alert")).to_have_text(re.compile("expired.*password.*secret.*cleared.*copy.*reload", re.I))
        page.wait_for_timeout(1000)
        assert nested.get_attribute("src") == source and reply.input_value() == "Water the garden tomorrow"
        expect(secret).to_have_value("")
        expect(secret).to_be_disabled()
        expect(panel.locator("[data-action=reply]")).to_be_disabled()
        assert panel.locator("#reply-form").evaluate("""form =>
            !form.dispatchEvent(new Event('submit', {bubbles: true, cancelable: true}))""")
        panel.get_by_role("button", name="Reload form").tap()
        expect(nested).not_to_have_attribute("src", source)
        expect(approve).to_be_enabled()
        assert reply.input_value() == "" and not posts
        print("A new address left the reply to copy, and loaded when asked")
        return

    if mode == "refused":
        panel.locator("details.reply-instead summary").tap()
        reply = panel.locator('textarea[name="text"]')
        reply.fill("Water the garden tomorrow")
        panel.locator("#reply-password").fill(password)
        send = panel.locator("[data-action=reply]")
        send.evaluate("button => { button.value = 'used'; }")
        source = nested.get_attribute("src")
        with page.expect_response(lambda r: "/embed/form/signoffs/" in r.url) as sent:
            send.tap()
        assert sent.value.status == 403
        notice = panel.get_by_role("alert")
        expect(notice).to_have_text("Nothing was recorded. What you typed or chose was not kept.")
        again = panel.get_by_role("button", name="Review again")
        expect(again).to_be_visible()
        page.wait_for_timeout(1500)
        assert nested.get_attribute("src") == source and notice.is_visible()
        assert panel.locator("form, button[type=submit]").count() == 0
        if out := os.getenv("PANEL_BROWSER_OUT"):
            page.screenshot(path=f"{out}/refused.png")
        again.tap()
        expect(approve).to_be_enabled()
        assert panel.locator('textarea[name="text"]').input_value() == "" and posts == ["POST"]
        print("A refused reply said that nothing was kept, and the panel loaded when asked")
        return

    if mode == "choice":
        box = panel.locator(f'input[value="{first}"]')
        box.uncheck()
        box.blur()
        old = approve.get_attribute("value")
        with page.expect_event("framenavigated", predicate=lambda f: "/embed/" in f.url and "renew=" in f.url) as moved:
            source = end_address(page, app, nested)
        token = re.compile(r"token=[^&#]*")
        assert token.search(moved.value.url)[0] != token.search(source)[0]
        expect(approve).to_be_enabled()
        assert approve.get_attribute("value") != old
        assert not box.is_checked() and panel.locator(f'input[value="{second}"]').is_checked()
        assert not posts
        with page.expect_response(lambda r: "/embed/form/bot-groups/" in r.url):
            approve.tap()
        assert posts == ["POST"]
        print("A new address for the same version kept the unchecked bot out")
        return

    def advance():
        approve.evaluate("""() => {
            const now = Date.now;
            Date.now = () => now() + 16 * 60000;
            document.dispatchEvent(new Event("visibilitychange"));
        }""")

    if mode == "password":
        panel.locator("details.reply-instead summary").tap()
        secret = panel.locator("#reply-password")
        reply = panel.locator('textarea[name="text"]')
        secret.fill("garden-example")
        reply.fill("Water the garden tomorrow")
        original = reply.element_handle()
        advance()
        notice = panel.get_by_role("alert")
        expect(notice).to_be_visible()
        expect(notice).to_have_text(re.compile("expired.*password.*secret.*cleared.*copy.*reload", re.I))
        reply.blur()
        expect(secret).to_have_value("")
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
        if sys.argv[6].startswith(("token_", "group_", "reply_")) or sys.argv[6] in ("movement", "edit", "renew", "press", "password", "removed", "lead", "reply", "choice", "refused"):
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
    source = end_address(page, app, nested)
    expect(panel.get_by_role("alert")).to_have_text(re.compile("expired.*password.*secret.*cleared", re.I))
    password_field.blur()
    page.wait_for_timeout(1000)
    assert nested.get_attribute("src") == source  # held, not replaced, once the focus is gone
    expect(password_field).to_have_value("")
    expect(password_field).to_be_disabled()
    expect(panel.locator("[data-action=approve]")).to_be_disabled()
    panel.get_by_role("button", name="Reload form").tap()
    expect(nested).not_to_have_attribute("src", source)
    app.locator("body").evaluate("() => { Date.now = window.originalTime; }")
    page.evaluate("() => { Date.now = window.originalTime; }")
    expect(password_field).to_be_enabled()
    assert password_field.input_value() == ""
    renewed = nested.get_attribute("src")
    print("The panel of an expired address was held, and replaced when asked")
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
