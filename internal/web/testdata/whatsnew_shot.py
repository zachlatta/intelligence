"""Screenshot of one page for a What's New demo (TestWhatsNewShot, `make whatsnew-shot`).

Arguments: base URL, cookie name, cookie value, page path, output PNG, viewport width, viewport
height, and a CSS selector ("" for the whole viewport). Loads the page signed in, waits for it to
settle, types WHATSNEW_SHOT_FILL in the page's first search box when it is set, clicks WHATSNEW_SHOT_CLICK (a CSS selector) when it is set, in the colour scheme
WHATSNEW_SHOT_SCHEME (light, the default, or dark), as a phone with WHATSNEW_SHOT_TOUCH=1, and saves the PNG at one device pixel per CSS pixel, so a demo stays small. Exit 77 when
Playwright or Chromium is missing; 1 when the page throws or the selector matches nothing.
"""
import glob
import os
import shutil
import sys
from pathlib import Path
from urllib.parse import urlparse

try:
    from playwright.sync_api import sync_playwright
except Exception as exc:
    print(f"SKIP: playwright unavailable: {exc}")
    sys.exit(77)

base, cookie_name, cookie_val, page_path, out, width, height, selector = sys.argv[1:9]
os.makedirs(os.path.dirname(out) or ".", exist_ok=True)
host = urlparse(base).hostname


def cached_chromium():
    if env := os.environ.get("PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH"):
        if os.path.isfile(env):
            return env
    for pat in [
        Path.home() / ".cache" / "ms-playwright" / "chromium_headless_shell-*" / "chrome-headless-shell-*" / "chrome-headless-shell",
        Path.home() / "Library" / "Caches" / "ms-playwright" / "chromium_headless_shell-*" / "chrome-headless-shell-*" / "chrome-headless-shell",
    ]:
        found = sorted(glob.glob(str(pat)))
        if found:
            return found[-1]
    for name in ("google-chrome", "google-chrome-stable", "chromium", "chromium-browser"):
        if exe := shutil.which(name):
            return exe
    return None


with sync_playwright() as p:
    try:
        browser = p.chromium.launch(headless=True)
    except Exception:
        exe = cached_chromium()
        if not exe:
            print("SKIP: chromium unavailable (uv run --with playwright playwright install chromium)")
            sys.exit(77)
        try:
            browser = p.chromium.launch(headless=True, executable_path=exe)
        except Exception as exc:
            print(f"SKIP: chromium does not start: {exc}")
            sys.exit(77)

    # WHATSNEW_SHOT_SCHEME: light (the default) or dark, the prefers-color-scheme the page sees.
    scheme = os.environ.get("WHATSNEW_SHOT_SCHEME", "") or "light"
    if scheme not in ("light", "dark"):
        print(f"FAIL: WHATSNEW_SHOT_SCHEME {scheme!r}: give light or dark")
        sys.exit(1)
    # WHATSNEW_SHOT_TOUCH=1: a phone (touch, no hover), as the page sees one.
    touch = os.environ.get("WHATSNEW_SHOT_TOUCH", "") == "1"
    ctx = browser.new_context(viewport={"width": int(width), "height": int(height)}, device_scale_factor=1, color_scheme=scheme,
                              is_mobile=touch, has_touch=touch)
    ctx.add_cookies([{"name": cookie_name, "value": cookie_val, "domain": host, "path": "/"}])
    page = ctx.new_page()
    errors = []
    page.on("pageerror", lambda e: errors.append(str(e)))
    resp = page.goto(base + page_path, wait_until="load")
    if resp is not None and resp.status >= 400:
        print(f"FAIL: {page_path} answered {resp.status}")
        sys.exit(1)
    # pages stream changes, so the network never goes idle: give the scripts a moment instead
    page.wait_for_timeout(800)
    # WHATSNEW_SHOT_FILL: words to type in the page's first search box, before any click.
    fill = os.environ.get("WHATSNEW_SHOT_FILL", "")
    if fill:
        try:
            page.locator("input[type=search]").first.fill(fill, timeout=15000)
        except Exception:
            print(f"FAIL: no search box to fill on {page_path}")
            sys.exit(1)
        page.wait_for_timeout(600)
    # WHATSNEW_SHOT_CLICK: a CSS selector to click first, for a panel the page opens on a click.
    click = os.environ.get("WHATSNEW_SHOT_CLICK", "")
    if click:
        try:
            page.locator(click).first.click(timeout=15000)
        except Exception:
            print(f"FAIL: nothing clickable matches {click!r} on {page_path}")
            sys.exit(1)
        page.wait_for_timeout(600)
    if selector:
        el = page.locator(selector).first
        try:
            el.wait_for(state="visible", timeout=15000)
        except Exception:
            print(f"FAIL: nothing visible matches {selector!r} on {page_path}")
            sys.exit(1)
        el.screenshot(path=out)
    else:
        page.screenshot(path=out)
    if errors:
        print("FAIL: page errors:", errors)
        sys.exit(1)
    browser.close()
print("OK", out)
