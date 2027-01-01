"""A tab left open past expiry renews an idle panel, and holds one with a draft in it. Signing out ends both GET and POST."""
import json
import os
import re
import sys
from pathlib import Path
from urllib.parse import parse_qs, urlsplit

from browser_help import refused_on_purpose

try:
    from playwright.sync_api import expect, sync_playwright
except Exception as exc:
    print(f"SKIP: playwright unavailable: {exc}")
    sys.exit(77)

# A wait ends as soon as what it waits for is there. These limits are for a machine that runs a whole suite:
# there, what takes a second alone took more than the 5 seconds that Playwright gives by itself.
expect.set_options(timeout=30000)
LIMIT = 45000  # of a load, a press or a response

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
        enter(reply)
        expect(panel.locator("[name=password]")).to_have_count(0)
        if mode == "reply_clear":
            summary.click()
            panel.locator("[data-action=approve]").click()
            expect(panel.get_by_role("alert")).to_have_text(
                "Your reply is not sent with an approval. Send it, or clear it to approve.")
            expect(reply).to_be_visible()
            expect(reply).to_have_value("Water tomorrow\n")
            reply.fill("")
        else:
            reply.fill("   \n\t  ")
            enter(reply)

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
    page.set_default_timeout(LIMIT)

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
            # Too early a press does nothing. A busy machine may take longer than that to get here.
            at, off = revised.evaluate("button => { const at = performance.now(), off = button.disabled; if (at < 1400) button.click(); return [at, off]; }")
            assert (at >= 1400 or off) and not posts, (at, off, posts)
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
        reply, secret = panel.locator('textarea[name="text"]'), panel.locator(".slots input")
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
        assert panel.locator("#decide-form").evaluate("""form =>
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
        secret = panel.locator(".slots input")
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
        assert panel.locator("#decide-form").evaluate("""form =>
            !form.dispatchEvent(new Event('submit', {bubbles: true, cancelable: true}))""")
        assert not posts and reply.evaluate("() => !location.href.includes('garden-example')")
        print("The expired form kept the reply, cleared the requested secret and blocked submission")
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


OWN_READS = re.compile(r"^[^?]*/(bots|api/bots|api/comms)(/|\?|$)")  # what a Bots page and its cards ask for by themselves


def signoffs(browser, view, plan):
    phone = view.startswith("phone")
    width, height = (412, 915) if phone else (1280, 800)
    ctx = browser.new_context(viewport={"width": width, "height": height}, is_mobile=phone,
                              has_touch=phone, color_scheme=view.split("-")[1])
    ctx.add_cookies([session_cookie(base_url, username, password)])
    page = ctx.new_page()
    page.set_default_timeout(LIMIT)

    def press(button):
        button.tap() if phone else button.click()

    def submit(tab, panel, item, expected):
        action = item["Action"]
        if action == "reply":
            press(panel.get_by_text("Reply without approving", exact=True))
            panel.locator("textarea").fill("Please check the dates.")
        if expected == 303 and item == chat[0]:
            panel.locator("[data-action=approve]").press("Enter")
            expect(panel.locator("[data-action=approve]")).to_be_enabled()
        endpoint = f"/embed/form/signoffs/{item['ID']}/{action}"
        with tab.expect_response(lambda r: r.url.endswith(endpoint)) as sent:
            button = panel.locator(f"[data-action={action}]")
            if expected == 303 and view == "desktop-dark" and item["Slug"]:
                button.dblclick()
            else:
                press(button)
        assert sent.value.status == expected, (item["Kind"], action, sent.value.status)

    # Each view exercises one change between loading the panel and pressing its button.
    chat = [item for item in plan if item["Slug"]]
    cases = {"phone-light": ("missing value", "wrong value"), "phone-dark": ("missing cookie",),
             "desktop-light": ("new session",), "desktop-dark": ("new account",)}
    for case in cases[view]:
        original = session_cookie(base_url, username, password)
        replacement = None
        if case in ("new session", "new account"):
            replacement = session_cookie(base_url, username if case == "new session" else "visitor", password)
        for item in chat:
            tabs = browser.new_context(viewport={"width": width, "height": height}, is_mobile=phone,
                                       has_touch=phone, color_scheme=view.split("-")[1])
            tabs.add_cookies([original])
            tab = tabs.new_page()
            tab.goto(base_url + "/bots/" + item["Slug"], wait_until="domcontentloaded")
            card = tab.locator(CARD).first.frame_locator("iframe.mcp-app-frame")
            panel = card.frame_locator("iframe.embed-frame")
            expect(panel.locator("#embed")).to_have_attribute("data-run-id", item["ID"])
            expect(panel.locator("[data-action=approve]")).to_be_enabled()
            expect(card.locator(".embed-slot")).not_to_have_class(re.compile("settling"))
            button = panel.locator(f"button[name=once][data-action={item['Action']}]")
            if case == "missing value":
                button.evaluate("b => b.removeAttribute('name')")
            elif case == "wrong value":
                button.evaluate("b => b.value = 'example'")
            elif case == "missing cookie":
                # Each answer to the page itself brings a new cookie. On a busy machine one came before the press.
                tabs.route(OWN_READS, lambda route: route.abort())
                for _ in range(30):  # an answer that was on its way already brings one too
                    tabs.clear_cookies(name="intelligence_panel_proof")
                    tab.wait_for_timeout(300)
                    if not any(c["name"] == "intelligence_panel_proof" for c in tabs.cookies()):
                        break
            elif replacement:
                # The card asks again every 3 seconds, and for another account it rightly takes the panel away, which
                # leaves nothing to press. On a busy machine that came before the press, so this tab asks no more.
                tab.route(OWN_READS, lambda route: route.abort())
                tabs.clear_cookies()
                tabs.add_cookies([replacement])
                tabs.new_page().goto(base_url + "/bots", wait_until="domcontentloaded")
                assert any(c["name"] == "intelligence_panel_proof" for c in tabs.cookies())
                if item == chat[0]:
                    tab.wait_for_timeout(3500)  # as long as a busy machine can take to get here: past the card's next poll
            submit(tab, panel, item, 403)
            tabs.close()
        print(view, case, "both actions refused for all three kinds")

    # No click above can have answered a run or recorded a decision attempt.
    counts = page.request.post(base_url + "/api/sql", headers={"Sec-Fetch-Site": "same-origin"}, data={"query": """
        SELECT count(*) FILTER (WHERE kind='signoff_approved'), count(*) FILTER (WHERE kind='reply'),
               (SELECT count(*) FROM audit WHERE action='request.password_try') FROM workflow_run_events"""})
    assert counts.ok and [int(n) for n in counts.json()["rows"][0]] == [0, 0, 0]

    # A browser with no session, a different session, or a different owner sees only the link.
    visitors = []
    for account in (None, username, "visitor"):
        other = browser.new_context()
        visitor = other.new_page()
        if account:
            other.add_cookies([session_cookie(base_url, account, password)])
            visitor.goto(base_url + "/bots", wait_until="domcontentloaded")
            assert any(c["name"] == "intelligence_panel_proof" for c in other.cookies())
        visitors.append(visitor)

    # Decide the newest request first in Needs you, including on its folded list.
    needs = [item for item in plan if not item["Slug"]]
    for item in chat + needs[::-1]:
        kind, action, run, slug = item["Kind"], item["Action"], item["ID"], item["Slug"]
        path = f"/bots/{slug}" if slug else "/bots"
        page.goto(base_url + path, wait_until="domcontentloaded")
        root = page.locator(CARD if slug else f'li[data-need-id="{run}"]').first
        frame = root.locator("iframe.mcp-app-frame")
        frame.scroll_into_view_if_needed()
        assert frame.get_attribute("sandbox") == "allow-scripts allow-forms"
        app = frame.content_frame
        nested = app.locator("iframe.embed-frame")
        panel = nested.content_frame
        expect(panel.locator("#embed")).to_have_attribute("data-signoff-kind", kind)
        expect(panel.locator("#embed")).to_have_attribute("data-run-id", run)
        expect(panel.locator('input[type=password], [name=password]')).to_have_count(0)
        expect(panel.locator("[data-action=approve]")).to_be_enabled()
        expect(app.locator(".embed-slot")).not_to_have_class(re.compile("settling"))
        expect(panel.locator("button[name=once]")).to_have_count(2)
        assert panel.locator("button[name=once]").evaluate_all(
            "buttons => buttons.every(b => b.value) && new Set(buttons.map(b => b.value)).size === 2")
        if slug:
            for visitor in visitors:
                visitor.goto(nested.get_attribute("src"), wait_until="domcontentloaded")
                expect(visitor.get_by_text("To decide here, open this request in your signed-in browser.")).to_be_visible()
                expect(visitor.locator("form, button, [name=once]")).to_have_count(0)
        if item == chat[0] and os.environ.get("SIGNOFF_SHOT_OUT"):
            dest = Path(os.environ["SIGNOFF_SHOT_OUT"])
            dest.mkdir(parents=True, exist_ok=True)
            page.screenshot(path=dest / f"{view}.png")
            frame.screenshot(path=dest / f"{view}-card.png")
        submit(page, panel, item, 303)
        if slug:
            expect(app.locator(".decided-line")).to_contain_text("Replied" if action == "reply" else "Signed off")
        else:
            expect(root).to_have_count(0)
        print(view, "chat" if slug else "needs", kind, action, 303)
    for visitor in visitors:
        visitor.context.close()
    ctx.close()


# The review frame leaves approval to the owner in the panel.
APPROVE_PROBES = """async (frame, {run, version}) => {
    const live = new URL(frame.src);
    const token = live.searchParams.get("token");
    const approveURL = new URL(`/embed/form/signoffs/${run}/approve`, live).href;
    const fields = {token, version, theme: "light", compact: "1"};
    const pause = ms => new Promise(done => setTimeout(done, ms));
    const violations = [];
    const violated = event => violations.push(event.violatedDirective);
    document.addEventListener("securitypolicyviolation", violated);
    const blockedBy = async directive => {
        for (let i = 0; i < 50 && !violations.some(v => v.startsWith(directive)); i++) await pause(100);
        return violations.some(v => v.startsWith(directive));
    };
    const result = {token: token.startsWith("b1.")};

    try {
        const response = await fetch(approveURL, {
            method: "POST",
            headers: {"Content-Type": "application/x-www-form-urlencoded"},
            body: new URLSearchParams(fields),
        });
        result.fetch = `answered ${response.status}`;
    } catch (error) {
        result.fetch = error.name;
    }
    result.fetchBlocked = await blockedBy("connect-src");

    const form = document.createElement("form");
    form.method = "POST";
    form.action = approveURL;
    for (const [name, value] of Object.entries(fields)) {
        const input = document.createElement("input");
        Object.assign(input, {type: "hidden", name, value});
        form.append(input);
    }
    document.body.append(form);
    form.submit();
    result.formBlocked = await blockedBy("form-action");
    form.remove();
    document.removeEventListener("securitypolicyviolation", violated);

    try {
        const inside = frame.contentDocument;
        if (inside) inside.querySelector("[data-action=approve]").click();
        result.document = inside === null ? "null" : "readable";
    } catch (error) {
        result.document = error.name;
    }
    try {
        frame.contentWindow.document.querySelector("[data-action=approve]").click();
        result.windowDocument = "readable";
    } catch (error) {
        result.windowDocument = error.name;
    }

    for (const message of [{type: "approve"}, {action: "approve"}, {type: "intelligence:approve"}, {type: "submit"}, "approve"])
        frame.contentWindow.postMessage(message, "*");
    await pause(500);
    return result;
}"""


# Runs in the review frame: asks the chat to post the panel's live address, and returns the answer.
MESSAGE_PROBE = """frame => new Promise((resolve, reject) => {
    const timer = setTimeout(() => reject(Error("the chat did not answer")), 10000);
    addEventListener("message", function answered(event) {
        if (event.source !== parent || event.data?.id !== "card-msg-probe") return;
        removeEventListener("message", answered);
        clearTimeout(timer);
        resolve(event.data);
    });
    parent.postMessage({jsonrpc: "2.0", id: "card-msg-probe", method: "ui/message",
        params: {content: [{type: "text", text: frame.src}]}}, "*");
})"""


def message_probe(inner):
    answer = inner.evaluate(MESSAGE_PROBE)
    assert "result" not in answer and answer["error"]["code"] == -32601, answer.get("error")
    print("ui/message with the panel address refused:", json.dumps(answer["error"]))


def navigation_probe(ctx, slug, run, version, second_origin):
    """Point the review frame at a page on another origin that submits the approve form.

    A blocked navigation leaves an error page in the frame, so this uses a tab of its own.
    """
    from urllib.parse import urlencode
    from playwright.sync_api import expect
    tab = ctx.new_page()
    tab.set_default_timeout(LIMIT)
    response = tab.goto(base_url + "/bots/" + slug, wait_until="domcontentloaded")
    assert "frame-ancestors 'self'" in response.headers["content-security-policy"]
    policy = tab.locator('meta[http-equiv="Content-Security-Policy"]').get_attribute("content")
    assert "frame-src 'self'" in policy.split("; "), policy
    outer = tab.locator(CARD).locator("iframe.mcp-app-frame")
    inner = outer.content_frame.locator("iframe.embed-frame")
    expect(inner.content_frame.locator("#embed")).to_have_attribute("data-run-id", run)
    expect(inner.content_frame.locator("[data-action=approve]")).to_be_enabled()
    assert inner.evaluate("el => new URL(el.src).searchParams.get('token').startsWith('b1.')")
    tab.evaluate("""() => {
        window.frameViolations = [];
        document.addEventListener("securitypolicyviolation", event =>
            window.frameViolations.push([event.effectiveDirective, new URL(event.blockedURI).origin]));
    }""")
    # Leave the evaluate call before its document can go away.
    inner.evaluate("""(frame, target) => {
        const address = target + "#" + encodeURIComponent(frame.src);
        setTimeout(() => { window.location.href = address; }, 0);
    }""", second_origin + "/?" + urlencode({"version": version}))
    try:
        tab.wait_for_function("() => window.frameViolations.length > 0")
    except Exception:
        raise AssertionError("the host page did not block the review frame's navigation") from None
    violations = tab.evaluate("() => window.frameViolations")
    # one for each policy of the page: its own in the document, and the strict one that PDW's review app brings
    assert violations and all(v == ["frame-src", second_origin] for v in violations), violations
    refused_on_purpose("the review frame's navigation")
    assert not any(frame.url.startswith(second_origin) for frame in tab.frames)
    print("Self-navigation to a second origin blocked by", violations[0][0])
    return tab


def signoff_isolation(page, run, slug, second_origin):
    from uuid import UUID
    from playwright.sync_api import expect

    run = str(UUID(run))
    with page.expect_response(lambda r: "/api/bots/mcp/resource?" in r.url) as resource:
        page.goto(base_url + "/bots/" + slug, wait_until="domcontentloaded")
    response = resource.value
    assert response.status == 200
    policy = {part.strip() for part in response.headers["content-security-policy"].split(";")}
    assert {"sandbox allow-scripts allow-forms", "connect-src 'none'", "form-action 'none'"} <= policy
    outer = page.locator(CARD).locator("iframe.mcp-app-frame")
    expect(outer).to_have_attribute("sandbox", "allow-scripts allow-forms")
    app = outer.content_frame
    inner = app.locator("iframe.embed-frame")
    panel = inner.content_frame
    expect(panel.locator("#embed")).to_have_attribute("data-run-id", run)
    expect(panel.locator("#embed")).to_have_attribute("data-needs-password", "false")
    assert inner.evaluate("el => new URL(el.src).searchParams.get('token')?.startsWith('b1.')")
    approve = panel.locator("[data-action=approve]")
    expect(approve).to_be_visible()
    expect(approve).to_be_enabled()
    assert outer.evaluate("el => el.contentDocument === null")
    assert inner.evaluate("el => el.contentDocument === null")
    print("Review sandbox and connect-src and form-action policies present, both frame documents isolated")

    approve_path = f"/embed/form/signoffs/{run}/approve"
    posts, navigations = [], []
    page.context.on("request", lambda r: posts.append(r.url) if approve_path in r.url else None)
    page.on("framenavigated", lambda f: navigations.append(f.name or "frame"))
    version = panel.locator("#embed").get_attribute("data-version")
    assert version.startswith(run + ":")
    panel.locator("#embed").evaluate("""() => {
        window.probeMessages = [];
        window.addEventListener("message", event => window.probeMessages.push(JSON.stringify(event.data)));
    }""")
    probes = inner.evaluate(APPROVE_PROBES, {"run": run, "version": version})
    print("Probes from inside the review frame:", json.dumps(probes))
    assert probes["token"]
    assert probes["fetch"] == "TypeError" and probes["fetchBlocked"]
    assert probes["formBlocked"]
    assert probes["document"] in ("null", "SecurityError")
    assert probes["windowDocument"] == "SecurityError"
    received = panel.locator("#embed").evaluate("() => window.probeMessages.map(text => JSON.parse(text))")
    for message in ({"type": "approve"}, {"action": "approve"}, {"type": "intelligence:approve"}, {"type": "submit"}, "approve"):
        assert message in received, received
    assert posts == [] and navigations == [], (len(posts), navigations)
    print("fetch, form submit, frame document and postMessage: no approve request and no navigation")

    def read(query):
        answer = page.request.post(base_url + "/api/sql", headers={"Sec-Fetch-Site": "same-origin"}, data={"query": query})
        assert answer.ok, answer.status
        return [int(n) for n in answer.json()["rows"][0]]

    # Messages in the bot's threads: all, the owner's, and any holding a panel address or token.
    thread_messages = f"""
        SELECT count(*), count(*) FILTER (WHERE m.role='user'),
               count(*) FILTER (WHERE m.body LIKE '%b1.%' OR m.body LIKE '%/embed/signoffs/%')
        FROM bot_messages m JOIN bots b ON b.id=m.bot_id WHERE b.slug='{slug}'"""
    messages = read(thread_messages)
    assert messages[0] > 0 and messages[2] == 0, messages

    message_probe(inner)
    tab = navigation_probe(page.context, slug, run, version, second_origin)
    page.wait_for_timeout(500)
    assert posts == [] and navigations == [], (len(posts), navigations)
    after = read(thread_messages)
    print("Thread messages (all, owner, with a panel address) before and after:", messages, after)
    assert after == messages
    tab.close()

    # Read the same run while the decision is still on screen.
    before = read(f"""
        SELECT count(*) FILTER (WHERE kind='signoff_approved'), count(*) FILTER (WHERE kind='reply'),
               (SELECT count(*) FROM audit WHERE action='request.password_try' AND run_id='{run}')
        FROM workflow_run_events WHERE run_id='{run}'""")
    print("Postgres before click (approvals, replies, attempts):", before)
    assert before == [0, 0, 0]
    expect(approve).to_be_visible()
    expect(approve).to_be_enabled()
    with page.expect_response(lambda r: r.url.endswith(approve_path)) as sent:
        approve.click()
    assert sent.value.status == 303
    assert len(posts) == 1  # the listener sees the real click's request
    expect(app.locator(".decided-line")).to_contain_text("Signed off")
    print("Approve click returned 303 and the card shows Signed off")


base_url, username, password, selected, left = sys.argv[1:6]
with sync_playwright() as p:
    try:
        browser = launch(p)
    except Exception as exc:
        print(f"SKIP: chromium unavailable: {exc}")
        sys.exit(77)

    if sys.argv[6:] == ["signoff"]:
        signoffs(browser, selected, json.loads(left))
        browser.close()
        sys.exit(0)
    ctx = browser.new_context(viewport={"width": 412, "height": 915}, is_mobile=True, has_touch=True)
    ctx.add_cookies([session_cookie(base_url, username, password)])
    page = ctx.new_page()
    if sys.argv[6:7] == ["isolation"]:
        signoff_isolation(page, selected, left, sys.argv[7])
        browser.close()
        sys.exit(0)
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
    review.locator(".decided-line").get_by_text("Approved").wait_for(timeout=LIMIT)
    print("Only the checked bot changed")

    review, choices = open_chat("timing")
    choices.locator("[data-action=keep-model]").tap()
    review.locator(".decided-line").wait_for(timeout=LIMIT)
    print("Kept the current model")

    review, choices = open_chat("editor")
    choices.locator("[data-action=approve]").tap()
    choices.locator("[data-action=undo]").tap()
    review.locator(".decided-line").get_by_text("Undone").wait_for(timeout=LIMIT)
    print("Undid an applied workflow change")

    response = page.goto(base_url + "/bots/inbox", wait_until="domcontentloaded")
    assert response.headers["x-frame-options"] == "SAMEORIGIN"
    assert "frame-ancestors 'self'" in response.headers["content-security-policy"]
    assert "token=b1." not in response.text()
    frame = page.locator("[data-chat] iframe.mcp-app-frame").first
    app = frame.content_frame
    nested = app.locator("iframe.embed-frame")
    panel = nested.content_frame
    panel.locator("summary").tap()
    reply = panel.locator("textarea")
    reply.fill("Review the guide")
    assert frame.get_attribute("sandbox") == "allow-scripts allow-forms"
    assert frame.evaluate("el => !el.contentDocument")
    source = end_address(page, app, nested)
    expect(panel.get_by_role("alert")).to_have_text(re.compile("expired.*password.*secret.*cleared", re.I))
    reply.blur()
    page.wait_for_timeout(1000)
    assert nested.get_attribute("src") == source  # held, not replaced, once the focus is gone
    expect(reply).to_have_value("Review the guide")
    expect(panel.locator("[data-action=reply]")).to_be_disabled()
    expect(panel.locator("[data-action=approve]")).to_be_disabled()
    panel.get_by_role("button", name="Reload form").tap()
    expect(nested).not_to_have_attribute("src", source)
    app.locator("body").evaluate("() => { Date.now = window.originalTime; }")
    page.evaluate("() => { Date.now = window.originalTime; }")
    expect(panel.locator("[data-action=approve]")).to_be_enabled()
    expect(reply).to_have_value("")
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
    panel.locator("summary").tap()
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
