"""Headless Chromium test of one bot turn's four MCP App cards in Bot Chat, one of them a sign-off
that also asks for secrets, in light and dark at 390x844, 412x915 and 1100x800.

- Every card, and the panel framed in it, has the Bots page's own colours: no other gray, and field
  borders of 3:1 or more. Nothing scrolls sideways.
- Coming back to the chat from another, and opening it from a cached copy whose links have ended,
  shows the cards and a working panel.
- The owner answers there: one press on Approve with the requested secrets; the card folds.
  No value reaches the card, the page, the browser's storage or a URL.
Exit 77 skips when Playwright/Chromium is unavailable.
"""
import glob
import json
import re
import sys
import time
import urllib.request
from pathlib import Path

try:
    from playwright.sync_api import TimeoutError as PlaywrightTimeout
    from playwright.sync_api import sync_playwright
except Exception as exc:
    print(f"SKIP: playwright unavailable: {exc}")
    sys.exit(77)

sys.dont_write_bytecode = True
sys.path.append(str(Path(__file__).resolve().parents[2] / "testdata"))
from browser_help import frame_fits, pictured  # noqa: E402

base, username, password, secret_token, secret_pem, shots = sys.argv[1:7]
section = sys.argv[7] if len(sys.argv) > 7 and sys.argv[7] else "all"
shot_dir = Path(shots) if shots else None
if shot_dir:
    shot_dir.mkdir(parents=True, exist_ok=True)

CARDS = ["propose_mutation", "show_schedule", "show_agent_token", "show_signoff"]


def cached_chromium():
    found = sorted(glob.glob(str(Path.home() / ".cache/ms-playwright/chromium_headless_shell-*/chrome-headless-shell-*/chrome-headless-shell"))
                   + glob.glob(str(Path.home() / "Library/Caches/ms-playwright/chromium_headless_shell-*/chrome-headless-shell-*/chrome-headless-shell")))
    return found[-1] if found else None


def check(cond, msg):
    if not cond:
        raise AssertionError(msg)


def login_cookie():
    req = urllib.request.Request(base + "/api/session", data=json.dumps({"username": username, "password": password}).encode(),
                                 method="POST", headers={"Content-Type": "application/json", "Sec-Fetch-Site": "same-origin"})
    with urllib.request.urlopen(req) as resp:
        name, value = resp.headers.get("Set-Cookie", "").split(";", 1)[0].split("=", 1)
    return {"name": name, "value": value, "url": base}


def luminance(rgb):
    parts = [c / 255 for c in rgb]
    r, g, b = [c / 12.92 if c <= 0.04045 else ((c + 0.055) / 1.055) ** 2.4 for c in parts]
    return 0.2126 * r + 0.7152 * g + 0.0722 * b


def rgb(css):
    return tuple(int(float(n)) for n in re.findall(r"[\d.]+", css)[:3])


def contrast(a, b):
    la, lb = sorted((luminance(a), luminance(b)), reverse=True)
    return (la + 0.05) / (lb + 0.05)


def style(locator, prop):
    return rgb(locator.first.evaluate("(el, p) => getComputedStyle(el)[p]", prop))


def wait_live(page):
    """Waits, after a chat is opened or reloaded, until its live cards are here. A chat this browser has
    opened before shows its saved copy first ([data-saved-card]), and the live chat's cards then replace
    the copy's, frames and all: a frame taken from the copy is gone a moment later."""
    page.wait_for_function("""() => !document.querySelector("[data-saved-card]")
        && document.querySelector("[data-chat] iframe.mcp-app-frame") !== null""", timeout=15000)


def panel_of(page, tool):
    selector = f'[data-chat] iframe.mcp-app-frame[title="{tool}"]'
    frame = page.locator(selector)
    card = page.frame_locator(selector)
    inner = card.frame_locator("iframe.embed-frame")
    deadline = time.monotonic() + 15

    def remaining_ms():
        left = deadline - time.monotonic()
        check(left > 0, f"{tool}: Approve did not appear within 15 seconds")
        return left * 1000

    frame.wait_for(timeout=remaining_ms())
    # Other cards can still grow and move this one away, and the panel only loads near the screen: scroll to it
    # again until it is there. Not with scroll_into_view_if_needed in the card: that waits for the frame to draw,
    # and Chromium draws no frame of another origin that is off the screen.
    while True:
        for at in (frame, card.locator(".embed-slot")):
            at.evaluate("el => el.scrollIntoView({block: 'center'})", timeout=remaining_ms())
        try:
            inner.get_by_role("button", name="Approve").wait_for(timeout=min(500, remaining_ms()))
            return frame, card, inner
        except PlaywrightTimeout:
            pass


