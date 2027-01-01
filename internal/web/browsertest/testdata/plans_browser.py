"""Real pages on a throwaway database. Broker writes are intercepted in the browser."""
import re
import sys
from urllib.parse import urlparse
from playwright.sync_api import sync_playwright, expect

base, name, value, mode = sys.argv[1:5]


CAVEATS = ["share of work per provider", "same size as a default plan", "real need can be higher"]


def check_outlook(browser, width, scheme):
    ctx = browser.new_context(viewport={"width": width, "height": 820}, color_scheme=scheme, has_touch=width < 600)
    ctx.add_cookies([{"name": name, "value": value, "url": base}])
    page = ctx.new_page()
    page.set_default_timeout(5000)
    page.goto(base + "/usage")
    summary = page.locator("#plan-summary")
    verdicts = summary.locator(".verdict")
    # Codex runs out first, but only Claude needs something done.
    expect(verdicts).to_have_count(2)
    expect(verdicts.nth(0)).to_have_text(re.compile(
        r"^Codex has enough for the week, so no extra plan is needed\. It runs out in \dh \d+m( to \dh \d+m)?, then refills in 20h \d+m\.$"))
    expect(verdicts.nth(1)).to_have_text(re.compile(
        r"^Claude needs 1 more plan to keep going all week\. It runs out in 1d \d+h( to \dd \d+h)?, then refills in 3d 2h\.$"))
    assert "point" not in " ".join(verdicts.all_text_contents())
    expect(summary.locator("p.warn")).to_have_count(1)
    expect(summary.locator("p.warn")).to_contain_text("Claude needs")
    note = summary.locator("p.meta", has_text="Antigravity reports separate weekly groups only.")
    expect(note).to_have_count(1)
    color = "el => getComputedStyle(el).color"
    red = verdicts.nth(1).evaluate(color)
    assert red not in [verdicts.nth(0).evaluate(color), note.evaluate(color)]
    for item in CAVEATS + ["points/day"]:
        expect(page.locator("#plan-summary > p.meta").last).to_contain_text(item)
    assert summary.evaluate("el => el.scrollWidth <= el.clientWidth")
    ctx.close()
    print(width, scheme, "outlook passed")


