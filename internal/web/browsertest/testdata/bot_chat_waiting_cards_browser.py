"""Headless Chromium test of the approval cards that wait in a bot's chat (/bots/{slug}).

Every kind of card, with little to read and with more than fits its box, on a phone (412x915, touch)
and on a desktop: without a tap on anything it shows the whole request and its Approve and Not now,
and one tap decides it. The Go test then reads each decision from the database.

Also: the buttons' place is kept while they load, a tap meant for another button decides nothing, a
panel that does not load says so and can be tried again, a request too large to show has no Approve,
and a long chat loads only the panels near the screen.
Exit 77 skips when Playwright/Chromium is unavailable.
"""
import glob
import json
import re
import sys
import urllib.request
from pathlib import Path

try:
    from playwright.sync_api import sync_playwright
except Exception as exc:
    print(f"SKIP: playwright unavailable: {exc}")
    sys.exit(77)

sys.dont_write_bytecode = True
sys.path.append(str(Path(__file__).resolve().parents[2] / "testdata"))
from browser_help import confirm_after_double_click  # noqa: E402

base_url, username, password = sys.argv[1:4]
plan = json.loads(Path(sys.argv[4]).read_text())
VIEWS = {
    "phone": {"viewport": {"width": 412, "height": 915}, "is_mobile": True, "has_touch": True},
    "desktop": {"viewport": {"width": 1280, "height": 900}},
}
failures = []

# In each card's frame, from when it loads: how high its buttons' place and the whole card are while the
# buttons load (kept), and at the moment they come (came), when no tap may reach them yet.
WATCH = """if (location.pathname === '/api/bots/mcp/resource') {
    const w = window;
    new w.MutationObserver(() => {
        const slot = w.document.querySelector('.embed-slot'), panel = slot?.querySelector('iframe.embed-frame');
        if (!slot) return;
        const high = (el) => el.getBoundingClientRect().height;
        const now = () => ({ slot: high(slot), card: high(w.document.documentElement), panel: panel ? high(panel) : 0, taps: panel ? w.getComputedStyle(panel).pointerEvents : '' });
        if (slot.querySelector('.embed-wait')) w.kept = now();
        else if (panel && !panel.classList.contains('pending') && w.kept && !w.came) w.came = now();
    }).observe(w.document, { childList: true, subtree: true, attributes: true, attributeFilter: ['class', 'style'] });
}"""


def check(cond, msg):
    if not cond:
        print("FAIL:", msg)
        failures.append(msg)
    return bool(cond)


def cached_chromium():
    for root in (Path.home() / ".cache", Path.home() / "Library" / "Caches"):
        found = sorted(glob.glob(str(root / "ms-playwright" / "chromium_headless_shell-*" / "chrome-headless-shell-*" / "chrome-headless-shell")))
        if found:
            return found[-1]
    return None


def login_cookie():
    req = urllib.request.Request(
        base_url + "/api/session",
        data=json.dumps({"username": username, "password": password}).encode(),
        method="POST",
        headers={"Content-Type": "application/json", "Sec-Fetch-Site": "same-origin"},
    )
    with urllib.request.urlopen(req) as resp:
        name, value = resp.headers.get("Set-Cookie", "").split(";", 1)[0].split("=", 1)
    return {"name": name, "value": value, "url": base_url}


def is_panel(url):
    return re.search(r"/embed/(workflow-proposals|workflow-schedules|agent-tokens|signoffs)/", url) is not None


class Chat:
    """One bot's chat, open in a browser of its own."""

    def __init__(self, browser, slug, view, route=None):
        self.touch = view == "phone"
        self.ctx = browser.new_context(**VIEWS[view])
        self.ctx.add_cookies([login_cookie()])
        self.ctx.add_init_script(WATCH)
        self.page = self.ctx.new_page()
        self.panels = []  # the panels asked for, in order
        self.page.on("request", lambda r: self.panels.append(r.url) if is_panel(r.url) and r.method == "GET" else None)
        self.asked = []
        self.page.on("requestfinished", lambda r: self.asked.append("ok " + r.url.split("?")[0]))
        self.page.on("requestfailed", lambda r: self.asked.append(f"failed {r.failure} {r.url.split('?')[0]}"))
        if route:
            self.page.route(is_panel, route)
        self.page.goto(f"{base_url}/bots/{slug}", wait_until="domcontentloaded")
        # a chat opened before shows its saved copy first, whose frames the live chat's replace
        self.page.wait_for_function("""() => !document.querySelector("[data-saved-card]")
            && document.querySelector("[data-chat] iframe.mcp-app-frame") !== null""", timeout=15000)

    def card(self, i):
        frame = self.page.locator("[data-chat] iframe.mcp-app-frame").nth(i)
        frame.wait_for(timeout=15000)
        inside = self.page.frame_locator("[data-chat] iframe.mcp-app-frame").nth(i)
        for _ in range(300):  # the chat may move while it settles: scroll to the card again, as a reader would
            frame.scroll_into_view_if_needed()
            if inside.locator(".card-summary, .decided-line").count():
                break
            self.page.wait_for_timeout(50)
        else:
            print(f"card {i} was not drawn: {frame.bounding_box()} {frame.get_attribute('src')}", self.page.evaluate("""i => {
                const d = document.querySelectorAll('[data-chat] iframe.mcp-app-frame')[i].contentDocument;
                return [d?.URL, d?.readyState, d?.body?.innerText.slice(0, 300)];
            }""", i), "asked for:", self.asked[-12:])
            sys.exit(1)
        return frame, inside, inside.frame_locator("iframe.embed-frame")

    def tap(self, locator):
        locator.tap() if self.touch else locator.click()

    def close(self):
        self.ctx.close()