def looks(page, scheme, width):
    colour = {}
    for name in ("bg", "panel", "fg", "accent", "line-strong"):
        colour[name] = rgb(page.evaluate("""n => { const e = document.createElement('i'); e.style.color = `var(--${n})`;
            document.body.append(e); const c = getComputedStyle(e).color; e.remove(); return c; }""", name))
    for tool in CARDS:
        frame, card, inner = panel_of(page, tool)
        frame_fits(frame, card)
        where = f"{scheme} {width}px {tool}"
        check(style(card.locator("article.card"), "backgroundColor") == colour["panel"], f"{where}: card background")
        for what, at in (("card", card), ("panel", inner)):
            check(style(at.locator("body"), "color") == colour["fg"], f"{where}: {what} text")
            wide = at.locator("html").evaluate("el => el.scrollWidth - el.clientWidth")
            check(wide <= 0, f"{where}: {what} scrolls sideways by {wide}px")
        check(inner.locator("html").evaluate("el => getComputedStyle(el).colorScheme") == scheme, f"{where}: panel colour scheme")
        check(inner.locator("body").evaluate("el => getComputedStyle(el).backgroundColor") == "rgba(0, 0, 0, 0)", f"{where}: the panel paints its own background")
        approve = inner.get_by_role("button", name="Approve")
        check(style(approve, "backgroundColor") == colour["accent"] and style(approve, "color") == colour["panel"], f"{where}: Approve")
        edge = style(inner.locator(".compact-actions button:not(.primary):not([hidden])"), "borderTopColor")
        check(edge == colour["line-strong"] and contrast(edge, colour["panel"]) >= 3, f"{where}: button border {edge}")
        if shot_dir and not section.startswith("desktop-"):
            page.screenshot(path=str(shot_dir / f"bots-{tool}-{scheme}-{width}.png"))
        if tool == "show_signoff":
            check(style(inner.locator(".slots input"), "borderTopColor") == colour["line-strong"], f"{where}: field border")
            check(style(inner.locator(".slots input"), "backgroundColor") == colour["bg"], f"{where}: field background")
            print(f"{where}: height={int(frame.bounding_box()['height'])}px")


with sync_playwright() as p, pictured("secret signoff") as browsers:
    exe = cached_chromium()
    try:
        browser = p.chromium.launch(executable_path=exe) if exe else p.chromium.launch()
    except Exception as exc:
        print(f"SKIP: chromium unavailable: {exc}")
        sys.exit(77)
    browsers.append(browser)
    cookie = login_cookie()
    phone = section.startswith("phone-")
    if section.startswith(("phone-", "desktop-")):
        scheme = section.split("-")[1]
        views = [(scheme, 412, 915) if phone else (scheme, 1100, 800)]
    elif section == "look":
        views = [("light", 1100, 800), ("light", 390, 844), ("dark", 1100, 800)]
    elif section == "interactive":
        views = [("dark", 390, 844)]
    else:
        views = [("light", 1100, 800), ("light", 390, 844), ("dark", 1100, 800), ("dark", 390, 844)]
    page = None
    for scheme, width, height in views:
        ctx = browser.new_context(viewport={"width": width, "height": height}, color_scheme=scheme, device_scale_factor=2,
                                  is_mobile=phone, has_touch=phone)
        ctx.add_cookies([cookie])
        page = ctx.new_page()
        page.goto(base + "/bots/release-bot", wait_until="domcontentloaded")
        wait_live(page)
        looks(page, scheme, width)
        if section == "look" or (section == "all" and (scheme, width) != ("dark", 390)):
            ctx.close()

    if section == "look":
        browser.close()
        print("ok")
        sys.exit(0)

    if width <= 412:
        # Another chat and back; then the cached copy, its links ended.
        page.get_by_role("button", name="Back to Bots").click()
        page.locator("li[data-bot=other-bot] a").click()
        page.wait_for_url("**/bots/other-bot")
        page.get_by_role("button", name="Back to Bots").click()
        page.locator("li[data-bot=release-bot] a").click()
        wait_live(page)
        panel_of(page, "show_signoff")
        page.wait_for_function("Object.keys(localStorage).some(k => k.startsWith('bots-next:cache:thread:') && localStorage[k].includes('show_signoff'))", timeout=10000)
        check(not page.evaluate("""() => Object.keys(localStorage).some(k => k.startsWith('bots-next:cache:thread:') &&
            /embed_?url|token=b1[.]/i.test(localStorage[k]))"""), "saved chat contains a panel address")
        page.reload(wait_until="domcontentloaded")
        wait_live(page)
    frame, card, inner = panel_of(page, "show_signoff")
    approve = inner.get_by_role("button", name="Approve")
    submit = approve.tap if phone else approve.click

    urls = []
    page.on("request", lambda r: urls.append(r.url))
    check(not inner.locator('[name="password"]').count(), "expected session sign-off")
    inner.locator(".slots input").fill(password)
    inner.locator(".slots textarea").fill(secret_pem)
    submit()
    inner.locator("#err").get_by_text("Intelligence password").wait_for()
    check(inner.locator(".slots input").input_value() == "" and inner.locator(".slots textarea").input_value() == "", "expected empty fields")
    inner.locator(".slots input").fill(secret_token)
    inner.locator(".slots textarea").fill(secret_pem)
    page.wait_for_timeout(3500)  # nothing may happen: a poll, each 3 s, does not load the panel again
    check(inner.locator(".slots input").input_value() == secret_token, "the panel was loaded again while in use")
    before = sum("/embed/form/signoffs/" in url for url in urls)
    inner.locator("details.reply-instead summary").click()
    inner.locator('textarea[name="text"]').fill("Water tomorrow")
    for field in (".slots input", "#without-secrets", "[data-action=reply]", "[data-action=approve]"):
        inner.locator(field).press("Enter")
    check(sum("/embed/form/signoffs/" in url for url in urls) == before, "Enter submitted the sign-off")
    with page.expect_request(lambda r: r.method == "POST" and "/embed/form/signoffs/" in r.url) as sent:
        submit()
    check("text=Water+tomorrow" in sent.value.post_data, "approval left out the note")
    card.locator(".decided-line").get_by_text("Signed off").wait_for(timeout=10000)
    frame_fits(frame, card)
    check(frame.bounding_box()["height"] <= 64, f"decided card height {frame.bounding_box()}")
    kept = card.locator("#app").inner_text() + page.content() + " ".join(urls) + page.evaluate("JSON.stringify(localStorage) + JSON.stringify(sessionStorage)")
    for value in (secret_token, "NEVER_LEAK_PEM", password):
        check(value not in kept, "a value reached the card, the page, storage or a URL")
    browser.close()
print("ok")
