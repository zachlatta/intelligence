"""Headless capture of the workflow proposal pages (TestProposalReviewBrowser).

Arguments: base URL, cookie name, cookie value, output directory, then name=path pairs. At 390x844
(phone) and 1280x860 (desktop) it loads each path, checks that the page does not scroll sideways
and that no script failed, and writes a full-page PNG <name>-<viewport>.png. Exit 77 skips.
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
pages = [arg.split("=", 1) for arg in sys.argv[5:]]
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


failures = []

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

    for view, w, h, mobile in (("mobile", 390, 844, True), ("desktop", 1280, 860, False)):
        ctx = browser.new_context(viewport={"width": w, "height": h}, device_scale_factor=2 if mobile else 1,
                                  is_mobile=mobile, has_touch=mobile, color_scheme="light")
        ctx.add_cookies([{"name": cookie_name, "value": cookie_val, "domain": host, "path": "/"}])
        for name, path in pages:
            page = ctx.new_page()
            errors = []
            page.on("pageerror", lambda e: errors.append(str(e)))
            page.goto(base + path)
            page.wait_for_load_state("networkidle")
            wide = page.evaluate("() => document.documentElement.scrollWidth - document.documentElement.clientWidth")
            if wide > 1:
                failures.append(f"{name} {view}: page scrolls sideways by {wide}px")
            if errors:
                failures.append(f"{name} {view}: script errors {errors}")
            page.screenshot(path=os.path.join(out_dir, f"{name}-{view}.png"), full_page=True)
            page.close()
        ctx.close()
    browser.close()

for f in failures:
    print("FAIL:", f)
sys.exit(1 if failures else 0)
