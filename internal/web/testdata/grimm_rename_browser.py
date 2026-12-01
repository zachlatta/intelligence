"""Headless check of renaming a started Grimm session (TestGrimmRenameBrowser serves the session).

On a 1100x620 desktop: the ⋯ menu's Rename session… opens the popover with the current name
selected, Escape closes it unchanged, a blank name is refused in place, Enter saves, the header and
the tab title change at once, and after a reload the header, the tab title and the session picker
show the new name. On a 390x844 phone the session picker's Rename this session… opens the same
popover. Then, on desktop and phone, the start page's Active sessions list renames the row in place
(Escape cancels, Enter saves) and the name survives a reload. Writes numbered PNG frames to
out_dir. Exit 77 skips.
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

url, cookie_name, cookie_val, out_dir = sys.argv[1:5]
os.makedirs(out_dir, exist_ok=True)
host = urlparse(url).hostname
NEW = "CSV to Markdown CLI"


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


def shot(page, name, hold=1):
    page.wait_for_timeout(250)
    for _ in range(hold):
        frame[0] += 1
        page.screenshot(path=os.path.join(out_dir, f"{frame[0]:02d}-{name}.png"))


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

    ctx = browser.new_context(viewport={"width": 1100, "height": 620}, device_scale_factor=1)
    ctx.add_cookies([{"name": cookie_name, "value": cookie_val, "domain": host, "path": "/"}])
    page = ctx.new_page()
    errors = []
    page.on("pageerror", lambda e: errors.append(str(e)))
    page.goto(url)
    label = page.locator("#g-picker-label")
    page.wait_for_function("() => document.querySelector('#g-picker-label').textContent.trim() === 'app'", timeout=15000)
    page.wait_for_function("() => document.title === 'Grimm · app'", timeout=15000)
    shot(page, "before", 2)

    page.locator("#g-bar-toggle").click()
    page.locator("#g-more-rename").wait_for(state="visible", timeout=5000)
    shot(page, "menu", 2)
    page.locator("#g-more-rename").click()
    pop = page.locator("#g-rename-pop")
    pop.wait_for(state="visible", timeout=5000)
    inp = page.locator("#g-rename-input")
    check(inp.input_value() == "app", f"input starts at {inp.input_value()!r}")
    check(page.evaluate("() => document.activeElement && document.activeElement.id") == "g-rename-input", "input is not focused")
    check(page.locator("#g-more-pop").is_hidden(), "the ⋯ menu stayed open")

    page.keyboard.press("Escape")
    check(pop.is_hidden(), "Escape did not close the popover")
    check(label.inner_text().strip() == "app", "Escape changed the name")

    page.locator("#g-bar-toggle").click()
    page.locator("#g-more-rename").click()
    pop.wait_for(state="visible", timeout=5000)
    inp.fill("   ")
    page.keyboard.press("Enter")
    page.locator("#g-rename-error").wait_for(state="visible", timeout=5000)
    check("Enter a name" in page.locator("#g-rename-error").inner_text(), "blank name not refused")
    check(pop.is_visible(), "the popover closed on a blank name")

    inp.fill("")
    for i in range(0, len(NEW), 4):
        inp.type(NEW[i:i + 4])
        shot(page, "typing")
    shot(page, "typed", 2)
    page.keyboard.press("Enter")
    page.wait_for_function(f"() => document.querySelector('#g-picker-label').textContent.trim() === {NEW!r}", timeout=10000)
    check(pop.is_hidden(), "the popover stayed open after saving")
    check(page.title() == f"Grimm · {NEW}", f"tab title {page.title()!r}")
    shot(page, "saved", 4)

    page.reload()
    page.wait_for_function(f"() => document.querySelector('#g-picker-label').textContent.trim() === {NEW!r}", timeout=15000)
    page.wait_for_function(f"() => document.title === 'Grimm · {NEW}'", timeout=15000)
    page.locator("#g-picker-btn").click()
    cur = page.locator(".g-picker-list a.is-current .g-picker-name")
    cur.wait_for(state="visible", timeout=5000)
    check(cur.inner_text().strip().startswith(NEW), f"picker row after reload {cur.inner_text()!r}")
    shot(page, "reloaded-picker", 4)
    check(not errors, f"page errors: {errors}")
    ctx.close()

    # Phone: the session picker's Rename this session… opens the same popover.
    ctx = browser.new_context(viewport={"width": 390, "height": 844}, device_scale_factor=2, is_mobile=True, has_touch=True)
    ctx.add_cookies([{"name": cookie_name, "value": cookie_val, "domain": host, "path": "/"}])
    page = ctx.new_page()
    page.goto(url)
    page.wait_for_function(f"() => document.querySelector('#g-picker-label').textContent.trim() === {NEW!r}", timeout=15000)
    page.locator("#g-picker-btn").click()
    page.locator("#g-picker-rename").click()
    page.locator("#g-rename-pop").wait_for(state="visible", timeout=5000)
    box = page.locator("#g-rename-pop").bounding_box()
    check(box and box["x"] >= 0 and box["x"] + box["width"] <= 390, f"phone popover off screen: {box}")
    page.wait_for_timeout(250)
    page.screenshot(path=os.path.join(out_dir, "phone-rename.png"))
    ctx.close()

    # Start page: the Active sessions list renames a row in place, and the name survives a reload.
    START = "Renamed from the list"
    start_url = f"{urlparse(url).scheme}://{urlparse(url).netloc}/?new=1"
    sid = url.rstrip("/").rsplit("/", 1)[-1]
    for width, height, scale, mobile in [(1100, 620, 1, False), (390, 844, 2, True)]:
        ctx = browser.new_context(viewport={"width": width, "height": height}, device_scale_factor=scale, is_mobile=mobile, has_touch=mobile)
        ctx.add_cookies([{"name": cookie_name, "value": cookie_val, "domain": host, "path": "/"}])
        page = ctx.new_page()
        errors = []
        page.on("pageerror", lambda e: errors.append(str(e)))
        page.goto(start_url)
        row = page.locator(f'.g-sl-row[data-session="{sid}"]')
        row.wait_for(state="visible", timeout=15000)
        name = NEW if not mobile else START
        target = START if not mobile else NEW
        check(row.locator(".g-sl-link").inner_text().strip() == name, f"row starts as {row.locator('.g-sl-link').inner_text()!r}")
        row.locator(".g-sl-rename").click()
        inp = row.locator(".g-sl-input")
        inp.wait_for(state="visible", timeout=5000)
        check(inp.input_value() == name, f"list input starts at {inp.input_value()!r}")
        box = row.bounding_box()
        for part in [".g-sl-input", ".g-sl-save", ".g-sl-cancel"]:
            b = row.locator(part).bounding_box()
            check(b and b["x"] >= 0 and b["x"] + b["width"] <= width, f"{part} off screen at {width}px: {b}")
        page.keyboard.press("Escape")
        check(row.locator(".g-sl-form").count() == 0, "Escape did not close the list box")
        check(row.locator(".g-sl-link").inner_text().strip() == name, "Escape changed the list name")
        row.locator(".g-sl-rename").click()
        inp.fill(target)
        if not mobile:
            shot(page, "list-typed", 3)
        else:
            page.wait_for_timeout(250)
            page.screenshot(path=os.path.join(out_dir, "phone-list-rename.png"))
        page.keyboard.press("Enter")
        page.wait_for_function(
            f"() => document.querySelector('.g-sl-row[data-session=\"{sid}\"] .g-sl-link').textContent.trim() === {target!r}", timeout=10000)
        check(row.locator(".g-sl-form").count() == 0, "the list box stayed open after saving")
        if not mobile:
            shot(page, "list-saved", 3)
        page.reload()
        row.wait_for(state="visible", timeout=15000)
        check(row.locator(".g-sl-link").inner_text().strip() == target, f"after reload the row is {row.locator('.g-sl-link').inner_text()!r}")
        check(not errors, f"page errors: {errors}")
        ctx.close()
    browser.close()
print("ok: rename a started session from its page and the start page list, persisted across reload")
