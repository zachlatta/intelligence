"""Phone check of the review page of a proposal that updates several workflows or schedules
(TestGroupUpdateBrowser).

Arguments: base URL, cookie name, cookie value, output directory, then name=path pairs. At 390x844 it
loads each path, checks that every item shows its own change inside the screen's width, saves
<name>-phone.png and, of the decision and the items alone, <name>-changes.png, approves it with one
tap and checks that the page says so. Exit 77 skips.
"""
import os
import sys
from urllib.parse import urlparse

try:
    from playwright.sync_api import sync_playwright
except Exception as exc:
    print(f"SKIP: playwright unavailable: {exc}")
    sys.exit(77)

base, cookie_name, cookie_val, out_dir = sys.argv[1:5]
pages = [arg.split("=", 1) for arg in sys.argv[5:]]
os.makedirs(out_dir, exist_ok=True)
NAMES = ["Daily Digest", "Weekly Cleanup"]
failures = []


def check(ok, what):
    if not ok:
        failures.append(what)


with sync_playwright() as p:
    try:
        browser = p.chromium.launch(headless=True)
    except Exception as exc:
        print(f"SKIP: chromium does not start: {exc}")
        sys.exit(77)
    ctx = browser.new_context(viewport={"width": 390, "height": 844}, device_scale_factor=2, is_mobile=True, has_touch=True)
    ctx.add_cookies([{"name": cookie_name, "value": cookie_val, "domain": urlparse(base).hostname, "path": "/"}])
    for name, path in pages:
        page = ctx.new_page()
        errors = []
        page.on("pageerror", lambda e: errors.append(str(e)))
        page.on("dialog", lambda d: d.accept())
        page.goto(base + path)
        page.wait_for_load_state("networkidle")
        wide = page.evaluate("() => document.documentElement.scrollWidth - document.documentElement.clientWidth")
        check(wide <= 1, f"{name}: page scrolls sideways by {wide}px")
        items = page.locator("[data-group-item]")
        check(items.count() == 2, f"{name}: {items.count()} items, want 2")
        for i in range(items.count()):
            item = items.nth(i)
            item.scroll_into_view_if_needed()
            check(NAMES[i] in item.locator("h2").inner_text(), f"{name}: item {i} is not {NAMES[i]}")
            added, removed = item.locator(".review-inline ins").first, item.locator(".review-inline del").first
            for what, el in (("added", added), ("removed", removed)):
                box = el.bounding_box() if el.count() else None
                check(box is not None and box["width"] > 0 and box["x"] >= 0 and box["x"] + box["width"] <= 390,
                      f"{name}: what {NAMES[i]} has {what} is not inside the screen: {box}")
        # Each button's words stay inside its padding, on this phone and on the narrowest one.
        for width in (320, 390):
            page.set_viewport_size({"width": width, "height": 844})
            tight = page.evaluate("""() => [...document.querySelectorAll('.decision-controls .btn')].flatMap((b) => {
                const words = document.createRange();
                words.selectNodeContents(b);
                const [w, box] = [words.getBoundingClientRect(), b.getBoundingClientRect()];
                const room = Math.min(w.left - box.left, box.right - w.right, w.top - box.top, box.bottom - w.bottom);
                return room >= 8 && box.left >= 0 && box.right <= innerWidth ? [] : [`${b.textContent}: ${room.toFixed(1)}px`];
            })""")
            check(not tight, f"{name}: at {width}px these buttons have under 8px around their words, or leave the screen: {tight}")
        approve = page.locator('[data-action="approve"]')
        check(approve.count() == 1, f"{name}: {approve.count()} Approve buttons, want 1")
        page.evaluate("() => window.scrollTo(0, 0)")
        page.screenshot(path=os.path.join(out_dir, f"{name}-phone.png"), full_page=True)
        top = page.locator(".review-actions").first.bounding_box()
        last = items.last.bounding_box()
        page.screenshot(path=os.path.join(out_dir, f"{name}-changes.png"), full_page=True,
                        clip={"x": 0, "y": top["y"] - 18, "width": 390, "height": last["y"] + last["height"] - top["y"] + 32})
        approve.tap()
        page.wait_for_selector('.pill.s-applied', timeout=15000)
        check(not errors, f"{name}: script errors {errors}")
        page.close()
    browser.close()

for f in failures:
    print("FAIL:", f)
sys.exit(1 if failures else 0)
