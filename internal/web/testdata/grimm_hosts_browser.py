"""Headless check of Grimm's hosts UI (TestGrimmHostsBrowser serves the session).

On a 390x844 phone: the manager-host badge sits whole beside a long session title, the Fleet tab
opens with one chip per host, a chip opens the host's bottom sheet with its queue reason and lazy
detail, and the badge opens the manager host's sheet in one tap. On a 1280x800 desktop: the chips
sit at the top of the right column. Writes numbered PNGs to out_dir. Exit 77 skips.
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


def shot(page, name):
    page.wait_for_timeout(250)
    page.screenshot(path=os.path.join(out_dir, name))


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

    # Phone
    ctx = browser.new_context(viewport={"width": 390, "height": 844}, device_scale_factor=2, is_mobile=True, has_touch=True)
    ctx.add_cookies([{"name": cookie_name, "value": cookie_val, "domain": host, "path": "/"}])
    page = ctx.new_page()
    errors = []
    page.on("pageerror", lambda e: errors.append(str(e)))
    page.goto(url)
    badge = page.locator("#g-mgr-host")
    badge.wait_for(state="visible", timeout=15000)
    page.wait_for_function("() => document.querySelector('#g-mgr-host .g-mh-name')", timeout=15000)
    check(badge.inner_text().strip() == "host-1", f"badge text {badge.inner_text()!r}")
    box = badge.bounding_box()
    check(box and box["x"] >= 0 and box["x"] + box["width"] <= 390, f"badge off screen: {box}")
    whole = page.evaluate("() => { const n = document.querySelector('#g-mgr-host .g-mh-name'); return n.scrollWidth <= n.clientWidth + 1; }")
    check(whole, "badge host name is truncated")
    label = page.locator("#g-picker-label").inner_text()
    check("host-1" not in label, f"picker label still carries the host: {label!r}")
    check(page.locator("#g-more-host").count() == 0, "the ⋯ menu still has Host resources…")
    shot(page, "01-phone-chat.png")

    page.locator('#g-tabs button[data-tab="fleet"]').click()
    chips = page.locator("#g-fleet-hosts .g-hchip")
    chips.first.wait_for(state="visible", timeout=10000)
    page.wait_for_function("() => document.querySelectorAll('#g-fleet-hosts .g-hchip').length === 4", timeout=10000)
    names = chips.evaluate_all("els => els.map(e => e.dataset.host)")
    check(names[0] == "host-1" and set(names) == {"host-1", "gpu-box", "build-box", "spare-box"}, f"chips {names}")
    states = dict(chips.evaluate_all("els => els.map(e => [e.dataset.host, e.dataset.state])"))
    check(states["build-box"] == "full", f"build-box state {states}")
    check(states["gpu-box"] == "near", f"gpu-box state {states}")
    strip_top = page.locator("#g-fleet-hosts").bounding_box()["y"]
    list_top = page.locator("#g-fleet-list").bounding_box()["y"]
    check(strip_top < list_top, "chips are not above the Fleet list")
    shot(page, "02-phone-fleet.png")

    page.locator('#g-fleet-hosts .g-hchip[data-host="build-box"]').click()
    sheet = page.locator("#g-host-sheet")
    sheet.locator(".g-hs-banner").wait_for(state="visible", timeout=5000)
    sheet.locator(".g-hs-queued").wait_for(state="visible", timeout=10000)
    check("Nightly integration suite" in sheet.inner_text(), "queued run missing from the sheet")
    panel = sheet.locator(".g-hs-panel").bounding_box()
    check(panel["y"] + panel["height"] >= 843, f"phone sheet is not a bottom sheet: {panel}")
    shot(page, "03-phone-sheet.png")

    page.keyboard.press("Escape")
    check(sheet.is_hidden(), "Escape did not close the sheet")
    page.locator('#g-tabs button[data-tab="chat"]').click()
    badge.click()
    sheet.locator(".g-hs-mgr").wait_for(state="visible", timeout=5000)
    sheet.locator(".g-hs-detail .g-hs-sec").first.wait_for(state="visible", timeout=10000)
    check(sheet.get_attribute("data-host") == "host-1", "badge opened the wrong host")
    shot(page, "04-phone-manager.png")
    check(not errors, f"page errors: {errors}")
    ctx.close()

    # Desktop
    ctx = browser.new_context(viewport={"width": 1280, "height": 800}, device_scale_factor=1)
    ctx.add_cookies([{"name": cookie_name, "value": cookie_val, "domain": host, "path": "/"}])
    page = ctx.new_page()
    page.goto(url)
    page.locator("#g-right #g-hosts-strip .g-hchip").first.wait_for(state="visible", timeout=15000)
    check(page.locator("#g-mgr-host").is_visible(), "desktop badge hidden")
    page.locator('#g-hosts-strip .g-hchip[data-host="build-box"]').click()
    page.locator("#g-host-sheet .g-hs-queued").wait_for(state="visible", timeout=10000)
    shot(page, "05-desktop-sheet.png")
    ctx.close()
    browser.close()
print("ok: hosts UI on phone and desktop")
