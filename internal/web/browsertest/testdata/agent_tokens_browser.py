"""Headless browser check of the Agent tokens page (TestAgentTokensPageBrowser).

Arguments: base URL, cookie name, cookie value, mode ("shots" or "check"), output directory ("" for
none). The rows are agent_tokens_demo.sql's. "shots" saves each view at 390 and 1440 pixels, light
and dark, and changes nothing. "check" opens links to tokens in every state, approves as asked and
with changes, turns down and revokes. Exit 77 skips. All data is made up.
"""
import glob
import json
import os
import sys
from pathlib import Path
from urllib.parse import urlparse

try:
    from playwright.sync_api import sync_playwright
except Exception as exc:
    print(f"SKIP: playwright unavailable: {exc}")
    sys.exit(77)

sys.dont_write_bytecode = True
sys.path.append(str(Path(__file__).resolve().parents[2] / "testdata"))
from browser_help import page_navigation  # noqa: E402

base, cookie_name, cookie_val, mode, out_dir = sys.argv[1:6]
PAGE = base + "/agent-tokens"


def tok(n):
    return f"a0000000-0000-4000-8000-{n:012d}"


def wf(n):
    return f"b0000000-0000-4000-8000-{n:012d}"


def expect(ok, msg):
    if not ok:
        print("FAIL:", msg)
        sys.exit(1)


def cached_chromium():
    root = os.environ.get("PLAYWRIGHT_BROWSERS_PATH") or Path.home() / ".cache" / "ms-playwright"
    found = sorted(glob.glob(str(Path(root) / "chromium_headless_shell-*" / "chrome-*" / "*headless*shell")))
    return found[-1] if found else None


