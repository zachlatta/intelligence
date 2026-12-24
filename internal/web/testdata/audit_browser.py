"""Headless check of the audit log page and the host removal dialog (TestAuditBrowser).

Arguments: base URL, cookie name, cookie value. As a phone and as a desktop: /audit fits the
screen, its filters narrow it and a row opens; on /account, Remove says how many saved chats go and
Cancel changes nothing. Then Archive instead archives the host, and the log says so. Exit 77 skips.
"""
import glob
import sys
from pathlib import Path
from urllib.parse import urlparse

try:
    from playwright.sync_api import sync_playwright
except Exception as exc:
    print(f"SKIP: playwright unavailable: {exc}")
    sys.exit(77)

base, cookie_name, cookie_val = sys.argv[1:4]
host = urlparse(base).hostname


def cached_chromium():
    for pat in [
        Path.home() / ".cache" / "ms-playwright" / "chromium_headless_shell-*" / "chrome-headless-shell-*" / "chrome-headless-shell",
        Path.home() / "Library" / "Caches" / "ms-playwright" / "chromium_headless_shell-*" / "chrome-headless-shell-*" / "chrome-headless-shell",
    ]:
        found = sorted(glob.glob(str(pat)))
        if found:
            return found[-1]
    return None


def check(ok, what):
    if not ok:
        print("FAIL:", what)
        sys.exit(1)


def fits(page, what):
    wide = page.evaluate("document.documentElement.scrollWidth - window.innerWidth")
    check(wide <= 0, f"{what} is {wide}px wider than the screen")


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
    for name, width, height, phone in [("phone", 390, 844, True), ("desktop", 1200, 900, False)]:
        ctx = browser.new_context(viewport={"width": width, "height": height}, is_mobile=phone, has_touch=phone)
        ctx.add_cookies([{"name": cookie_name, "value": cookie_val, "domain": host, "path": "/"}])
        page = ctx.new_page()
        page.on("pageerror", lambda e: errors.append(str(e)))

        page.goto(base + "/audit")
        page.locator("#audit-list > li").first.wait_for(timeout=15000)
        fits(page, f"/audit on a {name}")
        row = page.locator("#audit-list > li[data-action='host.remove']").first
        check("312 saved agent chats" in row.inner_text(), "the removal does not say how many chats went")
        row.locator("summary").click()
        check(row.locator("dl").is_visible(), "a row does not open")
        fits(page, f"/audit with a row open on a {name}")

        page.locator("input[name=object]").fill("very-long")
        with page.expect_navigation(timeout=15000):
            page.locator("#audit-filter button").click()
        check(page.locator("#audit-list > li").count() == 1, "the object filter does not narrow the log")
        page.goto(base + "/audit")
        page.locator("select[name=actor]").select_option("server")
        with page.expect_navigation(timeout=15000):
            page.locator("#audit-filter button").click()
        check(page.locator("#audit-list > li[data-action='host.remove']").count() == 0, "the actor filter does not narrow the log")

        page.goto(base + "/account")
        page.locator("button.remove[data-host='host-1']").click()
        dialog = page.locator("#remove-host")
        dialog.wait_for(state="visible", timeout=15000)
        check("12 saved agent chats" in dialog.inner_text(), "the dialog does not say how many chats go")
        box = dialog.bounding_box()
        check(box["x"] >= 0 and box["x"] + box["width"] <= width, f"the dialog does not fit a {name}")
        dialog.locator("[data-part=cancel]").click()
        check(not dialog.is_visible(), "Cancel does not close the dialog")
        if not phone:
            page.locator("button.remove[data-host='host-1']").click()
            with page.expect_navigation(timeout=15000):
                dialog.locator("[data-part=archive]").click()
            page.goto(base + "/audit?object=host-1")
            first = page.locator("#audit-list > li").first.inner_text()
            check("You archived host host-1 from Chrome" in first, f"the log's newest row is {first!r}")
        ctx.close()
    check(not errors, f"page errors: {errors}")
    browser.close()
print("OK")
