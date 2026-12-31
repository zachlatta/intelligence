"""Headless check of the Needs you bulk reply panel on a 390 px wide phone (TestBulkReplyBrowser).

/workflows shows "Review 3 prefilled replies"; it opens one panel listing each waiting run with its
ask's first line and its drafted reply, the prefilled ones checked. The human edits one reply,
unchecks another and sends; each sent run says so, and nothing is wider than the screen. Writes
PNG frames to out_dir. Exit 77 skips.
"""
import glob
import os
import sys
from pathlib import Path
from urllib.parse import urlparse

try:
    from playwright.sync_api import sync_playwright
except Exception as exc:
    print(f"SKIP: playwright unavailable: {exc}")
    sys.exit(77)

page_url, cookie_name, cookie_val, out_dir = sys.argv[1:5]
os.makedirs(out_dir, exist_ok=True)
host = urlparse(page_url).hostname
WIDTH = 390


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


frame = [0]


def shot(page, name):
    page.wait_for_timeout(250)
    frame[0] += 1
    page.screenshot(path=os.path.join(out_dir, f"{frame[0]:02d}-{name}.png"))


def fits(page, what):
    wide = page.evaluate("() => document.scrollingElement.scrollWidth")
    check(wide <= WIDTH, f"{what}: page is {wide}px wide on a {WIDTH}px screen")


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

    ctx = browser.new_context(viewport={"width": WIDTH, "height": 844}, device_scale_factor=1, is_mobile=True, has_touch=True)
    ctx.add_cookies([{"name": cookie_name, "value": cookie_val, "domain": host, "path": "/"}])
    page = ctx.new_page()
    errors = []
    page.on("pageerror", lambda e: errors.append(str(e)))

    page.goto(page_url)
    opener = page.locator('[data-bulk-reply="prefilled"]')
    opener.wait_for(state="visible", timeout=15000)
    check(opener.inner_text().strip() == "Review 3 prefilled replies", f"control reads {opener.inner_text()!r}")
    box = opener.bounding_box()
    check(box is not None and box["x"] >= 0 and box["x"] + box["width"] <= WIDTH, f"control off screen: {box}")
    page.evaluate("() => window.scrollTo(0, document.getElementById('waiting-runs').getBoundingClientRect().top + window.scrollY - 60)")
    fits(page, "Needs you")
    shot(page, "needs-you")

    opener.tap()
    panel = page.locator("#bulk-reply")
    panel.wait_for(state="visible", timeout=5000)
    items = panel.locator("[data-bulk-run]")
    check(items.count() == 4, f"panel lists {items.count()} runs, want 4")
    checked = [items.nth(i).locator("[data-bulk-check]").is_checked() for i in range(4)]
    check(checked == [True, True, True, False], f"checked = {checked}")
    fits(page, "panel")
    for i in range(4):
        b = items.nth(i).locator("[data-bulk-text]").bounding_box()
        check(b is not None and b["x"] >= 0 and b["x"] + b["width"] <= WIDTH, f"reply box {i} off screen: {b}")
    page.evaluate("() => window.scrollTo(0, document.getElementById('bulk-reply').getBoundingClientRect().top + window.scrollY - 60)")
    shot(page, "panel-open")

    items.nth(1).locator("[data-bulk-text]").fill("OK to deploy by hand. Check the health page after.")
    items.nth(2).locator("[data-bulk-check]").tap()
    items.nth(1).scroll_into_view_if_needed()
    shot(page, "edit-and-uncheck")

    send = panel.locator("[data-bulk-send]")
    b = send.bounding_box()
    check(b is not None and b["x"] + b["width"] <= WIDTH, f"Send selected off screen: {b}")
    send.tap()
    page.wait_for_function("() => document.querySelectorAll('#bulk-reply .bulk-item.sent').length === 2", timeout=15000)
    status = panel.locator("[data-bulk-status]").inner_text()
    check(status == "Sent 2.", f"status reads {status!r}")
    check(items.nth(0).locator("[data-bulk-result]").inner_text() == "Sent ✓", "first run lacks its result")
    check(not items.nth(2).evaluate("e => e.classList.contains('sent')"), "unchecked run was sent")
    fits(page, "results")
    items.nth(0).scroll_into_view_if_needed()
    shot(page, "sent")

    check(not errors, f"page errors: {errors}")
    browser.close()
    print("ok")
