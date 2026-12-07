"""Headless check of a pending burst devbox proposal on /hosts#devboxes (TestDevboxProposalBrowser).

Arguments: base URL, cookie name, cookie value, output directory. It loads /hosts#devboxes, waits
for the proposal's card with Approve and Deny, saves devbox-proposal.png of the Devboxes section,
clicks Deny and waits for the stream to take the card away. Any script error fails it. Exit 77
skips.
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

    ctx = browser.new_context(viewport={"width": 1100, "height": 760}, device_scale_factor=2, color_scheme="light")
    ctx.add_cookies([{"name": cookie_name, "value": cookie_val, "domain": host, "path": "/"}])
    page = ctx.new_page()
    errors = []
    page.on("pageerror", lambda e: errors.append(str(e)))
    page.goto(base + "/hosts#devboxes")
    card = page.locator(".dbx-proposal")
    card.wait_for(timeout=15000)
    for sel in (".dbx-approve", ".dbx-deny"):
        if not card.locator(sel).is_visible():
            print(f"FAIL: {sel} not visible")
            sys.exit(1)
    section = page.locator("#devboxes")
    section.scroll_into_view_if_needed()
    page.wait_for_timeout(300)
    section.screenshot(path=os.path.join(out_dir, "devbox-proposal.png"))
    card.locator(".dbx-deny").click()
    page.locator(".dbx-proposal").wait_for(state="detached", timeout=20000)
    if errors:
        print("FAIL: page errors: " + "; ".join(errors))
        sys.exit(1)
    print("ok: proposal shown with Approve and Deny; Deny removed it")
    browser.close()
