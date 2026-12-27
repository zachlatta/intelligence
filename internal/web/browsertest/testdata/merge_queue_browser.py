"""Headless browser check of the merge queue page (TestMergeQueueBrowser), on synthetic local data.

Arguments: base URL, cookie name, cookie value, output directory, viewport (desktop or phone), state
(planned, testing, stopped, failed, off or on), the title of a change in it.

It checks that a release says its phase, why, its changes, its steps and the stop, that the page fits
its width, and that Stop asks why, stops the queue and leaves only Start. It saves
queue-<state>-<viewport>.png. Exit 77 skips.
"""
import glob
import os
import sys
from pathlib import Path
from urllib.parse import urlparse

try:
    from playwright.sync_api import sync_playwright, expect
except Exception as exc:
    print(f"SKIP: playwright unavailable: {exc}")
    sys.exit(77)

base, cookie_name, cookie_val, out_dir, viewport, state, change = sys.argv[1:8]
os.makedirs(out_dir, exist_ok=True)
phone = viewport == "phone"
size = {"width": 390, "height": 844} if phone else {"width": 1100, "height": 900}
BADGE = {"testing": "Testing", "stopped": "Stopped", "failed": "Failed", "off": "Landed"}
QUEUE = {"planned": "Shadow mode", "testing": "Releases on", "stopped": "Stopped", "failed": "Stopped", "off": "Off", "on": "Releases on"}
WHY = {
    "testing": "testing on release worker",
    "stopped": "failed deployment check: post:smoke",
    "failed": "second full check failed: suite",
    "off": "watch passed",
}


def cached_chromium():
    for pat in [
        Path.home() / ".cache" / "ms-playwright" / "chromium_headless_shell-*" / "chrome-headless-shell-*" / "chrome-headless-shell",
        Path.home() / "Library" / "Caches" / "ms-playwright" / "chromium_headless_shell-*" / "chrome-headless-shell-*" / "chrome-headless-shell",
    ]:
        found = sorted(glob.glob(str(pat)))
        if found:
            return found[-1]
    return None


def fits(page):
    wide = page.evaluate("document.documentElement.scrollWidth - document.documentElement.clientWidth")
    assert wide <= 0, f"the page is {wide}px wider than the screen"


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
            print(f"SKIP: chromium could not start: {exc}")
            sys.exit(77)
    ctx = browser.new_context(viewport=size, has_touch=phone, is_mobile=phone)
    ctx.add_cookies([{"name": cookie_name, "value": cookie_val, "domain": urlparse(base).hostname, "path": "/"}])
    page = ctx.new_page()
    errors = []
    page.on("pageerror", lambda e: errors.append(str(e)))
    page.goto(base + "/queue", wait_until="load")
    release = page.locator("[data-release]")
    press = (lambda b: b.tap()) if phone else (lambda b: b.click())
    expect(page.locator("section[data-queue] .card-head .badge").first).to_have_text(QUEUE[state])
    if state in ("planned", "on"):
        expect(release).to_have_count(0)
        expect(page.locator(".badge", has_text="Planned")).to_have_count(1)
        expect(page.get_by_role("link", name=change)).to_be_visible()
    else:
        expect(release).to_have_count(1)
        expect(release.locator(".card-head .badge")).to_have_text(BADGE[state])
        expect(release).to_contain_text(WHY[state])
        expect(release.get_by_role("link", name=change)).to_be_visible()
        steps = release.locator("details")
        if state in ("testing", "off"):
            press(steps.locator("summary"))
        expect(steps.get_by_text("make preflight")).to_be_visible()
        expect(steps.get_by_text("Full suite")).to_be_visible()
        expect(release.locator('[data-act="first"], [data-act="remove"]')).to_have_count(0)
    fits(page)
    page.screenshot(path=os.path.join(out_dir, f"queue-{state}-{viewport}.png"), full_page=True)

    stop = page.get_by_role("button", name="Stop the queue")
    start = page.get_by_role("button", name="Start the queue")
    if state == "testing":
        button = release.get_by_role("button", name="Stop the queue")
        box = button.bounding_box()
        assert box and box["height"] >= (32 if phone else 24), f"the stop is too small to press: {box}"
        page.once("dialog", lambda d: d.dismiss())
        press(button)
        expect(stop.first).to_be_enabled()  # saying nothing stops nothing
        page.once("dialog", lambda d: d.accept("checks look wrong"))
        with page.expect_navigation():
            press(button)
        expect(stop).to_have_count(0)
        expect(start).to_have_count(1)
        expect(page.locator("main")).to_contain_text("checks look wrong")
        fits(page)
        page.screenshot(path=os.path.join(out_dir, f"queue-{state}-stopped-by-owner-{viewport}.png"), full_page=True)
    elif state in ("stopped", "failed"):
        expect(stop).to_have_count(0)
        expect(start).to_have_count(1)
    assert not errors, errors
    print(f"ok {state} {viewport}")
    browser.close()