def outside_details(inside):
    return inside.locator("#app").evaluate("""el => {
        const clone = el.cloneNode(true);
        clone.querySelectorAll('details').forEach(d => d.remove());
        return clone.textContent || '';
    }""")


def shows_all(chat, i, card, where):
    """The card before any tap: what is asked, whole, and both buttons. False when it is not so."""
    frame, inside, panel = chat.card(i)
    approve, not_now = panel.get_by_role("button", name="Approve"), panel.locator("[data-action=delete], [data-action=deny], [data-action=reject], [data-action=not-now]")
    try:
        approve.wait_for(timeout=15000)
        not_now.wait_for(timeout=2000)
    except Exception:
        buttons = inside.get_by_role("button").all_inner_texts()
        return check(False, f"{where}: no Approve and Not now before a tap; the card has {buttons}")
    ok = check(inside.get_by_role("button", name="Read", exact=True).count() == 0, f"{where}: still has Read")
    said = outside_details(inside)
    for words in card["says"]:
        ok &= check(words in said, f"{where}: does not say {words!r}: {said[:400]}")
    if card["risk"]:
        ok &= check(card["risk"] in inside.locator(".risk-box").first.inner_text(), f"{where}: warning not in view")
    cue = inside.locator("[data-more]")
    if card["size"] == "long":
        ok &= check(cue.is_visible(), f"{where}: nothing says there is more")
        before = approve.bounding_box()
        toggle = inside.locator("[data-action=whole]")
        chat.tap(toggle)
        box = inside.locator("[data-whole]")
        ok &= check(box.evaluate("el => {el.scrollTop=el.scrollHeight;return el.scrollTop>0}"), f"{where}: request cannot scroll")
        chat.tap(toggle)
        ok &= check(before == approve.bounding_box(), f"{where}: opening the request moved Approve")
    wide = inside.locator("html").evaluate("el => el.scrollWidth - el.clientWidth")
    ok &= check(wide <= 0, f"{where}: scrolls sideways by {wide}px")
    # with the buttons on the screen, the sentence that says what is asked is on it too
    frame.evaluate("el => el.scrollIntoView({block:'center'})")
    top, end = inside.locator(".card-summary").bounding_box(), approve.bounding_box()
    seen = chat.page.viewport_size["height"]
    ok &= check(end["y"] + end["height"] - top["y"] < seen - 200, f"{where}: what is asked and Approve do not fit the screen together: {top} {end}")
    return ok


def decide(chat, i, card, where):
    frame, inside, panel = chat.card(i)
    approving = card["decide"] == "approve"
    button = panel.get_by_role("button", name="Approve" if approving else "Not now")
    inside.locator(".embed-slot:not(.settling)").wait_for(timeout=5000)  # wait until button grace period ends
    if card["kind"] == "signoff" and approving:
        # the sign-off still takes the account password: not without one, not with a wrong one
        chat.tap(button)
        chat.page.wait_for_timeout(300)
        check(inside.locator(".decided-line").count() == 0, f"{where}: signed off without a password")
        panel.locator("#approve-password").fill("not-the-password")
        chat.tap(button)
        panel.locator("#err").get_by_text("password").wait_for(timeout=10000)
        check(inside.locator(".decided-line").count() == 0, f"{where}: signed off with a wrong password")
        panel.locator("#approve-password").fill(password)
        print(f"{where}: asked for the password")
    if not approving and card["kind"] == "schedule":
        confirm_after_double_click(chat.page, panel.locator("[data-action=delete]"), "Delete schedule?", chat.touch)
    else:
        chat.tap(button)
    line = inside.locator(".decided-line")
    line.wait_for(timeout=15000)
    local = card["kind"] == "signoff"
    want = {"approve": "Signed off" if card["kind"] == "signoff" else "Approved",
            "reject": "Deleted" if card["kind"] == "schedule" else "Left for later" if local else "Denied" if card["kind"] == "token" else "Declined"}[card["decide"]]
    check(want in line.inner_text(), f"{where}: the card says {line.inner_text()!r}, not {want!r}")


