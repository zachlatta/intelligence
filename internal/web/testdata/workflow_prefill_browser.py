"""Headless check of MCP prefills in the standard pages (TestWorkflowPrefillBrowser serves them).

On a 1100x760 desktop: the proposal review page shows the MCP client's suggestion (its
recommendation, note and author) with an edit form filled with the suggested fields; Apply edits
saves the human's edit and leaves the proposal pending with Approve still there. The run page shows
the ask's suggestion above the reply box, which holds the drafted reply; Dismiss removes both and
the run still waits. Writes PNG frames to out_dir. Exit 77 skips.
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

proposal_url, run_url, cookie_name, cookie_val, out_dir = sys.argv[1:6]
os.makedirs(out_dir, exist_ok=True)
host = urlparse(proposal_url).hostname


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
    page.screenshot(path=os.path.join(out_dir, f"{name}.png"))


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

    page.goto(proposal_url)
    box = page.locator("#prefill")
    box.wait_for(state="visible", timeout=15000)
    check("Recommends approve" in box.inner_text(), "no recommendation badge")
    check("MCP token" in box.inner_text(), "no MCP attribution")
    check(page.locator("#prefill-summary").input_value() == "Add CSV export to the reports page", "summary not prefilled")
    page.locator("#prefill").scroll_into_view_if_needed()
    page.evaluate("() => window.scrollTo(0, document.querySelector('.review-summary').getBoundingClientRect().top + window.scrollY - 70)")
    shot(page, "proposal-prefill")

    page.locator("#prefill-input").fill("Add CSV export to the reports page. Quote commas, and include every column.")
    page.locator("[data-prefill-apply]").click()
    page.wait_for_load_state("load")
    page.wait_for_function("() => !document.getElementById('prefill')", timeout=15000)
    check(page.locator('[data-action="approve"]').count() == 1, "the proposal is no longer pending")
    check("include every column" in page.content(), "the edit did not save")

    page.goto(run_url)
    card = page.locator("#ask-prefill")
    card.wait_for(state="visible", timeout=15000)
    check(page.locator("#reply").input_value() == "Use us-east-1, as production does.", "reply box lacks the draft")
    page.evaluate("() => window.scrollTo(0, document.getElementById('ask').getBoundingClientRect().top + window.scrollY - 70)")
    shot(page, "run-ask-prefill")
    page.locator("[data-dismiss-prefill]").click()
    page.wait_for_function("() => !document.getElementById('ask-prefill')", timeout=15000)
    check(page.locator("#reply").input_value() == "", "dismiss kept the untouched draft")
    check("The orchestrator is asking you" in page.content(), "the run stopped waiting")

    check(not errors, f"page errors: {errors}")
    browser.close()
    print("ok")
