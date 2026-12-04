"""Headless check of Grimm's worker tree UI (TestGrimmWorkerTreeBrowser serves the session).

On a 1280x1000 desktop: the Team panel nests parser and writer under atlas, atlas's card shows its
hire budget as used and left and its subtree's live and archived counts, and its toggle rolls up
their statuses. On a 390x844 phone: the Fleet tab shows the same line on atlas's row and "under
atlas" on its sub-workers'. Writes numbered PNGs to out_dir. Exit 77 skips.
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

TREE = "budget 3/4 used, 1 left · sub-workers: 2 live (1 working, 1 idle), 1 archived"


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

    # Desktop: the Team panel
    ctx = browser.new_context(viewport={"width": 1280, "height": 1000}, device_scale_factor=1)
    ctx.add_cookies([{"name": cookie_name, "value": cookie_val, "domain": host, "path": "/"}])
    page = ctx.new_page()
    errors = []
    page.on("pageerror", lambda e: errors.append(str(e)))
    page.goto(url)
    lead = page.locator('#g-roster .g-card[data-worker="atlas"]')
    lead.wait_for(state="visible", timeout=15000)
    line = lead.locator(".g-card-tree")
    line.wait_for(state="visible", timeout=10000)
    check(line.inner_text().strip() == TREE, f"atlas's tree line {line.inner_text()!r}")
    sub = page.locator('#g-roster .g-subtree[data-parent="atlas"]')
    check(sub.is_visible(), "atlas's sub-workers are not nested under it")
    kids = sub.locator(".g-card").evaluate_all("els => els.map(e => e.dataset.worker)")
    check(kids == ["parser", "writer"], f"atlas's sub-workers {kids}")
    toggle = page.locator("#g-roster .g-subtree-toggle").first.inner_text()
    for want in ["2 sub-workers", "1 working", "1 idle", "1 archived"]:
        check(want in toggle, f"toggle {toggle!r} lacks {want!r}")
    check(page.locator('#g-roster .g-card[data-worker="vega"] .g-card-tree').count() == 0, "a flat worker has a tree line")
    page.wait_for_timeout(250)
    page.evaluate("() => { const t = document.querySelector('.g-right .g-team'); if (t) t.scrollTop = 0; }")
    page.locator(".g-right .g-team").screenshot(path=os.path.join(out_dir, "01-desktop-team.png"))
    page.screenshot(path=os.path.join(out_dir, "02-desktop.png"))
    page.locator("#g-archived summary").click()
    arch = page.locator('#g-roster-archived .g-card[data-worker="docs"] .g-card-tree')
    arch.wait_for(state="visible", timeout=5000)
    check(arch.inner_text().strip() == "under atlas", f"archived docs's line {arch.inner_text()!r}")
    check(not errors, f"page errors: {errors}")
    ctx.close()

    # Phone: the Fleet tab
    ctx = browser.new_context(viewport={"width": 390, "height": 844}, device_scale_factor=2, is_mobile=True, has_touch=True)
    ctx.add_cookies([{"name": cookie_name, "value": cookie_val, "domain": host, "path": "/"}])
    page = ctx.new_page()
    page.on("pageerror", lambda e: errors.append(str(e)))
    page.goto(url)
    page.locator('#g-tabs button[data-tab="fleet"]').click()
    stage = page.locator(".g-fl-stage", has_text="sub-workers:")
    stage.first.wait_for(state="visible", timeout=15000)
    check(stage.first.inner_text().strip() == TREE, f"atlas's fleet stage {stage.first.inner_text()!r}")
    under = page.locator(".g-fl-stage", has_text="under atlas").count()
    check(under >= 2, f"sub-workers marked under atlas: {under}")
    page.wait_for_timeout(250)
    page.screenshot(path=os.path.join(out_dir, "03-phone-fleet.png"))
    check(not errors, f"page errors: {errors}")
    ctx.close()
    browser.close()
    print("ok")