def every_card(browser, slug, view, cards):
    chat = Chat(browser, slug, view)
    for i, card in enumerate(cards):
        where = f"{view} {card['decide']} {card['kind']} {card['size']}"
        if not shows_all(chat, i, card, where):
            continue
        frame, inside, _ = chat.card(i)
        kept, came = inside.locator("html").evaluate("() => [window.kept, window.came]")
        if check(kept and came, f"{where}: no place kept for its buttons: {kept} {came}"):
            check(came["card"] == kept["card"], f"{where}: grew from {kept['card']} to {came['card']}px when its buttons came")
            check(0 <= kept["slot"] - came["panel"] <= 2, f"{where}: kept {kept['slot']}px for {came['panel']}px of buttons")
            check(came["taps"] == "none", f"{where}: its buttons took a tap the moment they came")
        high = frame.bounding_box()["height"]
        decide(chat, i, card, where)
        print(f"{where}: ok, {int(high)}px")
    chat.close()


def not_loading(browser, slug, card):
    """The panel fails: the card says so, a hasty second tap on Try again decides nothing, and it can be approved."""
    broken = {"on": True}
    chat = Chat(browser, slug, "phone", route=lambda r: r.abort() if broken["on"] else r.continue_())
    frame, inside, panel = chat.card(0)
    retry = inside.get_by_role("button", name="Try again")
    retry.wait_for(timeout=9000)
    check("The buttons have not loaded." in outside_details(inside), "failed panel: the card does not say so")
    check(inside.get_by_role("button", name="Open in Intelligence").first.is_visible(), "failed panel: no link")
    check(panel.get_by_role("button", name="Approve").count() == 0, "failed panel: has Approve")
    inside.locator(".embed-slot:not(.settling)").wait_for(timeout=5000)
    high = frame.bounding_box()["height"]
    chat.tap(retry)  # still broken
    inside.get_by_text("Loading the buttons").wait_for(timeout=3000)
    retry.wait_for(timeout=9000)
    inside.locator(".embed-slot:not(.settling)").wait_for(timeout=5000)
    broken["on"] = False
    at = retry.bounding_box()
    x, y = at["x"] + at["width"] / 2, at["y"] + at["height"] / 2
    chat.page.touchscreen.tap(x, y)
    inside.locator("iframe.embed-frame:not(.pending)").wait_for(timeout=9000)
    chat.page.touchscreen.tap(x, y)  # lands where Not now is by now
    chat.page.wait_for_timeout(800)
    check(inside.locator(".decided-line").count() == 0, "a second tap on Try again decided the request")
    check(frame.bounding_box()["height"] == high, f"the card went from {high} to {frame.bounding_box()['height']}px between failing and loading")
    shows_all(chat, 0, card, "after Try again")
    decide(chat, 0, card, "after Try again")
    print("failed panel, Try again: ok")
    chat.close()


def too_large(browser, slug):
    for view in VIEWS:
        chat = Chat(browser, slug, view)
        _, inside, _ = chat.card(0)
        inside.locator('.embed-slot [data-action="open"]').wait_for(timeout=10000)
        chat.page.wait_for_timeout(500)
        check(inside.get_by_role("button", name="Approve").count() == 0 and inside.locator("iframe.embed-frame").count() == 0 and not any(plan["largeID"] in u for u in chat.panels), f"{view}: a request too large to show can be approved")
        chat.close()
    print("too large to show: Open in Intelligence, no Approve")


def long_chat(browser, slug, count):
    chat = Chat(browser, slug, "phone")
    chat.card(0)[2].get_by_role("button", name="Approve").wait_for(timeout=15000)  # it opens at the first unread
    chat.page.wait_for_timeout(1500)
    opened, frames = len(chat.panels), chat.page.locator("[data-chat] iframe.mcp-app-frame").count()
    check(frames == count, f"long chat: {frames} cards of {count}")
    check(1 <= opened <= count // 3, f"long chat: {opened} panels of {count} loaded at once")
    chat.card(count - 1)[2].get_by_role("button", name="Approve").wait_for(timeout=15000)
    check(len(chat.panels) > opened, "long chat: scrolling to a card did not load its panel")
    print(f"long chat: {opened} of {count} panels loaded on opening")
    chat.close()


with sync_playwright() as p:
    exe = cached_chromium()
    try:
        browser = p.chromium.launch(executable_path=exe) if exe else p.chromium.launch()
    except Exception as exc:
        print(f"SKIP: chromium unavailable: {exc}")
        sys.exit(77)
    for c in plan.get("chats", []):
        every_card(browser, c["slug"], c["view"], c["cards"])
    if plan.get("large"):
        too_large(browser, plan["large"])
    if plan.get("long"):
        long_chat(browser, plan["long"], plan["longCount"])
    if plan.get("broken"):
        not_loading(browser, plan["broken"]["slug"], plan["broken"]["cards"][0])
    browser.close()

if failures:
    print(f"{len(failures)} failures")
    sys.exit(1)
print("ok")