def check(browser, width, scheme):
    ctx = browser.new_context(viewport={"width": width, "height": 820}, color_scheme=scheme, has_touch=width < 600)
    ctx.add_cookies([{"name": name, "value": value, "url": base}])
    page = ctx.new_page()
    page.set_default_timeout(5000)
    errors = []
    page.on("pageerror", lambda exc: errors.append(str(exc)))
    for anchor in ["", "#hosts", "#leases", "#provider-claude", "#provider-antigravity"]:
        page.goto(base + "/credentials?days=30" + anchor)
        target = anchor or "#credentials"
        expect(page).to_have_url(base + "/usage?days=30" + target)
        expect(page.locator(target)).to_be_in_viewport()
    page.goto(base + "/credentials")
    expect(page).to_have_url(base + "/usage#credentials")
    page.goto(base + "/credentials#enroll-claude")
    expect(page.locator("#enroll-claude")).to_be_visible()
    page.reload()
    expect(page.locator("#enroll-claude")).to_be_visible()
    page.goto(base + "/usage?days=7")
    expect(page.locator(".segmented .on")).to_have_text("7d")
    expect(page.locator("#login-history")).to_contain_text("Test task")
    summary = page.locator("#plan-summary")
    expect(summary).to_contain_text("18.5%")
    expect(summary).to_contain_text("1 unknown")
    expect(summary.locator(".verdict")).to_contain_text("Not enough recent data")
    expect(summary.locator("p.warn")).to_have_count(0)
    for item in CAVEATS:
        expect(summary).to_contain_text(item)
    if width < 600:
        # Keep the amount and its unit on one line even for fractional values.
        assert summary.locator(".plan-numbers small").evaluate("el => el.getClientRects().length === 1")
    broken = page.locator(".login-alert.broken").first
    expect(broken).to_be_in_viewport()
    assert broken.bounding_box()["y"] < summary.bounding_box()["y"]
    summary.get_by_text("By provider", exact=True).click()
    expect(summary.locator("#fee-split")).to_contain_text("Claude")
    summary.get_by_text("Edit fees", exact=True).click()
    form = page.locator("#fee-form")
    amounts = form.locator("[name=monthly]")
    expect(amounts).to_have_count(2)
    amounts.first.fill("-3")
    assert not form.evaluate("f => f.checkValidity()")
    amounts.first.fill("12.29")
    amounts.last.fill("7")
    form.locator("[name=currency]").last.fill("EUR")
    form.locator("[name=renewal]").first.fill("2032-04-10")
    assert form.evaluate("f => f.scrollWidth <= f.clientWidth")
    save = form.get_by_role("button", name="Save", exact=True)
    page.route("**/api/usage/fees", lambda r: r.fulfill(status=500), times=1)
    save.click()
    expect(form).to_contain_text("Could not save")
    expect(amounts.first).to_have_value("12.29")
    with page.expect_event("load"):
        save.click()
    expect(summary).to_contain_text("EUR 7 + $12.29")
    page.reload()
    summary.get_by_text("Edit fees", exact=True).click()
    expect(amounts.first).to_have_value("12.29")
    expect(form.locator("[name=renewal]").first).to_have_value("2032-04-10")
    amounts.first.fill("")
    amounts.last.fill("")
    form.locator("[name=renewal]").first.fill("")
    with page.expect_event("load"):
        save.click()
    expect(summary).to_contain_text("2 missing fees")
    expect(form.locator("[name=renewal]").first).to_have_value("")
    summary.get_by_text("API prices", exact=True).click()
    expect(summary.locator("#hour-value")).to_contain_text("unknown")
    card = page.locator('.plan-card[data-account="user@example.com"]')
    local = page.locator('.plan-card[data-account="host-only@example.com"]')
    for item in ["login broken", "No matching saved login", "How to fix the login on host-1"]:
        expect(local).to_contain_text(item)
    expect(local.locator(".repairs details")).to_have_count(1)
    expect(card.locator(".repairs details")).to_have_count(1)
    expect(local.locator(".repairs")).not_to_contain_text("user@example.com")
    for item in ["login broken", "81.5% left", "Provider unavailable", "How to fix"]:
        expect(card).to_contain_text(item)
    editor = card.locator(".plan-limit")
    expect(editor).to_contain_text("Default limit · 95%")
    editor.locator("summary").click()
    limit = editor.get_by_role("spinbutton")
    for bad in ["-1", "101", "1.5", ""]:
        limit.fill(bad)
        assert not limit.evaluate("el => el.checkValidity()")
    limit.fill("18")
    assert editor.evaluate("el => el.scrollWidth <= el.clientWidth")
    assert limit.evaluate("el => el.offsetWidth < 110")
    page.route("**/api/usage/limit", lambda r: r.fulfill(status=500), times=1)
    editor.get_by_text("Save limit").click()
    expect(editor).to_contain_text("Could not save")
    expect(limit).to_have_value("18")
    with page.expect_event("load"):
        editor.get_by_text("Save limit").click()
    page.reload()
    expect(editor).to_contain_text("Custom limit · 18%")
    expect(card).to_contain_text("Plan limit reached")
    expect(local).to_contain_text("Default limit · 95%")
    editor.locator("summary").click()
    limit.fill("25")
    with page.expect_event("load"):
        editor.get_by_text("Save limit").click()
    expect(editor).to_contain_text("Custom limit · 25%")
    expect(card).not_to_contain_text("Plan limit reached")
    editor.locator("summary").click()
    with page.expect_event("load"):
        editor.get_by_text("Use default").click()
    expect(editor).to_contain_text("Default limit · 95%")
    page.locator('[data-act=reenroll]').click()
    box = page.locator("#enroll-claude")
    expect(box.locator("[name=login]")).to_have_value("user@example.com")
    expect(box.locator("[name=file-login]")).to_have_value("user@example.com")
    expect(box.locator("[data-step=finish]")).to_be_hidden()
    box.locator("summary").click()
    box.locator("[name=file]").fill("private input")
    requests = []

    def refuse(route):
        requests.append(urlparse(route.request.url).path)
        route.fulfill(status=400, json={"error": "private input"})

    page.route("**/api/broker/**", refuse)
    box.locator("[data-act=file]").click()
    expect(box.locator("[name=file]")).to_have_value("")
    expect(page.locator("#progress")).to_contain_text("failed")
    assert page.evaluate("""document.querySelector('#progress').getBoundingClientRect().top >=
                          document.querySelector('.topbar').getBoundingClientRect().bottom""")
    assert "private input" not in page.content() + page.url
    assert requests == ["/api/broker/enroll/file"]
    assert page.evaluate("document.documentElement.scrollWidth <= innerWidth")
    wide = page.locator("main .table-wrap, main .card, main .row").evaluate_all(
        "els => els.filter(e => e.scrollWidth > e.clientWidth + 1).map(e => e.id || e.className)")
    assert not wide, wide
    if width < 600:
        # SVG text scales with the chart. Check actual painted size and bounds.
        assert card.locator(".axis").evaluate_all("""axes => axes.length && axes.every(axis => {
            const text = axis.getBoundingClientRect(), card = axis.closest('.card').getBoundingClientRect();
            return text.height >= 10 && text.left >= card.left && text.right <= card.right;
        })""")
        small = page.locator('main button:visible, main .segmented a, main summary:visible, .hosts-providers label').evaluate_all(
            "els => els.filter(e => e.getBoundingClientRect().height < 44).map(e => e.textContent)")
        assert not small, small
    page.once("dialog", lambda dialog: dialog.dismiss())
    page.locator("[data-act=remove]").click()
    assert len(requests) == 1
    if width == 1440 and scheme == "light":
        # No network sign-in. Supply only a synthetic ticket, intercept the tab
        # and exercise edits, refused submissions and the success reload.
        page.evaluate("window.open = () => null")
        page.route("**/api/broker/enroll/start", lambda r: r.fulfill(
            json={"authorizeUrl": "https://example.com/", "ticket": "test-ticket"}))
        box.locator("[data-act=start]").click()
        code = box.locator("[name=code]")
        code.fill("private input")
        box.locator("[name=login]").fill("other@example.com")
        expect(code).to_be_hidden()
        expect(code).to_have_value("")
        box.locator("[data-act=start]").click()
        code.fill("private input")
        box.locator("[data-act=finish]").click()
        expect(page.locator("#progress")).to_contain_text("failed")
        expect(code).to_have_value("")
        assert requests[-1] == "/api/broker/enroll/finish"
        assert "private input" not in page.content() + page.url + page.evaluate(
            "JSON.stringify([localStorage, sessionStorage, history.state])")
        reason = "the sign-in took longer than 15 minutes: start again"
        page.route("**/api/broker/enroll/finish", lambda r: r.fulfill(
            status=400, headers={"X-Enrollment-Error": "1"}, json={"message": reason}))
        code.fill("private input")
        box.locator("[data-act=finish]").click()
        expect(page.locator("#progress")).to_contain_text(reason)
        expect(code).to_have_value("")
        assert "private input" not in page.content() + page.url
        page.route("**/api/broker/enroll/finish", lambda r: r.fulfill(status=201, json={}))
        code.fill("new input")
        with page.expect_event("load"):
            box.locator("[data-act=finish]").click()
        expect(page).to_have_url(base + "/usage?days=7")
        expect(box).to_be_hidden()
        expect(code).to_have_value("")
        for _ in range(2):
            page.locator(".login-alert.broken").first.get_by_role("button", name="Dismiss").click()
        page.reload()
        expect(card).to_contain_text("How to fix")
        expect(local).to_contain_text("How to fix")
        expect(page.locator(".login-alert.broken")).to_have_count(0)
    if width == 390 and scheme == "dark":
        with page.expect_event("load"):
            page.locator(".login-alert.broken").filter(has_not_text="user@example.com").get_by_role("button", name="Mark fixed").click()
        expect(local).not_to_contain_text("login broken")
        expect(local.locator(".repairs details")).to_have_count(0)
        expect(card).to_contain_text("How to fix")
        with page.expect_event("load"):
            page.get_by_role("button", name="Mark fixed").click()
        expect(card).not_to_contain_text("login broken")
        expect(page.locator(".login-alert.broken")).to_have_count(0)
    assert not errors, errors
    ctx.close()
    print(width, scheme, "passed")


with sync_playwright() as p:
    browser = p.chromium.launch()
    for size in [1440, 390]:
        for theme in ["light", "dark"]:
            (check_outlook if mode == "outlook" else check)(browser, size, theme)
    browser.close()
