"""Headless check of a Codex manager's speed in Grimm (TestGrimmCodexSpeedBrowser serves it).

On a 1100x760 desktop: the new-session form's Options hide Speed for the default Claude manager,
show it (Default, Fast, Ultrafast) once GPT-6.2 Sol (Codex) is picked, and hide it again for
Claude; then the started session's header names its Codex manager's speed. Writes numbered PNG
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

base, session, cookie_name, cookie_val, out_dir = sys.argv[1:6]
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

    ctx = browser.new_context(viewport={"width": 1100, "height": 760}, device_scale_factor=1)
    ctx.add_cookies([{"name": cookie_name, "value": cookie_val, "domain": host, "path": "/"}])
    page = ctx.new_page()
    errors = []
    page.on("pageerror", lambda e: errors.append(str(e)))
    page.goto(base + "/?new=1")
    page.locator("#g-new").wait_for(state="visible", timeout=15000)
    page.locator("#g-new-options summary").click()
    model = page.locator("#g-new-model")
    model.wait_for(state="visible", timeout=5000)
    page.evaluate("() => window.scrollTo(0, document.querySelector('#g-new-sandbox-wrap').getBoundingClientRect().top + window.scrollY - 120)")
    speed = page.locator("#g-new-speed-wrap")
    check(speed.is_hidden(), "Speed shows for the default Claude manager")
    shot(page, "claude", 2)

    model.select_option("codex/gpt-6.2-sol")
    speed.wait_for(state="visible", timeout=5000)
    opts = page.locator("#g-new-speed option").all_inner_texts()
    check(opts == ["Default", "Fast", "Ultrafast"], f"speed options {opts}")
    page.locator("#g-new-thinking").select_option("xhigh")
    shot(page, "codex", 2)
    page.locator("#g-new-speed").select_option("ultrafast")
    shot(page, "ultrafast", 4)

    model.select_option("claude/claude-opus-5-5")
    check(speed.is_hidden(), "Speed stayed for Claude")
    check(page.locator("#g-new-speed").input_value() == "", "Speed kept a tier for Claude")

    page.goto(base + "/grimm/" + session)
    page.wait_for_function("() => (document.querySelector('#g-model') || {}).textContent?.includes('ultrafast')", timeout=15000)
    badge = page.locator("#g-model").inner_text()
    check("gpt-6.2-sol" in badge and "ultrafast" in badge, f"header badge {badge!r}")
    shot(page, "header", 3)
    check(not errors, f"page errors: {errors}")
    ctx.close()
    browser.close()
print("ok: Codex manager speed in the new-session form and the session header")
