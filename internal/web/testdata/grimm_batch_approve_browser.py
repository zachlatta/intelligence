"""Headless check of Approve all in Grimm (TestGrimmBatchApproveBrowser serves the session).

On a 1000x760 desktop: the manager message that attached four proposals shows a bar with
"Approve all (3)" and "1 needs individual review" (the fourth has a Grimm suggestion), the first
click turns it into an inline confirm, the second approves the three and reports "3 approved".
On a 390x844 phone the bar's button is full width and at least 44px tall. Writes numbered PNG
frames to out_dir. Exit 77 skips.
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
BAR = ".g-msg.grimm .gw-msg-actions .gw-batch"


def cached_chromium():
    for pat in [
        Path.home() / ".cache" / "ms-playwright" / "chromium_headless_shell-*" / "chrome-headless-shell-*" / "chrome-headless-shell",
        Path.home() / "Library" / "Caches" / "ms-playwright" / "chromium_headless_shell-*" / "chrome-headless-shell-*" / "chrome-headless-shell",
    ]:
        found = sorted(glob.glob(str(pat)))
        if found:
            return found[-1]
    return None


def center(page):
    # The message above the bar, in view (the bar redraws on each stream update).
    page.evaluate("sel => { const b = document.querySelector(sel); if (b) b.closest('.g-msg').scrollIntoView({block: 'center'}); }", BAR)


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

    # The phone first, read-only: the button is full width and tall enough to tap.
    ctx = browser.new_context(viewport={"width": 390, "height": 844}, device_scale_factor=1, has_touch=True, is_mobile=True)
    ctx.add_cookies([{"name": cookie_name, "value": cookie_val, "domain": host, "path": "/"}])
    page = ctx.new_page()
    page.goto(url)
    page.wait_for_selector(BAR + " .gw-batch-approve", timeout=20000)
    page.locator(BAR).scroll_into_view_if_needed()
    btn = page.locator(BAR + " .gw-batch-approve").bounding_box()
    bar = page.locator(BAR).bounding_box()
    check(btn and btn["height"] >= 44, f"phone button too short: {btn}")
    check(btn and bar and btn["width"] >= bar["width"] - 40, f"phone button not full width: {btn} in {bar}")
    page.wait_for_timeout(250)
    page.screenshot(path=os.path.join(out_dir, "phone-bar.png"))
    ctx.close()

    ctx = browser.new_context(viewport={"width": 1000, "height": 760}, device_scale_factor=1)
    ctx.add_cookies([{"name": cookie_name, "value": cookie_val, "domain": host, "path": "/"}])
    page = ctx.new_page()
    errors = []
    page.on("pageerror", lambda e: errors.append(str(e)))
    page.goto(url)
    page.wait_for_selector(BAR + " .gw-batch-approve", timeout=20000)
    center(page)
    text = page.locator(BAR).inner_text()
    check("Approve all (3)" in text, f"bar reads {text!r}")
    check("1 needs individual review" in text, f"bar misses the exclusion: {text!r}")
    check("Review in Needs you" in text, f"bar misses the review link: {text!r}")
    check("Publish" not in page.locator(BAR + " .gw-batch-list").inner_text(), "the suggested proposal is in the group")
    shot(page, "bar", 4)
    page.locator(BAR + " .gw-batch-approve").click()
    page.wait_for_selector(BAR + " .gw-batch-confirm", timeout=5000)
    shot(page, "confirm", 3)
    page.locator(BAR + " .gw-batch-confirm").click()
    page.wait_for_function(
        "sel => { const r = document.querySelector(sel + ' .gw-batch-result'); return r && r.textContent.includes('3 approved'); }",
        arg=BAR, timeout=20000)
    result = page.locator(BAR + " .gw-batch-result").inner_text()
    check("failed" not in result, f"result reads {result!r}")
    center(page)
    shot(page, "approved", 5)
    check(not errors, f"page errors: {errors}")
    ctx.close()
    browser.close()
print("ok: Approve all (3) confirmed inline and approved three, leaving the suggested one")
