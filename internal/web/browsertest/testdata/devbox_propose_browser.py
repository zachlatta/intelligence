"""Headless check of the Propose burst devbox button on /hosts#devboxes (TestDevboxProposeBrowser).

Arguments: base URL, cookie name, cookie value, output directory. It loads /hosts#devboxes, checks
the spec and price fields, submits with no reason and waits for the server to ask for one, types
one with HTML in it, asks for 512 GiB (more than any listing) and waits for the no-match note
with the closest listings (saving devbox-propose-nomatch.png), clicks Use these specs, fills a
repository, clicks Propose burst devbox and waits for the pending proposal's card with Approve
and Deny. It saves devbox-propose.png of the Devboxes section, and devbox-propose-phone.png and
devbox-propose-phone-card.png as a phone shows them, then clicks Propose again and waits
for the conflict (one proposal at a time) to show inline. It never clicks Approve. Any script
error fails it. Exit 77 skips.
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
    form = page.locator("form.dbx-propose")
    form.wait_for(state="visible", timeout=15000)
    if page.locator(".dbx-proposal").count() != 0:
        print("FAIL: a proposal shows before Propose")
        sys.exit(1)
    for name in ("min_ram_gib", "min_cpus", "max_hourly_usd", "prefer_fast", "save_default"):
        if not form.locator(f'input[name="{name}"]').is_visible():
            print(f"FAIL: the {name} field is not visible")
            sys.exit(1)
    if form.locator('input[name="location"]').count() != 3:
        print("FAIL: want three location boxes")
        sys.exit(1)
    if form.locator('input[name="min_ram_gib"]').get_attribute("placeholder") != "64":
        print("FAIL: RAM placeholder is not the default 64")
        sys.exit(1)

    # Nothing waits and no machine is full: the server asks for a reason.
    reason = form.locator('input[name="reason"]')
    form.locator('button[type="submit"]').click()
    form.locator(".dbx-propose-msg.is-err").wait_for(timeout=15000)
    if "add a short reason" not in form.locator(".dbx-propose-msg").inner_text() or reason.get_attribute("aria-invalid") != "true":
        print("FAIL: no reason was not refused at its field")
        sys.exit(1)
    reason.fill("a test of <b>big</b> work")

    # More RAM than any listing has: a note and the closest listings, not an error.
    form.locator('input[name="min_ram_gib"]').fill("512")
    form.locator('button[type="submit"]').click()
    nomatch = form.locator(".dbx-nomatch")
    nomatch.wait_for(state="visible", timeout=15000)
    if "No auction listing matches these specs right now" not in nomatch.inner_text():
        print(f"FAIL: no-match note says {nomatch.inner_text()!r}")
        sys.exit(1)
    if nomatch.locator("li").count() != 2 or page.locator(".dbx-propose-msg.is-err").count() != 0:
        print("FAIL: want two closest listings and no error")
        sys.exit(1)
    if page.locator(".dbx-proposal").count() != 0:
        print("FAIL: a no-match made a proposal")
        sys.exit(1)
    section = page.locator("#devboxes")
    section.scroll_into_view_if_needed()
    page.wait_for_timeout(300)
    section.screenshot(path=os.path.join(out_dir, "devbox-propose-nomatch.png"))
    nomatch.locator("li").nth(1).locator("button.dbx-use-specs").click()
    if form.locator('input[name="min_ram_gib"]').input_value() != "128":
        print("FAIL: Use these specs did not fill the RAM")
        sys.exit(1)

    form.locator('input[name="repo"]').fill("acme/app")
    form.locator('button[type="submit"]').click()
    card = page.locator(".dbx-proposal")
    card.wait_for(timeout=15000)
    for sel in (".dbx-approve", ".dbx-deny"):
        if not card.locator(sel).is_visible():
            print(f"FAIL: {sel} not visible")
            sys.exit(1)
    if "acme/app" not in card.inner_text():
        print("FAIL: the card does not name acme/app")
        sys.exit(1)
    why = card.locator(".dbx-reason").inner_text()
    if 'for "a test of <b>big</b> work"' not in why or "host-alpha was at 43% memory" not in why or "host-beta was unknown" not in why:
        print(f"FAIL: the card's reason says {why!r}")
        sys.exit(1)
    if "Asked for ≥128 GB" not in card.inner_text():
        print(f"FAIL: the card does not show the specs asked for: {card.inner_text()!r}")
        sys.exit(1)
    if not nomatch.is_hidden():
        print("FAIL: the no-match note stays after a proposal")
        sys.exit(1)
    msg = form.locator(".dbx-propose-msg")
    if "Proposed" not in msg.inner_text():
        print(f"FAIL: status says {msg.inner_text()!r}")
        sys.exit(1)
    section.scroll_into_view_if_needed()
    page.wait_for_timeout(300)
    section.screenshot(path=os.path.join(out_dir, "devbox-propose.png"))

    phone_ctx = browser.new_context(viewport={"width": 390, "height": 844}, device_scale_factor=2, has_touch=True, is_mobile=True, color_scheme="light")
    phone_ctx.add_cookies([{"name": cookie_name, "value": cookie_val, "domain": host, "path": "/"}])
    phone = phone_ctx.new_page()
    phone.on("pageerror", lambda e: errors.append(str(e)))
    phone.goto(base + "/hosts#devboxes")
    phone.locator(".dbx-proposal").wait_for(timeout=15000)
    phone.locator('input[name="reason"]').fill("big work planned")
    phone.evaluate("document.activeElement.blur(); document.querySelector('#devboxes').scrollIntoView()")
    phone.wait_for_timeout(300)
    if phone.evaluate("document.documentElement.scrollWidth > document.documentElement.clientWidth"):
        print("FAIL: the page is wider than a phone")
        sys.exit(1)
    phone.screenshot(path=os.path.join(out_dir, "devbox-propose-phone.png"))
    phone.locator(".dbx-proposal").screenshot(path=os.path.join(out_dir, "devbox-propose-phone-card.png"))
    phone_ctx.close()

    form.locator('button[type="submit"]').click()
    page.locator(".dbx-propose-msg.is-err").wait_for(timeout=15000)
    if page.locator(".dbx-proposal").count() != 1:
        print("FAIL: a second Propose added a card")
        sys.exit(1)
    if form.locator('button[type="submit"]').is_disabled():
        print("FAIL: Propose stays disabled after the conflict")
        sys.exit(1)
    if errors:
        print("FAIL: page errors: " + "; ".join(errors))
        sys.exit(1)
    print("ok: Propose showed a pending card with Approve and Deny; a second Propose showed " + repr(msg.inner_text()))
    browser.close()
