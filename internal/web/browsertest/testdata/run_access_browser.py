"""Headless browser check of a V2 run's Access panel (TestRunAccessBrowser).

Arguments: base URL, cookie name, cookie value, output directory, live run id, ended run id.
At a desktop width it screenshots the panel (run-access.png), approves the waiting PDW approval,
reviews and grants web-1 for one exact command, and revokes it. At a phone's width it checks the
panel does not overflow, and that an ended run's panel offers nothing to decide. Exit 77 skips.
All data is synthetic.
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

base, cookie_name, cookie_val, out_dir, live, ended = sys.argv[1:7]
os.makedirs(out_dir, exist_ok=True)
host = urlparse(base).hostname
COMMAND = "uptime"


def fail(msg):
    print("FAIL:", msg)
    sys.exit(1)


UNSTICK = "document.querySelectorAll('body *').forEach(e => { const p = getComputedStyle(e).position; if (p === 'sticky' || p === 'fixed') e.style.position = 'static'; })"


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

    def context(width, height):
        ctx = browser.new_context(viewport={"width": width, "height": height}, device_scale_factor=2, color_scheme="light")
        ctx.add_cookies([{"name": cookie_name, "value": cookie_val, "domain": host, "path": "/"}])
        return ctx

    errors = []

    # Desktop.
    ctx = context(1280, 900)
    page = ctx.new_page()
    page.on("pageerror", lambda e: errors.append(str(e)))
    page.goto(base + "/workflow-runs/" + live)
    panel = page.locator("#run-access")
    page.locator("#run-access [data-approve]").first.wait_for(state="visible", timeout=15000)
    if page.locator("#run-access [data-approve]").count() != 2:
        fail("want two waiting approvals")
    text = panel.inner_text()
    for want in ["pdw", "example/STATUS_API_KEY", "this whole run", "read-only", "proxy", "web-1", "systemctl status web"]:
        if want not in text:
            fail(f"panel lacks {want!r}")
    page.locator("#run-access-history summary").click()
    page.wait_for_timeout(200)
    page.evaluate(UNSTICK)
    panel.screenshot(path=os.path.join(out_dir, "run-access.png"))

    # Approve PDW for this run.
    page.get_by_role("button", name="Approve PDW for this run").click()
    try:
        page.locator("#run-access-status").wait_for(state="visible", timeout=10000)
    except Exception:
        fail("no notice: " + page.locator("#run-access").inner_text()[:400])
    if "Approved PDW" not in page.locator("#run-access-status").inner_text():
        fail("no approval notice: " + page.locator("#run-access-status").inner_text())
    if page.locator("#run-access [data-approve]").count() != 1:
        fail("the approved one is still waiting")

    # Grant web-1 for one exact command, after its review.
    page.locator("#run-access-grant-form summary").click()
    page.select_option("#run-access-target", label="web-1 (ops on web-1.example.com)")
    page.select_option("#run-access-minutes", "15")
    page.fill("#run-access-command", COMMAND)
    page.click("#run-access-review-btn")
    review = page.locator("#run-access-review")
    review.wait_for(state="visible", timeout=5000)
    rt = review.inner_text()
    for want in ["Rotate certificates", "ops on web-1.example.com", "15 minutes", "exactly", COMMAND]:
        if want not in rt:
            fail(f"review lacks {want!r}")
    page.click("#run-access-grant")
    page.wait_for_function("document.querySelector('#run-access-status')?.textContent.includes('Granted web-1')", timeout=10000)
    notice = page.locator("#run-access-status").inner_text()
    if COMMAND in notice:
        fail("the notice repeats the command")
    if page.locator("#run-access [data-revoke]").count() != 2:
        fail("want two live grants after granting")

    # Revoke it: asked first, then revoked.
    first = page.locator("#run-access [data-revoke]").first
    first.click()
    page.locator("#run-access [data-revoke-confirm]").click()
    page.wait_for_function("document.querySelector('#run-access-status')?.textContent.includes('Revoked')", timeout=10000)
    if page.locator("#run-access [data-revoke]").count() != 1:
        fail("the revoked grant still shows live")
    ctx.close()

    # Narrow: no horizontal overflow, and an ended run offers nothing.
    ctx = context(390, 844)
    page = ctx.new_page()
    page.on("pageerror", lambda e: errors.append(str(e)))
    page.goto(base + "/workflow-runs/" + live)
    page.locator("#run-access [data-approve]").first.wait_for(state="visible", timeout=15000)
    page.locator("#run-access-grant-form summary").click()
    page.locator("#run-access-mode-any").check()
    page.locator("#run-access-understood").wait_for(state="visible", timeout=5000)
    over = page.evaluate("(() => { const r = document.querySelector('#run-access').getBoundingClientRect(); return r.right - document.documentElement.clientWidth; })()")
    if over > 1:
        fail(f"the panel overflows a narrow screen by {over}px")
    if page.evaluate("document.querySelector('#run-access').scrollWidth > document.querySelector('#run-access').clientWidth + 1"):
        fail("the panel's content overflows sideways on a narrow screen")
    panel = page.locator("#run-access")
    page.evaluate(UNSTICK)
    panel.screenshot(path=os.path.join(out_dir, "run-access-narrow.png"))
    page.goto(base + "/workflow-runs/" + ended)
    page.locator("#run-access-history").wait_for(state="visible", timeout=15000)
    et = page.locator("#run-access").inner_text()
    if "This run has ended" not in et or page.locator("#run-access [data-approve]").count() or page.locator("#run-access-grant-form").count():
        fail("an ended run's panel offers a decision or a grant")
    for want in ["approved", "denied", "ended"]:
        if want not in et:
            fail(f"ended run's history lacks {want!r}")
    ctx.close()

    if errors:
        fail(f"page errors: {errors}")
    browser.close()
print("OK")
