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
        if sys.argv[6] == "without-proof":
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
