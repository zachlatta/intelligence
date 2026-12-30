"""Headless Chromium test of a request of 200 lines, in a bot's chat (/bots/{slug}) and in Needs you (/bots), on a
phone (412x915, touch) and on a laptop (1280x800).

Before any tap and without any scrolling both buttons are on the screen, and the card says that there is more. Show
the whole request has every line, and neither opening nor closing it moves a button. One tap then decides.
Exit 77 skips when Playwright/Chromium is unavailable.
"""
import json
import os
import sys
from pathlib import Path

try:
    from playwright.sync_api import sync_playwright
except Exception as exc:
    print(f"SKIP: playwright unavailable: {exc}")
    sys.exit(77)

import glob, urllib.request
CARD = '[data-chat] div.bot-mcp-card'
def launch(playwright):
    found = []
    for root in (Path.home() / ".cache", Path.home() / "Library" / "Caches"):
        found += sorted(glob.glob(str(root / "ms-playwright" / "chromium_headless_shell-*" / "chrome-headless-shell-*" / "chrome-headless-shell")))
    return playwright.chromium.launch(executable_path=found[-1]) if found else playwright.chromium.launch()


def session_cookie(origin, username, password):
    req = urllib.request.Request(origin + "/api/session", data=json.dumps({"username": username, "password": password}).encode(),
                                 method="POST", headers={"Content-Type": "application/json", "Sec-Fetch-Site": "same-origin"})
    with urllib.request.urlopen(req) as resp:
        name, value = resp.headers.get("Set-Cookie", "").split(";", 1)[0].split("=", 1)
    return {"name": name, "value": value, "url": origin}




base_url, username, password = sys.argv[1:4]
plan = json.loads(Path(sys.argv[4]).read_text())
VIEWS = {
    "phone": {"viewport": {"width": 412, "height": 915}, "is_mobile": True, "has_touch": True},
    "laptop": {"viewport": {"width": 1280, "height": 800}},
}
SHOTS = os.environ.get("LONG_REQUEST_SHOT_OUT")
failures = []
cookie = session_cookie(base_url, username, password)


def check(cond, msg):
    if not cond:
        print("FAIL:", msg)
        failures.append(msg)
    return bool(cond)


def open_page(browser, card, **more):
    ctx = browser.new_context(**VIEWS[card["view"]], **more)
    ctx.add_cookies([cookie])
    page = ctx.new_page()
    page.goto(f"{base_url}/bots/{card['slug']}" if card["place"] == "chat" else f"{base_url}/bots", wait_until="domcontentloaded")
    root = page.locator(CARD if card["place"] == "chat" else f"li[data-need-id='{card['id']}']").first
    return page, root


def buttons(page, root, place):
    card = root.frame_locator("iframe.mcp-app-frame").first
    panel = card.frame_locator("iframe.embed-frame")
    return panel.locator("[data-action=approve]"), panel.locator("[data-action=reject]")


def one(browser, card):
    where = card["slug"]
    page, root = open_page(browser, card)
    try:
        root.wait_for(timeout=45000)
        pair = buttons(page, root, card["place"])
        for b in pair:
            b.wait_for(timeout=45000)
    except Exception:
        page.context.close()
        return check(False, f"{where}: it does not have both buttons before a tap")
    page.wait_for_timeout(700)
    size = page.viewport_size
    places = lambda: [b.bounding_box() for b in pair]
    at = places()
    for name, b in zip(("Approve", "Not now"), at):
        check(b["x"] >= 0 and b["y"] >= 0 and b["x"] + b["width"] <= size["width"] and b["y"] + b["height"] <= size["height"], f"{where}: {name} is not on the first screen: {b}")
        middle = [b["x"] + b["width"] / 2, b["y"] + b["height"] / 2]
        check(not middle or page.evaluate("([x, y]) => Boolean(document.elementFromPoint(x, y)?.matches('iframe.mcp-app-frame'))", middle), f"{where}: something covers {name}")
    app = root.frame_locator("iframe.mcp-app-frame").first
    more, whole = app.locator("[data-more]"), app.locator('[data-action="whole"]')
    if not check(more.count() == 1 and whole.count() == 1, f"{where}: it does not say that there is more, or has no way to it"):
        page.context.close()
        return
    for what, b in (("that there is more", more.bounding_box()), ("the way to it", whole.bounding_box())):
        check(b["y"] >= 0 and b["y"] + b["height"] <= size["height"], f"{where}: {what} is not on the first screen: {b}")
    check(more.inner_text().startswith("This is not all of it."), f"{where}: it says {more.inner_text()!r}")
    touch = card["view"] == "phone"
    tap = lambda el: el.tap() if touch else el.click()
    if SHOTS and card["decide"] == "approve":
        for scheme in ("light", "dark"):
            other, r = open_page(browser, card, color_scheme=scheme)
            for b in buttons(other, r, card["place"]):
                b.wait_for(timeout=15000)
            other.wait_for_timeout(700)
            other.screenshot(path=f"{SHOTS}/long-{card['place']}-{card['kind'].replace('_', '-')}-{card['view']}-{scheme}.png")
            other.context.close()

    tap(whole)
    sheet = app.locator("[data-whole]")
    sheet.wait_for()
    check(places() == at, f"{where}: opening moved the buttons")
    check(card["says"][0] in sheet.inner_text(), f"{where}: missing last line")
    check(sheet.evaluate("(el)=>{el.scrollTop=el.scrollHeight;return el.scrollTop>0 && el.scrollTop+el.clientHeight>=el.scrollHeight-1}"), f"{where}: cannot reach end")
    check(places() == at, f"{where}: scrolling moved buttons")
    tap(whole)
    check(places() == at, f"{where}: closing moved buttons")
    page.wait_for_timeout(700)
    tap(pair[0] if card["decide"] == "approve" else pair[1])
    if card["place"] == "chat":
        app.locator(".decided-line").wait_for(timeout=15000)
    else:
        root.wait_for(state="detached", timeout=15000)
    print(f"{where}: ok, buttons at {int(at[0]['y'])} and {int(at[1]['y'])} of {size['height']}")
    page.context.close()


with sync_playwright() as p:
    try:
        browser = launch(p)
    except Exception as exc:
        print(f"SKIP: chromium unavailable: {exc}")
        sys.exit(77)
    for card in [c for c in plan if c["place"] == "chat"] + [c for c in reversed(plan) if c["place"] == "needs"]:
        try:
            one(browser, card)
        except Exception as exc:
            check(False, f"{card['slug']}: {str(exc)[:400]}")
    browser.close()

if failures:
    print(f"{len(failures)} failures")
    sys.exit(1)
print("ok")
