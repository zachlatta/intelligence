"""Headless screenshot and browser check of Standing inputs in Needs you (TestStandingInputsBrowser).

Arguments: base URL, cookie name, cookie value, output directory. Loads /workflows, verifies the
pending and active standing inputs render in Needs you, saves standing-inputs.png, and clicks
Approve on the pending standing input to confirm it becomes active. Exit 77 skips.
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

base, cookie_name, cookie_val, out_dir = sys.argv[1:5]
os.makedirs(out_dir, exist_ok=True)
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

    ctx = browser.new_context(viewport={"width": 1000, "height": 760}, device_scale_factor=2, color_scheme="light")
    ctx.add_cookies([{"name": cookie_name, "value": cookie_val, "domain": host, "path": "/"}])
    page = ctx.new_page()
    errors = []
    page.on("pageerror", lambda e: errors.append(str(e)))
    page.goto(base + "/workflows")
    section = page.locator("#waiting-runs")
    section.wait_for(state="visible", timeout=15000)
    page.locator("#standing-inputs").wait_for(state="visible", timeout=15000)
    page.wait_for_timeout(300)
    section.screenshot(path=os.path.join(out_dir, "standing-inputs.png"))

    approve = page.locator("[data-approve-standing]").first
    approve.wait_for(state="visible", timeout=10000)
    with page.expect_navigation(timeout=15000):
        approve.click()
    if page.locator("[data-approve-standing]").count() != 0:
        print("FAIL: pending standing input still pending after Approve")
        sys.exit(1)
    if errors:
        print("FAIL: page errors:", errors)
        sys.exit(1)
    browser.close()
print("OK")