with sync_playwright() as p:
    try:
        browser = p.chromium.launch(headless=True)
    except Exception:
        exe = cached_chromium()
        if not exe:
            print("SKIP: chromium unavailable")
            sys.exit(77)
        try:
            browser = p.chromium.launch(headless=True, executable_path=exe)
        except Exception as exc:
            print(f"SKIP: chromium does not start: {exc}")
            sys.exit(77)

    errors = []

    def open_page(width, height, scheme="light", scale=1):
        ctx = browser.new_context(viewport={"width": width, "height": height}, device_scale_factor=scale, color_scheme=scheme)
        ctx.add_cookies([{"name": cookie_name, "value": cookie_val, "domain": urlparse(base).hostname, "path": "/"}])
        page = ctx.new_page()
        page.set_default_timeout(45000)  # a loaded machine; a wait ends as soon as it can
        page.on("pageerror", lambda e: errors.append(str(e)))
        return page

    def no_sideways_scroll(page, what):
        wide = page.evaluate("document.documentElement.scrollWidth - innerWidth")
        expect(wide <= 0, f"{what}: the page is {wide}px wider than the screen")

    if mode == "shots":
        os.makedirs(out_dir, exist_ok=True)
        for width, height in ((390, 844), (1440, 900)):
            for scheme in ("light", "dark"):
                page = open_page(width, height, scheme, 2 if width == 390 else 1)
                shot = lambda name, target: target.screenshot(path=os.path.join(out_dir, f"{name}-{width}-{scheme}.png"))
                page.goto(PAGE)
                no_sideways_scroll(page, f"{width} {scheme}")
                page.add_style_tag(content=".topbar { position: static !important; }")
                shot("one-action", page.locator(f"#token-{tok(1)}"))
                shot("heaviest", page.locator(f"#token-{tok(2)}"))
                shot("unnamed", page.locator(f"#token-{tok(5)}"))
                shot("live-15", page.locator("#live"))
                shot("history", page.locator("#uses"))
                shot("ended", page.locator("#past"))
                page.goto("about:blank")
                page.goto(f"{PAGE}#token-{tok(36)}")
                page.wait_for_selector(f"#token-{tok(36)}.linked")
                shot("ended-link", page)
                page.goto("about:blank")
                page.goto(PAGE)
                page.add_style_tag(content=".topbar { position: static !important; }")
                page.locator(f"#token-{tok(2)} [data-edit] > summary").click()
                page.locator(f'#token-{tok(2)} input[value="launch"]').uncheck()
                page.locator(f"#ttl-{tok(2)}").select_option("8h")
                shot("editing", page.locator(f"#token-{tok(2)}"))
                no_sideways_scroll(page, f"editing at {width}")
                page.context.close()
        expect(not errors, f"page errors: {errors}")
        browser.close()
        print("shots saved")
        sys.exit(0)

    # A link lands on its token in every state, marked, opened and in view.
    page = open_page(390, 844)
    for n, words in {
        1: "wants to answer and instruct runs",
        5: "An agent on host-1 wants to answer and instruct runs",
        11: "not picked up yet",
        12: "Start runs",
        31: "Revoked by you",
        32: "Expired",
        33: "You said not now",
        34: "No one decided in time",
        35: "Revoked by the agent itself",
        36: "Given up by the bot itself",
        37: "Withdrawn by the bot itself",
        38: "replaced by the bot's agent session",
    }.items():
        page.goto("about:blank")
        page.goto(f"{PAGE}#token-{tok(n).upper() if n == 32 else tok(n)}")
        page.wait_for_selector(f"#token-{tok(n)}.linked")
        el = page.locator(f"#token-{tok(n)}")
        expect(el.count() == 1, f"token {n} is on the page {el.count()} times")
        expect(words in el.inner_text(), f"token {n} lacks {words!r}: {el.inner_text()}")
        box = el.bounding_box()
        expect(0 <= box["y"] < 700, f"token {n} is not in view: {box}")
        expect(page.evaluate("document.activeElement.id") == f"token-{tok(n)}", f"token {n} has no focus")
        expect("turn:" not in el.inner_text(), f"token {n} shows a raw turn: {el.inner_text()}")
        if n > 5:
            expect("What happened" in el.inner_text(), f"token {n} is not opened")
        no_sideways_scroll(page, f"token {n}")
    page.goto("about:blank")
    page.goto(f"{PAGE}#token-00000000-0000-4000-8000-000000000001")
    page.wait_for_selector("text=No token with this id")
    # A link followed on the page itself.
    page.goto(PAGE)
    with page_navigation(page, f"{PAGE}?token={tok(31)}#token-{tok(31)}"):
        page.evaluate(f"location.hash = '#token-{tok(31)}'")
    page.wait_for_selector(f"#token-{tok(31)}.linked")

    # On a phone, every control is big enough to touch, and an ordinary request fits one screen.
    page.goto("about:blank")
    page.goto(PAGE)
    card = page.locator(f"#token-{tok(1)}")
    expect(card.bounding_box()["height"] < 844, f"an ordinary request is {card.bounding_box()['height']}px tall")
    small = """() => [...document.querySelectorAll('main button, main .btn, main summary, main select, main .edit input[type=text], main label.pick, main label.check, main .uses .did, main .uses .by, main .wfs li')]
        .filter(e => e.offsetParent && e.getBoundingClientRect().height < 43.5).map(e => e.outerHTML.slice(0, 90))"""
    expect(not page.evaluate(small), f"too small to touch: {page.evaluate(small)}")
    page.evaluate("document.querySelectorAll('main details').forEach(d => d.open = true)")
    expect(not page.evaluate(small), f"too small to touch with everything open: {page.evaluate(small)}")
    no_sideways_scroll(page, "everything open")
    page.context.close()

    # Rows with no name say the start of their reason, on one line, at a phone's and a computer's width.
    for width in (390, 1440):
        page = open_page(width, 900)
        page.goto(PAGE)
        for n in (15, 20, 21, 22, 24):
            row = page.locator(f"#token-{tok(n)}")
            quote = row.locator(".quote")
            who, said = row.locator("h3").bounding_box(), quote.bounding_box()
            expect(row.locator("h3").inner_text() == "An agent on host-1", f"token {n} at {width} is headed {row.locator('h3').inner_text()!r}")
            expect(quote.inner_text().startswith("“") and quote.inner_text().rstrip().endswith("”"), f"token {n}'s reason is not quoted")
            expect(14 < said["height"] < 26 and 0 <= said["y"] - who["y"] - who["height"] < 8, f"token {n} at {width}: the reason is not one line under the heading: {who} {said}")
            expect(quote.locator("bdi").evaluate("e => e.scrollWidth > e.clientWidth && getComputedStyle(e).textOverflow === 'ellipsis'"), f"token {n} at {width}: the reason is not cut with …")
        expect(page.locator(f"#token-{tok(12)} .quote").count() == 0, "a named agent's row quotes its reason")
        no_sideways_scroll(page, f"unnamed rows at {width}")
        # In what they did, the two halves of a row go to what it touched and to the token that did it.
        row = page.locator("#uses li", has=page.locator(f'a[href="#token-{tok(15)}"]')).first
        row.scroll_into_view_if_needed()
        by = row.locator(".by")
        if width == 390:
            hit = """(e, x) => { const b = e.getBoundingClientRect(); return document.elementFromPoint(b.left + b.width * x, b.top + b.height / 2)?.closest('a')?.getAttribute('href') }"""
            expect(by.evaluate(hit, 0.95) == f"#token-{tok(15)}", "the lower half of a row does not go to its token")
            expect((row.locator(".did").evaluate(hit, 0.95) or "").startswith("/workflow-runs/"), "the upper half of a row does not go to the run")
        by.get_by_role("link", name="Not recorded").click()
        page.wait_for_selector(f"#live #token-{tok(15)}.linked")
        expect("thirty shelves" in page.locator(f"#token-{tok(15)} .body").inner_text(), "the token a use links to is not opened")
        page.context.close()

    page = open_page(1280, 900)
    expect(page.goto(PAGE).ok, "the page does not load")

    def decide(n, button):
        with page.expect_event("load"), page.expect_request(lambda r: r.method == "POST" and tok(n) in r.url) as info:
            page.locator(f"#token-{tok(n)}").get_by_role("button", name=button).click()
        page.wait_for_function("document.getElementById('progress').textContent !== ''")
        return json.loads(info.value.post_data)

    # Approved untouched: exactly what was asked.
    body = decide(1, "Approve")
    expect(body == {"scope": "workflow", "scopeValue": wf(1), "actions": ["input"], "launchRepos": []}, f"approve untouched sent {body}")
    expect("Approved." in page.locator("#progress").inner_text(), "the page does not say it approved")
    # A workflow deleted since is left out, and nothing else changes.
    body = decide(4, "Approve")
    body["actions"].sort()
    expect(body == {"scope": "workflows", "scopeValue": "", "workflows": [wf(1)], "actions": ["approve", "launch"], "launchRepos": ["/srv/garden"]}, f"approve with a deleted workflow sent {body}")

    # Changed: every change is listed with the editor folded, and only that is sent.
    card = page.locator(f"#token-{tok(2)}")
    changes = card.locator("[data-changes]")
    expect(not changes.is_visible(), "an untouched request lists changes")
    card.locator("[data-edit] > summary").click()
    card.locator('input[value="proposal-approve"]').uncheck()
    expect(not card.locator('input[value="proposal-approve-privileged"]').is_checked(), "approving changes outlives approving runs")
    # Added and taken away again: no trace.
    card.get_by_text("Add something it did not ask for").click()
    card.locator('input[value="proposal-reject"]').check()
    expect("Also: Reject proposals" in changes.inner_text(), f"an added permission is not listed: {changes.inner_text()}")
    card.locator('input[value="proposal-reject"]').uncheck()
    expect(card.locator('select[name="ttl"] option[value="1h"]').is_enabled(), "a shorter time is not offered")
    for n in range(2, 7):
        card.locator(f'input[value="{wf(n)}"]').uncheck()
    expect(card.locator("[data-open-launch].gone-line").count() == 1, "the any-repository warning stays when none is left")
    card.locator('input[value="launch"]').uncheck()
    card.locator('select[name="ttl"]').select_option("1h")
    card.locator("[data-edit] > summary").click()
    text = changes.inner_text()
    for want in ("Without: Start runs", "Without: Approve proposed runs", "Without: Approve changes to workflows", "Greenhouse watering", "For 1 hour (it asked for: 30 days)"):
        expect(want in text, f"the folded changes lack {want!r}: {text}")
    expect("Also:" not in text, f"a change taken back is still listed: {text}")
    body = decide(2, "Approve with changes")
    body["actions"].sort()
    expect(body == {"scope": "workflows", "scopeValue": "", "workflows": [wf(1)], "actions": ["approve", "input"], "launchRepos": [], "ttl": "1h"}, f"approve with changes sent {body}")

    # A wider place is offered only when asked for, and an empty one is refused on the page.
    page.goto(PAGE)
    card = page.locator(f"#token-{tok(3)}")
    card.locator("[data-edit] > summary").click()
    card.locator('select[name="scope"]').select_option("repo")
    card.get_by_role("button", name="Approve with changes").click()
    expect("Say which one" in card.locator("[data-problem]").inner_text(), "a repository with no value is sent")
    expect(page.locator("#progress").inner_text() == "", "the page says it did something")

    # With the keyboard: Not now.
    card.locator("[data-deny-token]").focus()
    with page.expect_event("load"), page.expect_request(lambda r: r.url.endswith(f"/{tok(3)}/deny")):
        page.keyboard.press("Enter")
    page.wait_for_function("document.getElementById('progress').textContent.startsWith('Turned down')")
    page.locator("#progress a").click()
    page.wait_for_selector(f"#token-{tok(3)}.linked")
    expect("You said not now" in page.locator(f"#token-{tok(3)}").inner_text(), "the one turned down does not say so")

    # Revoked: asked first, then gone from the live ones. This one is older than the newest 200.
    page.goto(PAGE)
    page.once("dialog", lambda d: d.dismiss())
    page.locator(f"#token-{tok(12)} [data-revoke-token]").click()
    expect(page.locator(f"#live #token-{tok(12)}").count() == 1, "revoked without a yes")
    page.once("dialog", lambda d: d.accept())
    decide(12, "Revoke")
    expect(page.locator(f"#live #token-{tok(12)}").count() == 0, "a revoked token is still live")

    expect(not errors, f"page errors: {errors}")
    browser.close()
    print("ok")
